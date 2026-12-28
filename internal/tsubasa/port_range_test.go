package tsubasa

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestListenPortRange(t *testing.T) {
	for _, tt := range []struct {
		start    int
		end      *int
		wantLast int
	}{
		{15300, nil, 15300},
		{15300, new(15300), 15300},
		{15300, new(15331), 15331},
		{65535, new(65535), 65535},
		{1, new(32), 32},
	} {
		first, last, err := ListenPortRange(tt.start, &ServerOptions{PortEnd: tt.end})
		if err != nil || first != tt.start || last != tt.wantLast {
			t.Fatalf("valid range rejected or altered: %d..%d, %v", first, last, err)
		}
	}
	for _, tt := range []struct{ start, end int }{{0, 1}, {65536, 65536}, {15300, 15299}, {15300, 15332}, {65535, 65536}, {15300, 0}, {15300, -1}} {
		if _, _, err := ListenPortRange(tt.start, &ServerOptions{PortEnd: &tt.end}); err == nil {
			t.Fatalf("invalid range accepted: %d..%d", tt.start, tt.end)
		}
	}
}

func TestRangeConfigSerialization(t *testing.T) {
	d := serverOptionsDraft(t, `,"server":{"portEnd":15300}`)
	cfg, on, err := ConfigForInbound(d, time.Now())
	if err != nil || !on || cfg.Server != nil {
		t.Fatalf("single-port legacy normalization lost: %v", err)
	}
	d = serverOptionsDraft(t, `,"server":{"portEnd":15331}`)
	cfg, on, err = ConfigForInbound(d, time.Now())
	if err != nil || !on || cfg.Server == nil || cfg.Server.PortEnd == nil || *cfg.Server.PortEnd != 15331 {
		t.Fatalf("range not stored: %v", err)
	}
	b, err := json.Marshal(cfg)
	if err != nil || !strings.Contains(string(b), `"portEnd":15331`) {
		t.Fatal("range omitted from runtime fingerprint")
	}
	root, err := os.MkdirTemp("", "tsrange-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	p, err := Prepare(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	out, err := os.ReadFile(p.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `listen = ":15300-15331"`) {
		t.Fatal("inclusive range missing from config")
	}
	d = serverOptionsDraft(t, `,"server":{"portEnd":15332}`)
	d.Enable = false
	if _, _, err := ConfigForInbound(d, time.Now()); err == nil {
		t.Fatal("invalid range permitted even on disabled inbound")
	}
}

// The official binary's -link output must continue to use the first port,
// not a literal range or undocumented new query parameter.
func TestOfficialBinaryRangeDryRun(t *testing.T) {
	binary := os.Getenv("TSUBASA_TEST_BINARY")
	if binary == "" {
		t.Skip("supply verified upstream binary to enable dry run")
	}
	for _, mode := range []string{"udp", "faketcp", "auto"} {
		t.Run(mode, func(t *testing.T) {
			d := serverOptionsDraft(t, `,"server":{"portEnd":15331,"transport":"`+mode+`"}`)
			d.Binary = binary
			cfg, on, err := ConfigForInbound(d, time.Now())
			if err != nil || !on {
				t.Fatalf("range rejected: %v", err)
			}
			root, err := os.MkdirTemp("", "tsrange-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(root)
			p, err := Prepare(root, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err = p.Check(ctx); err != nil {
				t.Fatal(err)
			}
			links, err := p.Links(ctx, "example.net")
			if err != nil || len(links) != 1 || !strings.Contains(links[0], "@example.net:15300?") {
				t.Fatalf("official range link first-port check failed: %v", err)
			}
		})
	}
}
