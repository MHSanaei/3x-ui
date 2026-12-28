package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/tsubasamesh"
)

type meshLifecycleFixture struct {
	starts, stops, calls int
	startErr, stopErr    error
}

func (m *meshLifecycleFixture) Start(context.Context, tsubasamesh.Profile) error {
	m.starts++
	return m.startErr
}
func (m *meshLifecycleFixture) Stop(context.Context) error { m.stops++; return m.stopErr }
func (m *meshLifecycleFixture) Status(context.Context) (tsubasamesh.Status, error) {
	m.calls++
	return tsubasamesh.Status{SelfID: "0123456789abcdef"}, nil
}

func (m *meshLifecycleFixture) InviteRelay(context.Context) (tsubasamesh.Invitation, error) {
	m.calls++
	return tsubasamesh.Invitation{}, nil
}

func (m *meshLifecycleFixture) ShareTCP(context.Context, int) (tsubasamesh.Invitation, error) {
	m.calls++
	return tsubasamesh.Invitation{}, nil
}
func (m *meshLifecycleFixture) Revoke(context.Context, string) error { m.calls++; return nil }

func TestTsubasaMeshStartupOnceAndRestorePause(t *testing.T) {
	setupConflictDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	old := tsubasaMeshRuntime
	t.Cleanup(func() { tsubasaMeshRuntime = old; resumeDatabaseWork() })
	owner := &meshLifecycleFixture{}
	loads := 0
	load := func() (tsubasamesh.Profile, bool, error) { loads++; return tsubasamesh.Profile{}, true, nil }
	makeOwner := func() meshStartupOwner { return owner }
	tsubasaMeshRuntime = NewTsubasaMeshService(nil)
	if TsubasaMeshAdmitted() {
		t.Fatal("mesh was admitted without startup")
	}
	if err := tsubasaMeshRuntime.startConfigured(ctx, load, makeOwner); err != nil || !TsubasaMeshAdmitted() {
		t.Fatalf("authorized startup failed: %v", err)
	}
	if err := tsubasaMeshRuntime.startConfigured(ctx, load, makeOwner); err != nil || owner.starts != 1 || loads != 1 {
		t.Fatal("startup retried")
	}
	if status, err := tsubasaMeshRuntime.Status(ctx); err != nil || !status.Available {
		t.Fatal("started owner unavailable")
	}
	if err := pauseDatabaseWork(ctx); err != nil {
		t.Fatalf("restore pause failed: %v", err)
	}
	if owner.stops != 1 || TsubasaMeshAdmitted() {
		t.Fatal("restore did not stop and hide mesh")
	}
	resumeDatabaseWork()
	if err := tsubasaMeshRuntime.startConfigured(ctx, load, makeOwner); err != nil || owner.starts != 1 || loads != 1 {
		t.Fatal("restore resumed mesh")
	}
	if _, err := tsubasaMeshRuntime.InviteRelay(ctx); !errors.Is(err, ErrTsubasaMeshUnavailable) || owner.calls != 1 {
		t.Fatal("paused mesh performed operation")
	}
}

func TestTsubasaMeshAbsentAndFailedStartNeverRetry(t *testing.T) {
	setupConflictDB(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name              string
		configured        bool
		loadErr, startErr error
	}{
		{name: "absent"},
		{name: "bad profile", configured: true, loadErr: errors.New("private path")},
		{name: "failed owner", configured: true, startErr: errors.New("secret launch details")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewTsubasaMeshService(nil)
			owner := &meshLifecycleFixture{startErr: tc.startErr}
			loads := 0
			load := func() (tsubasamesh.Profile, bool, error) {
				loads++
				return tsubasamesh.Profile{}, tc.configured, tc.loadErr
			}
			makeOwner := func() meshStartupOwner { return owner }
			err := svc.startConfigured(ctx, load, makeOwner)
			if tc.loadErr != nil && !errors.Is(err, ErrTsubasaMeshUnavailable) || tc.startErr != nil && !errors.Is(err, ErrTsubasaMeshOperation) {
				t.Fatalf("unsanitized error: %v", err)
			}
			if svc.admitted.Load() {
				t.Fatal("failed/absent mesh admitted")
			}
			if err := svc.startConfigured(ctx, load, makeOwner); err != nil || loads != 1 {
				t.Fatal("retried startup")
			}
			if tc.startErr != nil && (owner.starts != 1 || owner.stops != 1 || svc.owner != owner) {
				t.Fatal("uncertain owner not retained")
			}
			if _, err := svc.InviteRelay(ctx); !errors.Is(err, ErrTsubasaMeshUnavailable) {
				t.Fatal("disabled owner accepted invitation")
			}
		})
	}
}

func TestTsubasaMeshRestoreStopFailureIsFailClosed(t *testing.T) {
	setupConflictDB(t)
	old := tsubasaMeshRuntime
	t.Cleanup(func() { tsubasaMeshRuntime = old; resumeDatabaseWork() })
	owner := &meshLifecycleFixture{stopErr: errors.New("private shutdown detail")}
	tsubasaMeshRuntime = NewTsubasaMeshService(owner)
	tsubasaMeshRuntime.admitted.Store(true)
	if err := pauseDatabaseWork(t.Context()); !errors.Is(err, ErrTsubasaMeshOperation) {
		t.Fatalf("restore accepted unconfirmed stop: %v", err)
	}
	if owner.stops != 1 || TsubasaMeshAdmitted() {
		t.Fatal("failed stop was advertised")
	}
	if _, err := tsubasaMeshRuntime.InviteRelay(t.Context()); !errors.Is(err, ErrTsubasaMeshUnavailable) {
		t.Fatal("failed stop reopened API")
	}
}
