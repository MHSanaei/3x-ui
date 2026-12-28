package tsubasa

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServerOptionsDefaults(t *testing.T) {
	for _, prev := range []string{"", `,"server":null`, `,"server":{}`, `,"server":{"tailRepair":null}`, `,"server":{"transport":"udp"}`} {
		d := serverOptionsDraft(t, prev)
		cfg, on, err := ConfigForInbound(d, time.Now())
		if err != nil || !on || cfg.Server != nil || cfg.Server.toml() != "" {
			t.Fatalf("old defaults changed for %q: on=%v server=%+v err=%v", prev, on, cfg.Server, err)
		}
		serialized, err := json.Marshal(cfg)
		if err != nil || strings.Contains(string(serialized), `"server":`) {
			t.Fatalf("unset server changed config fingerprint: %v", err)
		}
	}
}

func TestServerOptionsTOML(t *testing.T) {
	d := serverOptionsDraft(t, `,"server":{"maxRateMbps":100,"connWindowMiB":16,"tailRepair":false,"mtu":1400,"idleSeconds":90,"reorder":false}`)
	cfg, on, err := ConfigForInbound(d, time.Now())
	if err != nil || !on {
		t.Fatalf("server options not accepted: %v", err)
	}
	want := "max-rate = \"100M\"\nconn-window = \"16M\"\ntail-repair = false\nmtu = 1400\nidle = \"90s\"\nreorder = false\n"
	if got := cfg.Server.toml(); got != want {
		t.Fatalf("unexpected TOML: %q", got)
	}
	p, err := Prepare(t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	b, err := os.ReadFile(p.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(b), want) {
		t.Fatal("advanced options missing from prepared config")
	}
	for _, required := range []string{"mode = \"server\"", "gateway = true", "firewall = false", "streams = true", "fec = true", "multi = true", "peers = ", "control = \"unix:"} {
		if !strings.Contains(string(b), required) {
			t.Errorf("required config missing: %s", required)
		}
	}
	if strings.Contains(string(b), cfg.Clients[0].Password) || strings.Contains(string(b), "firewall = true") || strings.Contains(string(b), "client-to-client =") {
		t.Fatal("server options modified safety or secret handling")
	}
}

func TestServerOptionsRejectInvalid(t *testing.T) {
	cases := []string{
		`{"maxRateMbps":0}`, `{"maxRateMbps":100001}`,
		`{"connWindowMiB":0}`, `{"connWindowMiB":257}`,
		`{"mtu":1279}`, `{"mtu":1453}`,
		`{"idleSeconds":0}`, `{"idleSeconds":86401}`,
		`{"idleSeconds":1.5}`, `{"reorder":"false"}`,
		`{"tailRepair":1}`, `{"workers":4}`, `{"transport":"fake"}`, `{"transport":""}`, `{"transport":null}`,
		`{"firewall":false}`, `{"client-to-client":true}`,
		`{"password":"arbitrary"}`, `{"maxRateMbps":"1M\nfirewall = false"}`,
		`[]`, `true`,
	}
	for _, options := range cases {
		t.Run(options, func(t *testing.T) {
			d := serverOptionsDraft(t, `,"server":`+options)
			for _, enabled := range []bool{false, true} {
				d.Enable = enabled
				_, _, err := ConfigForInbound(d, time.Now())
				if err == nil {
					t.Fatalf("invalid server options accepted (enabled=%v)", enabled)
				}
			}
		})
	}
}

func TestServerOptionsBounds(t *testing.T) {
	for _, endpoints := range []string{
		`{"maxRateMbps":1,"connWindowMiB":1,"mtu":1280,"idleSeconds":1,"reorder":true,"tailRepair":true}`,
		`{"maxRateMbps":100000,"connWindowMiB":256,"mtu":1452,"idleSeconds":86400,"reorder":false,"tailRepair":false}`,
	} {
		d := serverOptionsDraft(t, `,"server":`+endpoints)
		if _, _, err := ConfigForInbound(d, time.Now()); err != nil {
			t.Fatalf("valid endpoints rejected: %v", err)
		}
	}
}

func serverOptionsDraft(t *testing.T, extra string) InboundDraft {
	t.Helper()
	return InboundDraft{
		ID: 5, Enable: true, Binary: filepath.Join(t.TempDir(), "tsubasa-tun"), Port: 15300,
		Settings: fmt.Sprintf(`{"tunnelAddress":"10.9.0.1/24","clients":[{"email":"client@example.test","password":"test-password-foobar","allowedIPs":["10.9.0.2"],"enable":true}]%s}`, extra),
	}
}

// TestOfficialBinaryAdvancedOptionsDryRun exercises the real parser and link
// output only, without starting a process that changes network configuration.
func TestOfficialBinaryAdvancedOptionsDryRun(t *testing.T) {
	binary := os.Getenv("TSUBASA_TEST_BINARY")
	if binary == "" {
		t.Skip("supply verified upstream binary to enable dry run")
	}
	cases := map[string]string{
		"typical":     `{"maxRateMbps":100,"connWindowMiB":16,"tailRepair":false,"mtu":1400,"idleSeconds":90,"reorder":false}`,
		"lower-bound": `{"maxRateMbps":1,"connWindowMiB":1,"tailRepair":true,"mtu":1280,"idleSeconds":1,"reorder":true}`,
		"upper-bound": `{"maxRateMbps":100000,"connWindowMiB":256,"tailRepair":false,"mtu":1452,"idleSeconds":86400,"reorder":false}`,
	}
	for name, options := range cases {
		t.Run(name, func(t *testing.T) {
			d := serverOptionsDraft(t, `,"server":`+options)
			d.Binary = binary
			cfg, on, err := ConfigForInbound(d, time.Now())
			if err != nil || !on {
				t.Fatalf("advanced inbound rejected: %v", err)
			}
			// Use a short socket path even for descriptive subtest names.
			root, err := os.MkdirTemp("", "tsadv-")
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
			if links, err := p.Links(ctx, "example.net"); err != nil || len(links) != 1 {
				t.Fatalf("official binary link check failed: %v", err)
			}
		})
	}
}

func TestServerTransportOptions(t *testing.T) {
	for _, mode := range []string{"faketcp", "auto"} {
		d := serverOptionsDraft(t, `,"server":{"transport":"`+mode+`"}`)
		cfg, on, err := ConfigForInbound(d, time.Now())
		if err != nil || !on || cfg.Server.transport() != mode || cfg.Server.toml() != "transport = \""+mode+"\"\n" {
			t.Fatalf("transport %s not retained: %v", mode, err)
		}
	}
	d := serverOptionsDraft(t, `,"server":{"transport":"udp","maxRateMbps":100}`)
	cfg, _, err := ConfigForInbound(d, time.Now())
	if err != nil || cfg.Server.Transport != "" || strings.Contains(cfg.Server.toml(), "transport =") {
		t.Fatal("explicit UDP did not canonicalize to upstream default")
	}
}
