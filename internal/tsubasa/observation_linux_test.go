//go:build linux

package tsubasa

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOwnedObservationGeneration(t *testing.T) {
	root, err := os.MkdirTemp("", "ts-obs-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	binary := filepath.Join(root, "tsubasa-test")
	script := "#!/bin/sh\n[ \"$3\" = -check ] && exit 0\nexec sleep 30\n"
	if err = os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	c := NewController(filepath.Join(root, "runtime"))
	c.resolveBinary = func(p string) (string, error) { return p, nil }
	c.verifyVersion = func(context.Context, string) error { return nil }
	c.preflight = func(Config) error { return nil }
	c.probe = func(context.Context, *Prepared) error { return nil }
	c.transportReady = func(Config, int) error { return nil }
	defer c.Stop(context.Background())
	ctx := context.Background()
	if c.ReadyGeneration() != "" {
		t.Fatal("unstarted process is ready")
	}
	if _, err = c.ObserveUsers(ctx); err == nil {
		t.Fatal("unstarted observation accepted")
	}
	d := serverOptionsDraft(t, "")
	d.Binary = binary
	if err = c.Reconcile(ctx, d, time.Now()); err != nil {
		t.Fatal(err)
	}
	startServer := func() (*atomic.Value, func()) {
		t.Helper()
		l, e := net.Listen("unix", c.prepared.SocketPath)
		if e != nil {
			t.Fatal(e)
		}
		name := c.prepared.Config.Clients[0].Name
		var body atomic.Value
		body.Store("[" + strings.ReplaceAll(controlUserRow, "peer_123", name) + "]")
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/users" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = fmt.Fprint(w, body.Load().(string))
		})}
		go func() { _ = server.Serve(l) }()
		return &body, func() { _ = server.Close(); _ = l.Close() }
	}
	body, stop := startServer()
	defer stop()
	first, err := c.ObserveUsers(ctx)
	if err != nil || first.Generation == "" || !first.Identity.valid() || first.StartedAt.IsZero() || first.CapturedAt.Before(first.StartedAt) || len(first.Users) != 1 {
		t.Fatalf("ready observation invalid: %v", err)
	}
	if c.ReadyGeneration() != first.Generation {
		t.Fatal("ready generation differs from observation")
	}
	if gone, err := OwnedProcessGone(first.Identity); err != nil || gone {
		t.Fatalf("live owned identity was not confirmed: %v", err)
	}
	c.mu.Lock()
	_, busyErr := c.ObserveUsers(ctx)
	c.mu.Unlock()
	if busyErr == nil {
		t.Fatal("busy controller observed")
	}
	body.Store("[]")
	if c.ReadyGeneration() != first.Generation {
		t.Fatal("running generation changed unexpectedly")
	}
	if _, err = c.ObserveUsers(ctx); err == nil {
		t.Fatal("inexact roster observation accepted")
	}
	body.Store("[" + strings.ReplaceAll(controlUserRow, "peer_123", c.prepared.Config.Clients[0].Name) + "]")
	if err = c.Reconcile(ctx, d, time.Now()); err != nil {
		t.Fatal(err)
	}
	same, err := c.ObserveUsers(ctx)
	if err != nil || same.Generation != first.Generation || same.Identity != first.Identity || !same.StartedAt.Equal(first.StartedAt) {
		t.Fatalf("unchanged runtime identity changed: %v", err)
	}
	stop()
	var s InboundSettings
	if err = json.Unmarshal([]byte(d.Settings), &s); err != nil {
		t.Fatal(err)
	}
	s.Clients[0].Password = "changed-fixture-password"
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	d.Settings = string(raw)
	if err = c.Reconcile(ctx, d, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, stopSecond := startServer()
	defer stopSecond()
	second, err := c.ObserveUsers(ctx)
	if err != nil || second.Generation == first.Generation || second.Identity == first.Identity {
		t.Fatalf("replacement runtime identity not renewed: %v", err)
	}
	if c.ReadyGeneration() != second.Generation {
		t.Fatal("replacement ready generation differs from observation")
	}
	if gone, err := OwnedProcessGone(first.Identity); err != nil || !gone {
		t.Fatalf("old process not confirmed gone: %v", err)
	}
	stopSecond()
	if err = c.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if c.ReadyGeneration() != "" {
		t.Fatal("stopped generation remained ready")
	}
	if _, err = c.ObserveUsers(ctx); err == nil {
		t.Fatal("stopped observation accepted")
	}
	if gone, err := OwnedProcessGone(second.Identity); err != nil || !gone {
		t.Fatalf("stopped process not confirmed gone: %v", err)
	}
	// Unexpected loss of the exact owned dummy process must clear the
	// published generation even without a controller Stop or DB transition.
	if err = c.Reconcile(ctx, d, time.Now()); err != nil {
		t.Fatal(err)
	}
	thirdIdentity := c.identity
	if c.ReadyGeneration() == "" || !thirdIdentity.valid() {
		t.Fatal("dummy replacement was not ready")
	}
	c.manager.mu.Lock()
	child, done := c.manager.cmd.Process, c.manager.done
	c.manager.mu.Unlock()
	if err = child.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("owned dummy child did not exit")
	}
	if c.ReadyGeneration() != "" || c.Running() {
		t.Fatal("unexpected child exit left stale ready generation")
	}
	if _, err = c.ObserveUsers(ctx); err == nil {
		t.Fatal("exited child still returned observation")
	}
	if gone, err := OwnedProcessGone(thirdIdentity); err != nil || !gone {
		t.Fatalf("unexpectedly exited owned identity not confirmed gone: %v", err)
	}
}
