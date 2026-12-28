package tsubasa

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func dualStackDraft(t *testing.T, network, ipv6 string) InboundDraft {
	t.Helper()
	d := serverOptionsDraft(t, "")
	s := InboundSettings{
		TunnelAddress: "10.253.0.1/24", TunnelAddressV6: network,
		Clients: []RosterClient{{Email: "fixture@example.invalid", Password: "isolated-fixture-secret-123", AllowedIPs: []string{"10.253.0.2", ipv6}, Enable: true}},
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	d.Settings = string(b)
	return d
}

func TestDualStackConfig(t *testing.T) {
	d := dualStackDraft(t, "FD09:0000::1/64", "FD09:0000::2/128")
	cfg, on, err := ConfigForInbound(d, time.Now())
	if err != nil || !on || cfg.TunnelAddressV6 != "fd09::1/64" || len(cfg.Clients) != 1 || cfg.Clients[0].IPv6 != "fd09::2" {
		t.Fatalf("dual-stack config not normalized: %v", err)
	}
	peer, bits, ok := ActivePeer(d, time.Now(), "fixture@example.invalid")
	if !ok || peer.AddressQuery(bits) != "10.253.0.2/24,fd09::2/64" {
		t.Fatal("dual-stack active peer query missing")
	}
	root, err := os.MkdirTemp("", "tsv6-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	p, err := Prepare(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	conf, err := os.ReadFile(p.ConfigPath)
	if err != nil || !strings.Contains(string(conf), `tun-addr = "10.253.0.1/24,fd09::1/64"`) {
		t.Fatalf("missing dual-stack config: %v", err)
	}
	roster, err := os.ReadFile(p.PeersPath)
	if err != nil || !strings.Contains(string(roster), `ips = ["10.253.0.2", "fd09::2"]`) {
		t.Fatalf("missing dual-stack peer roster: %v", err)
	}
}

func TestDualStackRejectInvalid(t *testing.T) {
	for _, tt := range []struct{ network, addr string }{
		{"", "fd09::2"},
		{"fc00::1/64", "fc00::2"},
		{"2001:db8::1/64", "2001:db8::2"},
		{"fd09::1/48", "fd09::2"},
		{"fd09::/64", "fd09::2"},
		{"fd09::1/64", "fd09::1"},
		{"fd09::1/64", "fd09::"},
		{"fd09::1/64", "fd0a::2"},
		{"fd09::1/64", "fd09::2/64"},
		{"fd09::1/64", "fd09::2%eth0"},
		{"fd09::1/64", "::ffff:10.253.0.2"},
		{"fd09::1/64", "10.253.0.3"},
	} {
		d := dualStackDraft(t, tt.network, tt.addr)
		d.Enable = false
		if _, _, err := ConfigForInbound(d, time.Now()); err == nil {
			t.Fatal("invalid disabled dual-stack draft accepted")
		}
	}
	d := dualStackDraft(t, "fd09::1/64", "fd09::2")
	var s InboundSettings
	if err := json.Unmarshal([]byte(d.Settings), &s); err != nil {
		t.Fatal(err)
	}
	s.Clients = append(s.Clients, RosterClient{Email: "disabled", Password: "another-disabled-secret", AllowedIPs: []string{"10.253.0.3", "fd09::2/128"}, Enable: false})
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	d.Settings = string(b)
	if _, _, err := ConfigForInbound(d, time.Now()); err == nil {
		t.Fatal("duplicate IPv6 in disabled roster accepted")
	}
	for _, list := range [][]string{{"10.253.0.2"}, {"fd09::2", "fd09::3"}, {"10.253.0.2", "fd09::2", "fd09::3"}} {
		if _, _, err := ParseClientAddresses(list, true); err == nil {
			t.Fatal("invalid address cardinality accepted")
		}
	}
	v4, v6, err := ParseClientAddresses([]string{"FD09:0:0:0::2/128", "10.253.0.2/32"}, true)
	if err != nil || v4 != "10.253.0.2" || v6 != "fd09::2" {
		t.Fatalf("canonical reversed input rejected: %v", err)
	}
}

func TestOfficialBinaryDualStackDryRun(t *testing.T) {
	binary := os.Getenv("TSUBASA_TEST_BINARY")
	if binary == "" {
		t.Skip("supply verified upstream binary to enable dry run")
	}
	d := dualStackDraft(t, "fd09::1/64", "fd09::2/128")
	d.Binary = binary
	cfg, on, err := ConfigForInbound(d, time.Now())
	if err != nil || !on {
		t.Fatalf("dual-stack draft rejected: %v", err)
	}
	root, err := os.MkdirTemp("", "tsv6-")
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
		t.Fatalf("official dual stack links mismatch: %v", err)
	}
}
