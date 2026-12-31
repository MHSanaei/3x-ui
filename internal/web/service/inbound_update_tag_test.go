package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// changing an inbound's port must re-derive an auto-generated tag, both in
// the persisted row and in the value returned to the caller (the API
// response the UI renders). The UI round-trips the old tag in a hidden
// field, so the update arrives carrying the stale tag.
func TestUpdateInbound_RegeneratesAutoTagOnPortChange(t *testing.T) {
	setupConflictDB(t)
	seedInboundConflict(t, "in-22435-tcp", "0.0.0.0", 22435, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`)

	var existing model.Inbound
	if err := database.GetDB().Where("tag = ?", "in-22435-tcp").First(&existing).Error; err != nil {
		t.Fatalf("read seeded row: %v", err)
	}

	svc := &InboundService{}
	update := existing
	update.Port = 33000
	update.Tag = "in-22435-tcp"
	got, _, err := svc.UpdateInbound(&update)
	if err != nil {
		t.Fatalf("UpdateInbound: %v", err)
	}

	var reloaded model.Inbound
	if err := database.GetDB().First(&reloaded, existing.Id).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Tag != "in-33000-tcp" {
		t.Fatalf("persisted tag = %q, want in-33000-tcp", reloaded.Tag)
	}
	if got.Tag != "in-33000-tcp" {
		t.Fatalf("returned tag = %q, want in-33000-tcp", got.Tag)
	}
}

// a node-scoped inbound (tag carries the "n1-" prefix) must keep that prefix
// when its port changes, even if the caller omits nodeId in the update body —
// the node can't be migrated, so the stored NodeID drives the tag. The runtime
// manager isn't wired in unit tests, so UpdateInbound returns a runtime error
// for node inbounds before persisting; we assert on the tag it computed (set on
// the returned object) which is what the save would use.
func TestUpdateInbound_NodeTagKeepsPrefixWhenNodeIdOmitted(t *testing.T) {
	setupConflictDB(t)
	seedInboundConflictNode(t, "n1-in-443-tcp", "0.0.0.0", 443, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`, new(1))

	var existing model.Inbound
	if err := database.GetDB().Where("tag = ?", "n1-in-443-tcp").First(&existing).Error; err != nil {
		t.Fatalf("read seeded row: %v", err)
	}

	svc := &InboundService{}
	update := existing
	update.Port = 8443
	update.Tag = "n1-in-443-tcp"
	update.NodeID = nil
	got, _, _ := svc.UpdateInbound(&update)
	if got.Tag != "n1-in-8443-tcp" {
		t.Fatalf("node prefix must survive a port change, got %q", got.Tag)
	}
}

// A node inbound sharing a port with a local inbound must stay editable: the
// port-conflict check is scoped to the inbound's stored NodeID, not the body's.
func TestUpdateInbound_NodeInboundNotBlockedByLocalSamePort(t *testing.T) {
	setupConflictDB(t)
	seedInboundConflict(t, "in-10000-tcp", "0.0.0.0", 10000, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`)
	seedInboundConflictNode(t, "n1-in-10000-tcp", "0.0.0.0", 10000, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`, new(1))

	var nodeInbound model.Inbound
	if err := database.GetDB().Where("tag = ?", "n1-in-10000-tcp").First(&nodeInbound).Error; err != nil {
		t.Fatalf("read seeded node row: %v", err)
	}

	svc := &InboundService{}
	update := nodeInbound
	update.Listen = "10.0.0.5"
	update.NodeID = nil
	_, _, err := svc.UpdateInbound(&update)

	if err != nil && strings.Contains(err.Error(), "already used") {
		t.Fatalf("node inbound edit wrongly rejected as a port conflict: %v", err)
	}
}

