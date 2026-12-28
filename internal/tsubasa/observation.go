package tsubasa

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ProcessIdentity distinguishes the exact owned process across PID reuse and
// host reboots and PID namespaces. It is not a credential or a license to signal another process.
type ProcessIdentity struct {
	BootID       string
	PIDNamespace string
	PID          int
	StartTicks   uint64
}

func validPIDNamespace(value string) bool {
	if !strings.HasPrefix(value, "pid:[") || !strings.HasSuffix(value, "]") {
		return false
	}
	raw := value[5 : len(value)-1]
	inode, err := strconv.ParseUint(raw, 10, 64)
	return err == nil && inode > 0 && strconv.FormatUint(inode, 10) == raw
}

func (i ProcessIdentity) valid() bool {
	return i.validBase() && validPIDNamespace(i.PIDNamespace)
}

func (i ProcessIdentity) validBase() bool {
	id, err := uuid.Parse(i.BootID)
	return err == nil && id != uuid.Nil && id.String() == i.BootID && i.PID > 0 && i.StartTicks > 0
}

// UserObservation carries a complete, roster-checked sample from one ready,
// owned external process generation. Counters and timestamps remain read-only.
type UserObservation struct {
	Generation string
	StartedAt  time.Time
	CapturedAt time.Time
	Identity   ProcessIdentity
	Users      []ControlUser
}

// ObserveUsers never waits for reconciliation; busy or dead owners are invalid samples.
// The exact owned process is checked before and after the bounded private request.
func (c *Controller) ObserveUsers(ctx context.Context) (UserObservation, error) {
	var empty UserObservation
	if ctx == nil {
		return empty, errors.New("Tsubasa observation requires context")
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if !c.mu.TryLock() {
		return empty, errors.New("Tsubasa controller is busy")
	}
	defer c.mu.Unlock()
	return c.observeUsersLocked(ctx)
}

// observeUsersLocked performs the same identity-checked sample while the
// caller holds the controller lock for a bounded roster transition.
func (c *Controller) observeUsersLocked(ctx context.Context) (UserObservation, error) {
	var empty UserObservation
	if ctx == nil {
		return empty, errors.New("Tsubasa observation requires context")
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if c.prepared == nil || c.generation == "" || c.ReadyGeneration() != c.generation || c.startedAt.IsZero() || !c.identity.valid() || !c.manager.Running() {
		return empty, errors.New("no ready owned Tsubasa process")
	}
	match := func() bool {
		actual, err := readOwnedProcessIdentity(c.manager.pid())
		return err == nil && actual == c.identity && c.ReadyGeneration() == c.generation && c.manager.Running()
	}
	if !match() {
		return empty, errors.New("Tsubasa process identity changed before observation")
	}
	users, err := c.prepared.ReadUsers(ctx)
	if err != nil {
		return empty, err
	}
	if !rosterPeerNamesMatch(c.prepared.Config.Clients, users) {
		return empty, errors.New("Tsubasa user observation did not match the active roster")
	}
	if !match() {
		return empty, errors.New("Tsubasa process identity changed during observation")
	}
	return UserObservation{
		Generation: c.generation, StartedAt: c.startedAt, CapturedAt: time.Now().UTC(),
		Identity: c.identity, Users: users,
	}, nil
}
