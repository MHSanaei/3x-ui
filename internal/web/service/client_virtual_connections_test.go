package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A Host on an OpenVPN inbound must replace the inbound's own listen address,
// the same way every non-virtual inbound advertises its Host endpoints.
func TestVirtualConnectionsUsesHostAddressForOpenVPN(t *testing.T) {
	initInboundFeaturesTestDB(t)
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	db := database.GetDB()
	inbound := &model.Inbound{
		UserId: 1, Enable: true, Tag: "vpn-host", Protocol: model.OpenVPN,
		Listen: "203.0.113.5", Port: 1194,
		Settings: `{"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`,
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	client := &model.ClientRecord{Email: "host@vpn.example", SubID: "sub-host", Password: "pass", Enable: true}
	if err := db.Create(client).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatalf("link client: %v", err)
	}
	if err := db.Create(&model.Host{
		InboundId: inbound.Id, GroupId: "host-group", Remark: "vpn-host",
		Address: "vpn.example.test", Port: 1195,
	}).Error; err != nil {
		t.Fatalf("create host: %v", err)
	}

	connections, err := (&ClientService{}).VirtualConnections(client.Email, "panel.example.com")
	if err != nil {
		t.Fatalf("VirtualConnections: %v", err)
	}
	if len(connections) != 1 {
		t.Fatalf("connections = %d, want 1", len(connections))
	}
	if got, want := connections[0].Server, "vpn.example.test"; got != want {
		t.Fatalf("server = %q, want %q", got, want)
	}
	if got, want := connections[0].Port, 1195; got != want {
		t.Fatalf("port = %d, want %d", got, want)
	}
}

// Without a Host address the inbound's own listen address must win over the
// request host the panel was opened on.
func TestVirtualConnectionsFallsBackToInboundAddressForOpenVPN(t *testing.T) {
	initInboundFeaturesTestDB(t)
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	db := database.GetDB()
	inbound := &model.Inbound{
		UserId: 1, Enable: true, Tag: "vpn-no-host", Protocol: model.OpenVPN,
		Listen: "203.0.113.5", Port: 1194,
		Settings: `{"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`,
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	client := &model.ClientRecord{Email: "plain@vpn.example", SubID: "sub-plain", Password: "pass", Enable: true}
	if err := db.Create(client).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatalf("link client: %v", err)
	}

	connections, err := (&ClientService{}).VirtualConnections(client.Email, "panel.example.com")
	if err != nil {
		t.Fatalf("VirtualConnections: %v", err)
	}
	if len(connections) != 1 {
		t.Fatalf("connections = %d, want 1", len(connections))
	}
	if got, want := connections[0].Server, "203.0.113.5"; got != want {
		t.Fatalf("server = %q, want %q", got, want)
	}
}
