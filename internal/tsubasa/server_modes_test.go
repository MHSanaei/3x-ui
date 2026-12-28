package tsubasa

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestServerModeDefaults(t *testing.T) {
	legacy := serverOptionsDraft(t, "")
	baseline, on, err := ConfigForInbound(legacy, time.Now())
	if err != nil || !on || !baseline.Gateway || baseline.Server != nil {
		t.Fatalf("legacy config invalid: %v", err)
	}
	d := serverOptionsDraft(t, `,"server":{"gateway":true,"streams":true,"clientToClient":false}`)
	d.Binary = legacy.Binary
	cfg, on, err := ConfigForInbound(d, time.Now())
	if err != nil || !on || cfg.Server != nil || !cfg.Gateway {
		t.Fatalf("explicit defaults did not canonicalize: %v", err)
	}
	a, _ := json.Marshal(baseline)
	b, _ := json.Marshal(cfg)
	if string(a) != string(b) {
		t.Fatal("explicit redundant modes changed canonical runtime identity")
	}
	d = serverOptionsDraft(t, `,"server":{"gateway":false}`)
	cfg, on, err = ConfigForInbound(d, time.Now())
	if err != nil || !on || cfg.Gateway || cfg.Server != nil {
		t.Fatalf("gateway opt-out not canonicalized: %v", err)
	}
}

func TestServerModeOptionsTOML(t *testing.T) {
	d := serverOptionsDraft(t, `,"server":{"gateway":false,"streams":false,"clientToClient":true,"reorderHoldMs":125,"reorderDepth":512,"tunMtu":1280}`)
	cfg, on, err := ConfigForInbound(d, time.Now())
	if err != nil || !on || cfg.Gateway || cfg.Server.streamsEnabled() || cfg.Server.ClientToClient == nil || !*cfg.Server.ClientToClient {
		t.Fatalf("mode config rejected: %v", err)
	}
	root, err := os.MkdirTemp("", "tsmode-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	p, err := Prepare(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	raw, err := os.ReadFile(p.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`gateway = false`, `streams = false`, `client-to-client = true`, `reorder-hold = "125ms"`, `reorder-depth = 512`, `tun-mtu = 1280`, `firewall = false`, `fec = true`, `multi = true`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("missing mode setting: %s", want)
		}
	}
}

func TestServerModeOptionDependencies(t *testing.T) {
	for _, obj := range []string{
		`{"streams":false,"maxRateMbps":100}`,
		`{"streams":false,"connWindowMiB":16}`,
		`{"streams":false,"tailRepair":false}`,
		`{"reorder":false,"reorderHoldMs":40}`,
		`{"reorder":false,"reorderDepth":256}`,
		`{"reorderDepth":257}`, `{"reorderDepth":8}`, `{"reorderDepth":8192}`,
		`{"reorderHoldMs":0}`, `{"reorderHoldMs":1001}`,
		`{"tunMtu":1279}`, `{"tunMtu":1381}`, `{"tunMtu":1.5}`,
		`{"gateway":"false"}`, `{"streams":1}`, `{"clientToClient":"true"}`,
	} {
		d := serverOptionsDraft(t, `,"server":`+obj)
		d.Enable = false
		if _, _, err := ConfigForInbound(d, time.Now()); err == nil {
			t.Fatalf("invalid disabled mode options accepted: %s", obj)
		}
	}
	for _, obj := range []string{
		`{"reorderHoldMs":1,"reorderDepth":16,"tunMtu":1280}`,
		`{"reorderHoldMs":1000,"reorderDepth":4096,"tunMtu":1380,"reorder":true}`,
		`{"streams":true,"tailRepair":false,"connWindowMiB":16}`,
		`{"mtu":1280,"tunMtu":1380}`, // inner fragmentation is supported by upstream
	} {
		d := serverOptionsDraft(t, `,"server":`+obj)
		if _, _, err := ConfigForInbound(d, time.Now()); err != nil {
			t.Fatalf("valid mode options rejected: %v", err)
		}
	}
}

func TestOfficialBinaryModeOptionsDryRun(t *testing.T) {
	binary := os.Getenv("TSUBASA_TEST_BINARY")
	if binary == "" {
		t.Skip("supply verified upstream binary")
	}
	d := serverOptionsDraft(t, `,"server":{"gateway":false,"streams":false,"clientToClient":true,"reorderHoldMs":125,"reorderDepth":512,"tunMtu":1280}`)
	d.Binary = binary
	cfg, on, err := ConfigForInbound(d, time.Now())
	if err != nil || !on {
		t.Fatalf("mode config rejected: %v", err)
	}
	root, err := os.MkdirTemp("", "tsmode-")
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
		t.Fatalf("official links rejected: %v", err)
	}
	for _, unsupported := range []string{"client-to-client", "gateway=", "streams=", "tun-mtu="} {
		if strings.Contains(links[0], unsupported) {
			t.Fatal("invented server option in client URI")
		}
	}
}
