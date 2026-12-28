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
	c.transportReady = func(Config, int) error { return nil }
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
	if !c.MatchesConfig(d, now) {
		t.Fatal("ready running configuration did not match")
	}
	c.mu.Lock()
	matchedWhileBusy := c.MatchesConfig(d, now)
	c.mu.Unlock()
	if matchedWhileBusy {
		t.Fatal("busy reconciliation must not expose matching config")
	}
	first := c.prepared.Dir
	if e := c.Reconcile(context.Background(), d, now); e != nil || c.prepared.Dir != first {
		t.Fatal("unchanged reconcile restarted")
	}
	s.Clients[0].Password = "test-password-4567"
	b, _ = json.Marshal(s)
	d.Settings = string(b)
	if c.MatchesConfig(d, now) {
		t.Fatal("changed configuration matched the previous process")
	}
	if e := c.Reconcile(context.Background(), d, now); e != nil || c.prepared.Dir == first || !c.Running() {
		t.Fatalf("rotation failed: %v", e)
	}
	if !c.MatchesConfig(d, now) {
		t.Fatal("replacement configuration did not match")
	}
	if _, e := os.Stat(first); !os.IsNotExist(e) {
		t.Fatal("old credential directory not removed")
	}
	if e := c.Reconcile(context.Background(), d, now.Add(time.Second)); e != nil || c.Running() {
		t.Fatalf("expired roster failed to stop: %v", e)
	}
	if c.MatchesConfig(d, now) {
		t.Fatal("closed process matched")
	}
}

func TestBinaryVersionCompatibility(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   bool
	}{
		{"qualified minimum", "tsubasa-tun 313.33 (wire protocol 2; go1.27.5 linux/amd64; fec avx2)\n", true},
		{"new patch", "tsubasa-tun 313.43 (wire protocol 2; go1.27.5 linux/amd64; fec avx2)\n", true},
		{"later compatible patch metadata", "tsubasa-tun 313.44 (wire protocol 2; go1.27.6 linux/arm64; fec neon)\r\n", true},
		{"older patch", "tsubasa-tun 313.32 (wire protocol 2; go1.27.5 linux/amd64; fec avx2)", false},
		{"old generation", "tsubasa-tun 312.99 (wire protocol 2; build)", false},
		{"unknown new generation", "tsubasa-tun 314.1 (wire protocol 2; build)", false},
		{"unknown wire protocol", "tsubasa-tun 313.43 (wire protocol 3; build)", false},
		{"legacy wire protocol", "tsubasa-tun 313.43 (wire protocol 1; build)", false},
		{"missing wire protocol", "tsubasa-tun 313.43 (build)", false},
		{"wrong name", "other 313.43 (wire protocol 2; build)", false},
		{"prerelease", "tsubasa-tun 313.43-rc1 (wire protocol 2; build)", false},
		{"three components", "tsubasa-tun 313.43.1 (wire protocol 2; build)", false},
		{"noncanonical number", "tsubasa-tun 313.043 (wire protocol 2; build)", false},
		{"overflow", "tsubasa-tun 313.4294967296 (wire protocol 2; build)", false},
		{"ambiguous multiline", "tsubasa-tun 313.43 (wire protocol 2; build)\nother output", false},
		{"ambiguous wire protocol", "tsubasa-tun 313.43 (wire protocol 2; build (wire protocol 3))", false},
		{"missing build information", "tsubasa-tun 313.43 (wire protocol 2; )", false},
		{"truncated", "tsubasa-tun 313.43", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validateBinaryVersionOutput(tt.output); (got == nil) != tt.want {
				t.Fatalf("accept=%v, want %v: %v", got == nil, tt.want, got)
			}
		})
	}
}
