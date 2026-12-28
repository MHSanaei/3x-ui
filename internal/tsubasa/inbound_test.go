package tsubasa

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestConfigForInboundFiltersRoster(t *testing.T) {
	now := time.UnixMilli(100000)
	s := InboundSettings{TunnelAddress: "10.9.0.1/24", Clients: []RosterClient{{Email: "a@example.test", Password: "test-password-foobar", AllowedIPs: []string{"10.9.0.2/32"}, Enable: true}, {Email: "b@example.test", Password: "test-password-barfoo", AllowedIPs: []string{"10.9.0.3"}, Enable: true, ExpiryTime: 99999}, {Email: "off", Password: "test-password-offfff", AllowedIPs: []string{"10.9.0.4"}, Enable: false}}}
	encode := func() string { b, _ := json.Marshal(s); return string(b) }
	d := InboundDraft{ID: 5, Enable: true, Binary: filepath.Join(t.TempDir(), "tsubasa-tun"), Port: 15300, Settings: encode()}
	cfg, on, e := ConfigForInbound(d, now)
	if e != nil || !on || len(cfg.Clients) != 1 || cfg.Clients[0].IP != "10.9.0.2" || cfg.Clients[0].Name != stablePeerName("a@example.test") {
		t.Fatalf("unexpected active config: on=%v count=%d err=%v", on, len(cfg.Clients), e)
	}
	d.Enable = false
	_, on, e = ConfigForInbound(d, now)
	if on || e != nil {
		t.Fatalf("disabled should stop, on=%v err=%v", on, e)
	}
	d.Enable = true
	s.Clients[1].AllowedIPs = []string{"10.9.0.2/32"}
	d.Settings = encode()
	if _, _, e = ConfigForInbound(d, now); e == nil {
		t.Fatal("duplicate saved address accepted")
	}
	s.Clients[1].AllowedIPs = []string{"10.9.0.3"}
	s.Clients[0].TotalGB = 1
	d.Settings = encode()
	if _, _, e = ConfigForInbound(d, now); e == nil {
		t.Fatal("unsupported quota accepted")
	}
	s.Clients = nil
	d.Settings = encode()
	_, on, e = ConfigForInbound(d, now)
	if on || e != nil {
		t.Fatalf("empty draft must not launch: %v %v", on, e)
	}
	id := 1
	d.NodeID = &id
	if _, _, e = ConfigForInbound(d, now); e == nil {
		t.Fatal("remote node accepted")
	}
}
