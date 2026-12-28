package service

import (
	"context"
	"errors"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/tsubasamesh"
)

var (
	ErrTsubasaMeshUnavailable = errors.New("isolated mesh is unavailable")
	ErrTsubasaMeshOperation   = errors.New("isolated mesh operation could not be confirmed; inspect status before retrying")
	ErrTsubasaMeshRequest     = errors.New("invalid isolated mesh request")
	meshNodeID                = regexp.MustCompile("^[a-f0-9]{16}$")
)

// TsubasaMeshOwner exposes only an already-owned isolated profile's verified control operations.
// The web layer cannot construct a profile, start a binary or change network policy.
type TsubasaMeshOwner interface {
	Status(context.Context) (tsubasamesh.Status, error)
	InviteRelay(context.Context) (tsubasamesh.Invitation, error)
	ShareTCP(context.Context, int) (tsubasamesh.Invitation, error)
	Revoke(context.Context, string) error
	Stop(context.Context) error
}

type TsubasaMeshStatus struct {
	Available bool                `json:"available"`
	Map       *tsubasamesh.Status `json:"map,omitempty"`
}

type TsubasaMeshService struct {
	owner TsubasaMeshOwner
	// One context-aware operation slot serializes requests and shutdown/restore.
	gate             chan struct{}
	paused           atomic.Bool
	admitted         atomic.Bool
	startupAttempted bool
}

func NewTsubasaMeshService(owner TsubasaMeshOwner) *TsubasaMeshService {
	return &TsubasaMeshService{owner: owner, gate: make(chan struct{}, 1)}
}

func (s *TsubasaMeshService) acquire(ctx context.Context) (func(), error) {
	if s == nil || s.gate == nil {
		return nil, ErrTsubasaMeshUnavailable
	}
	// An immediately available slot also lets shutdown prove there is no owner with an expired context.
	select {
	case s.gate <- struct{}{}:
		return func() { <-s.gate }, nil
	default:
	}
	select {
	case s.gate <- struct{}{}:
		return func() { <-s.gate }, nil
	case <-ctx.Done():
		return nil, ErrTsubasaMeshUnavailable
	}
}

func (s *TsubasaMeshService) withOwner(request context.Context, call func(context.Context, TsubasaMeshOwner) error) error {
	end, admitted := BeginDatabaseWork()
	if !admitted {
		return ErrTsubasaMeshUnavailable
	}
	defer end()
	ctx, cancel := databaseWorkContext(15 * time.Second)
	defer cancel()
	stop := context.AfterFunc(request, cancel)
	defer stop()
	release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if request.Err() != nil || ctx.Err() != nil || s.owner == nil || s.paused.Load() {
		return ErrTsubasaMeshUnavailable
	}
	if err := call(ctx, s.owner); err != nil {
		// Never expose an upstream control error, process path or secret.
		return ErrTsubasaMeshOperation
	}
	return nil
}

func (s *TsubasaMeshService) Status(ctx context.Context) (TsubasaMeshStatus, error) {
	var result TsubasaMeshStatus
	err := s.withOwner(ctx, func(ctx context.Context, owner TsubasaMeshOwner) error {
		status, err := owner.Status(ctx)
		if err == nil {
			result = TsubasaMeshStatus{Available: true, Map: &status}
		}
		return err
	})
	if errors.Is(err, ErrTsubasaMeshUnavailable) {
		return TsubasaMeshStatus{}, nil
	}
	return result, err
}

func (s *TsubasaMeshService) InviteRelay(ctx context.Context) (tsubasamesh.Invitation, error) {
	var result tsubasamesh.Invitation
	err := s.withOwner(ctx, func(ctx context.Context, owner TsubasaMeshOwner) error {
		invite, err := owner.InviteRelay(ctx)
		if err == nil {
			result = invite
		}
		return err
	})
	return result, err
}

func (s *TsubasaMeshService) ShareTCP(ctx context.Context, port int) (tsubasamesh.Invitation, error) {
	var result tsubasamesh.Invitation
	if port < 1 || port > 65535 {
		return result, ErrTsubasaMeshRequest
	}
	err := s.withOwner(ctx, func(ctx context.Context, owner TsubasaMeshOwner) error {
		invite, err := owner.ShareTCP(ctx, port)
		if err == nil {
			result = invite
		}
		return err
	})
	return result, err
}

func (s *TsubasaMeshService) Revoke(ctx context.Context, id string) error {
	if !meshNodeID.MatchString(id) {
		return ErrTsubasaMeshRequest
	}
	return s.withOwner(ctx, func(ctx context.Context, owner TsubasaMeshOwner) error {
		return owner.Revoke(ctx, id)
	})
}

// Pause stops the owned process after admission is drained, and remains fail-closed even on failure.
// Resume requires a newly provisioned owner; no restored DB value may restart mesh.
func (s *TsubasaMeshService) Pause(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.paused.Store(true)
	s.admitted.Store(false)
	release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if s.owner != nil {
		if err := s.owner.Stop(ctx); err != nil {
			return ErrTsubasaMeshOperation
		}
	}
	return nil
}

type meshStartupOwner interface {
	TsubasaMeshOwner
	Start(context.Context, tsubasamesh.Profile) error
}

var tsubasaMeshRuntime = NewTsubasaMeshService(nil)

func TsubasaMeshRuntime() *TsubasaMeshService { return tsubasaMeshRuntime }

func TsubasaMeshAdmitted() bool {
	return !tsubasaMeshRuntime.paused.Load() && tsubasaMeshRuntime.admitted.Load()
}

func StartTsubasaMeshRuntime(ctx context.Context) error {
	return tsubasaMeshRuntime.startConfigured(ctx, tsubasamesh.LoadConfiguredProfile, func() meshStartupOwner {
		return &tsubasamesh.Manager{}
	})
}

func PauseTsubasaMeshRuntime(ctx context.Context) error { return tsubasaMeshRuntime.Pause(ctx) }

// startConfigured can attempt startup only once per panel process, never after pause.
// Retain the exact owner before Start, so uncertain cleanup can still be addressed on shutdown.
func (s *TsubasaMeshService) startConfigured(request context.Context, load func() (tsubasamesh.Profile, bool, error), makeOwner func() meshStartupOwner) error {
	end, ok := BeginDatabaseWork()
	if !ok {
		return ErrTsubasaMeshUnavailable
	}
	defer end()
	ctx, cancel := databaseWorkContext(30 * time.Second)
	defer cancel()
	stop := context.AfterFunc(request, cancel)
	defer stop()
	release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if s.startupAttempted || s.paused.Load() {
		return nil
	}
	s.startupAttempted = true
	if request.Err() != nil || ctx.Err() != nil {
		return ErrTsubasaMeshUnavailable
	}
	profile, configured, err := load()
	if err != nil {
		return ErrTsubasaMeshUnavailable
	}
	if !configured {
		return nil
	}
	owner := makeOwner()
	if owner == nil {
		return ErrTsubasaMeshUnavailable
	}
	s.owner = owner
	if err := owner.Start(ctx, profile); err != nil || s.paused.Load() || request.Err() != nil || ctx.Err() != nil {
		// Retain exact ownership on uncertain cleanup; expose no upstream output.
		s.paused.Store(true)
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = owner.Stop(cleanup)
		return ErrTsubasaMeshOperation
	}
	s.admitted.Store(true)
	return nil
}
