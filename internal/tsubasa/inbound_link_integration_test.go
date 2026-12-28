package tsubasa

import (
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

func TestInboundLinkOptionIntegration(t *testing.T) {
	for _, object := range []string{"", `,"link":null`, `,"link":{}`, `,"link":{"mode":"obfs"}`} {
		d := serverOptionsDraft(t, object)
		cfg, on, err := ConfigForInbound(d, time.Now())
		if err != nil || !on || cfg.Link != nil {
			t.Fatalf("default link no longer normalized: %v", err)
		}
		b, err := json.Marshal(cfg)
		if err != nil || strings.Contains(string(b), `"link":`) {
			t.Fatalf("default link changed config fingerprint: %v", err)
		}
	}
	// These are parser-only fixture values. No request is made to the address.
	d := serverOptionsDraft(t, `,"link":{"mode":"quic","hostname":"public.example.com","fallbackIPv4":"93.184.216.34"}`)
	cfg, on, err := ConfigForInbound(d, time.Now())
	if err != nil || !on || cfg.Link == nil {
		t.Fatalf("nondefault link rejected: %v", err)
	}
	root, err := os.MkdirTemp("", "tslink-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	p, err := Prepare(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	b, err := os.ReadFile(p.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "look = \"quic\"\nlook-site = \"93.184.216.34:443\"\n"
	if !strings.HasSuffix(string(b), want) {
		t.Fatal("configured link's fixed server fallback not emitted")
	}
	d.ListenIP = "93.184.216.34"
	if _, _, err := ConfigForInbound(d, time.Now()); err == nil {
		t.Fatal("fallback equal to listening address accepted")
	}
	d = serverOptionsDraft(t, `,"link":{"mode":"obfs","fallbackIPv4":"93.184.216.34"}`)
	d.Enable = false
	if _, _, err := ConfigForInbound(d, time.Now()); err == nil {
		t.Fatal("invalid link accepted on disabled inbound")
	}
}

func TestPinnedFallbackNetworkConflicts(t *testing.T) {
	p := netip.MustParsePrefix("10.9.0.1/24")
	o := &LinkOptions{Mode: "quic", Hostname: "public.example.com", FallbackIPv4: "93.184.216.34"}
	addr := func(s string) net.Addr {
		t.Helper()
		ip, ipnet, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		ipnet.IP = ip
		return ipnet
	}
	if err := checkNetworkConflicts(p, o, []net.Addr{addr("93.184.216.33/24")}); err != nil {
		t.Fatalf("unrelated interface address rejected: %v", err)
	}
	if err := checkNetworkConflicts(p, o, []net.Addr{addr("93.184.216.34/24")}); err == nil {
		t.Fatal("local interface address accepted as pinned fallback")
	}
	if err := checkNetworkConflicts(p, nil, []net.Addr{addr("10.9.0.42/24")}); err == nil {
		t.Fatal("existing subnet-overlap guard lost")
	}
}
