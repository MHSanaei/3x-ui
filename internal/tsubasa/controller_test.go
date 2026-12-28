package tsubasa

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestControllerReconcileAndRevoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tsubasa-tun")
	script := "#!/bin/sh\n[ \"$1\" = -config ] && [ -f \"$2\" ] || exit 4\ncase \"$3\" in\n-check) exit 0;;\n'') exec sleep 30;;\n*) exit 6;;\nesac\n"
	if e := os.WriteFile(path, []byte(script), 0o700); e != nil {
		t.Fatal(e)
	}
	root := filepath.Join(t.TempDir(), "private")
	c := NewController(root)
	c.probe = func(context.Context, *Prepared) error { return nil }
	c.preflight = func(Config) error { return nil }
	c.resolveBinary = func(path string) (string, error) { return path, nil }
	c.verifyVersion = func(context.Context, string) error { return nil }
	defer c.Stop(context.Background())
	now := time.UnixMilli(100000)
	s := InboundSettings{TunnelAddress: "10.9.0.1/24", Clients: []RosterClient{{Email: "a", Password: "test-password-1234", AllowedIPs: []string{"10.9.0.2"}, Enable: true, ExpiryTime: 100100}}}
	b, _ := json.Marshal(s)
	d := InboundDraft{Binary: path, Enable: true, Port: 15300, Settings: string(b)}
	if e := c.Reconcile(context.Background(), d, now); e != nil || !c.Running() {
		t.Fatalf("start: %v", e)
	}
	first := c.prepared.Dir
	if e := c.Reconcile(context.Background(), d, now); e != nil || c.prepared.Dir != first {
		t.Fatal("unchanged reconcile restarted")
	}
	s.Clients[0].Password = "test-password-4567"
	b, _ = json.Marshal(s)
	d.Settings = string(b)
	if e := c.Reconcile(context.Background(), d, now); e != nil || c.prepared.Dir == first || !c.Running() {
		t.Fatalf("rotation failed: %v", e)
	}
	if _, e := os.Stat(first); !os.IsNotExist(e) {
		t.Fatal("old credential directory not removed")
	}
	if e := c.Reconcile(context.Background(), d, now.Add(time.Second)); e != nil || c.Running() {
		t.Fatalf("expired roster failed to stop: %v", e)
	}
}
