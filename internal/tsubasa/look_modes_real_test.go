package tsubasa

import (
	"context"
	"net/url"
	"os"
	"testing"
	"time"
)

func lookModeDraft(t *testing.T, mode, transport string) InboundDraft {
	t.Helper()
	// Numeric pin is used solely in the isolated guest's dummy endpoint.
	return serverOptionsDraft(t, `,"server":{"gateway":false,"transport":"`+transport+`"},"link":{"mode":"`+mode+`","hostname":"public.example.com","fallbackIPv4":"93.184.216.34"}`)
}

func TestOfficialBinaryLookModesDryRun(t *testing.T) {
	binary := os.Getenv("TSUBASA_TEST_BINARY")
	if binary == "" {
		t.Skip("supply verified upstream binary")
	}
	for _, tc := range []struct{ mode, transport string }{{"quic", "udp"}, {"tls", "faketcp"}} {
		t.Run(tc.mode, func(t *testing.T) {
			d := lookModeDraft(t, tc.mode, tc.transport)
			d.Binary = binary
			cfg, on, err := ConfigForInbound(d, time.Now())
			if err != nil || !on {
				t.Fatalf("look config rejected: %v", err)
			}
			root, err := os.MkdirTemp("", "tslook-")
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
			if err != nil || len(links) != 1 {
				t.Fatalf("official look link rejected: %v", err)
			}
			u, err := url.Parse(links[0])
			if err != nil || u.Query().Get("look") != tc.mode || u.Query().Get("obfs") != "" {
				t.Fatal("official emitted link look mode mismatch")
			}
			if tc.transport == "faketcp" && u.Query().Get("transport") != "faketcp" {
				t.Fatal("official TLS look link missing FakeTCP transport")
			}
		})
	}
}