// a tag the user set by hand (doesn't match the canonical shape) survives a
// port change untouched.
func TestUpdateInbound_KeepsCustomTagOnPortChange(t *testing.T) {
	setupConflictDB(t)
	seedInboundConflict(t, "my-custom-tag", "0.0.0.0", 22435, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`)

	var existing model.Inbound
	if err := database.GetDB().Where("tag = ?", "my-custom-tag").First(&existing).Error; err != nil {
		t.Fatalf("read seeded row: %v", err)
	}

	svc := &InboundService{}
	update := existing
	update.Port = 33000
	update.Tag = "my-custom-tag"
	got, _, err := svc.UpdateInbound(&update)
	if err != nil {
		t.Fatalf("UpdateInbound: %v", err)
	}

	var reloaded model.Inbound
	if err := database.GetDB().First(&reloaded, existing.Id).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Tag != "my-custom-tag" {
		t.Fatalf("persisted tag = %q, want my-custom-tag", reloaded.Tag)
	}
	if got.Tag != "my-custom-tag" {
		t.Fatalf("returned tag = %q, want my-custom-tag", got.Tag)
	}
}

// Up to v3.13.5 a tag called XHTTP over HTTP/3 "tcp", and a listed "tcp" was "tcp" over mKCP too.
func TestUpdateInbound_TagOfTheFormerTransportRule(t *testing.T) {
	const (
		h3     = `{"network":"xhttp","security":"tls","tlsSettings":{"alpn":["h3"]}}`
		h3h2   = `{"network":"xhttp","security":"tls","tlsSettings":{"alpn":["h3","h2"]}}`
		kcp    = `{"network":"kcp"}`
		vless  = `{"decryption":"none","clients":[]}`
		ss     = `{"method":"aes-256-gcm","password":"p","network":"tcp,udp","clients":[]}`
		tunnel = `{"allowedNetwork":"tcp"}`
	)
	cases := []struct {
		name             string
		tag              string
		protocol         model.Protocol
		stream, settings string
		edit             func(*model.Inbound)
		push             bool
		want             string
	}{
		{"h3 to another port", "in-443-tcp", model.VLESS, h3, vless, func(ib *model.Inbound) { ib.Port = 8443 }, false, "in-8443-udp"},
		{"numbered h3 to another port", "in-443-tcp-2", model.VLESS, h3, vless, func(ib *model.Inbound) { ib.Port = 8443 }, false, "in-8443-udp"},
		{"Shadowsocks over mKCP to another port", "in-443-tcpudp", model.Shadowsocks, kcp, ss, func(ib *model.Inbound) { ib.Port = 8443 }, false, "in-8443-udp"},
		{"Tunnel over mKCP to another port", "in-443-tcp", model.Tunnel, kcp, tunnel, func(ib *model.Inbound) { ib.Port = 8443 }, false, "in-8443-udp"},
		{"h3 with another remark", "in-443-tcp", model.VLESS, h3, vless, func(ib *model.Inbound) { ib.Remark = "renamed" }, false, "in-443-tcp"},
		{"a push from a master with the former rule", "in-443-tcp", model.VLESS, h3h2, vless, func(ib *model.Inbound) { ib.StreamSettings = h3 }, true, "in-443-tcp"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setupConflictDB(t)
			stored := model.Inbound{UserId: 1, Tag: c.tag, Port: 443, Protocol: c.protocol, StreamSettings: c.stream, Settings: c.settings}
			if err := database.GetDB().Create(&stored).Error; err != nil {
				t.Fatal(err)
			}
			update := stored
			c.edit(&update)
			if _, _, err := (&InboundService{FromNodeSync: c.push}).UpdateInbound(&update); err != nil {
				t.Fatal(err)
			}
			var got model.Inbound
			if err := database.GetDB().First(&got, stored.Id).Error; err != nil {
				t.Fatal(err)
			}
			if got.Tag != c.want {
				t.Errorf("tag = %q, want %q", got.Tag, c.want)
			}
		})
	}
}

func TestUpdateInbound_PreservesShareAddressFieldsWhenOmitted(t *testing.T) {
	setupConflictDB(t)

	existing := model.Inbound{
		Tag:               "in-443-tcp",
		Enable:            true,
		Listen:            "0.0.0.0",
		Port:              443,
		Protocol:          model.VLESS,
		StreamSettings:    `{"network":"tcp"}`,
		Settings:          `{"clients":[]}`,
		ShareAddrStrategy: "custom",
		ShareAddr:         "  edge.example.com  ",
	}
	if err := database.GetDB().Create(&existing).Error; err != nil {
		t.Fatalf("seed inbound: %v", err)
	}

	update := existing
	update.Remark = "updated"
	update.ShareAddrStrategy = ""
	update.ShareAddr = ""

	svc := &InboundService{}
	got, _, err := svc.UpdateInbound(&update)
	if err != nil {
		t.Fatalf("UpdateInbound: %v", err)
	}

	var reloaded model.Inbound
	if err := database.GetDB().First(&reloaded, existing.Id).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.ShareAddrStrategy != "custom" || reloaded.ShareAddr != "edge.example.com" {
		t.Fatalf("persisted share fields = (%q, %q), want (custom, edge.example.com)", reloaded.ShareAddrStrategy, reloaded.ShareAddr)
	}
	if got.ShareAddrStrategy != "custom" || got.ShareAddr != "edge.example.com" {
		t.Fatalf("returned share fields = (%q, %q), want (custom, edge.example.com)", got.ShareAddrStrategy, got.ShareAddr)
	}
}

func TestNormalizeInboundShareAddressStrict_RequiresHostOnly(t *testing.T) {
	tests := []struct {
		name    string
		addr    string
		want    string
		wantErr bool
	}{
		{name: "hostname", addr: " edge.example.com ", want: "edge.example.com"},
		{name: "ipv4", addr: "203.0.113.10", want: "203.0.113.10"},
		{name: "bare ipv6", addr: "2001:db8::1", want: "[2001:db8::1]"},
		{name: "bracketed ipv6", addr: "[2001:db8::2]", want: "[2001:db8::2]"},
		{name: "scheme rejected", addr: "https://edge.example.com", wantErr: true},
		{name: "port rejected", addr: "edge.example.com:8443", wantErr: true},
		{name: "bracketed ipv6 port rejected", addr: "[2001:db8::1]:8443", wantErr: true},
		{name: "path rejected", addr: "edge.example.com/path", wantErr: true},
		{name: "space rejected", addr: "bad host", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inbound := &model.Inbound{
				ShareAddrStrategy: "custom",
				ShareAddr:         tt.addr,
			}
			err := normalizeInboundShareAddressStrict(inbound)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("normalizeInboundShareAddressStrict(%q) expected error", tt.addr)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizeInboundShareAddressStrict(%q): %v", tt.addr, err)
			}
			if inbound.ShareAddr != tt.want {
				t.Fatalf("ShareAddr = %q, want %q", inbound.ShareAddr, tt.want)
			}
		})
	}
}

func TestNormalizeInboundShareAddressStrictDropsMtprotoCustomAddress(t *testing.T) {
	inbound := &model.Inbound{
		Protocol: model.MTProto, ShareAddrStrategy: "custom", ShareAddr: "proxy.example.com",
	}
	if err := normalizeInboundShareAddressStrict(inbound); err != nil {
		t.Fatalf("normalizeInboundShareAddressStrict: %v", err)
	}
	if inbound.ShareAddrStrategy != "listen" || inbound.ShareAddr != "" {
		t.Fatalf("share fields = (%q, %q), want (listen, empty)", inbound.ShareAddrStrategy, inbound.ShareAddr)
	}
}
