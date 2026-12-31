package sub

import (
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestVirtualOnlySubscriptionIsEnabledAndExposesCredentials(t *testing.T) {
	initSubDB(t)
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	const email, subID = "alice@vpn.example", "sub-virtual-only"
	ib := seedTunnelSubInbound(t, model.OpenVPN, "vpn-open", subID, email, `{"port":1194,"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`, 1194)
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).Update("password", "s3cret-Pass").Error; err != nil {
		t.Fatalf("set client password: %v", err)
	}

	request := NewSubService("").ForRequest("sub.example.com")
	links, emails, lastOnline, traffic, err := request.getSubs(subID)
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	if links == nil || len(links) != 0 {
		t.Fatalf("raw virtual-only links = %#v, want non-nil empty", links)
	}
	page := request.BuildPageData(subID, "sub.example.com", traffic, lastOnline, links, emails, "", "", "", "/", "", "")
	if !slices.Contains(page.Emails, email) || !page.Enabled {
		t.Fatalf("virtual subscriber not accounted for: page emails=%v enabled=%v", page.Emails, page.Enabled)
	}

	connections, err := request.virtualConnections(subID)
	if err != nil {
		t.Fatalf("virtualConnections: %v", err)
	}
	if len(connections) != 1 {
		t.Fatalf("connections = %d, want 1", len(connections))
	}
	connection := connections[0]
	if connection.InboundId != ib.Id || connection.Server != "203.0.113.5" || connection.Port != 1194 {
		t.Fatalf("connection endpoint = %+v", connection)
	}
	for _, wanted := range []string{"remote 203.0.113.5 1194", email, "s3cret-Pass"} {
		if !strings.Contains(connection.Config, wanted) {
			t.Fatalf("OpenVPN profile missing %q\n%s", wanted, connection.Config)
		}
	}
}

func TestVirtualConnectionsUsesHostEndpointForOpenVPN(t *testing.T) {
	initSubDB(t)
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	const email, subID = "host@vpn.example", "sub-host"
	ib := seedTunnelSubInbound(t, model.OpenVPN, "vpn-host", subID, email, `{"port":1194,"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`, 1194)
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).Update("password", "pass").Error; err != nil {
		t.Fatalf("set client password: %v", err)
	}
	if err := database.GetDB().Create(&model.Host{
		InboundId: ib.Id,
		GroupId:   "host",
		Remark:    "host",
		Address:   "host.example.test",
		Port:      1195,
	}).Error; err != nil {
		t.Fatalf("create host: %v", err)
	}

	connections, err := NewSubService("").ForRequest("sub.example.com").virtualConnections(subID)
	if err != nil {
		t.Fatalf("virtualConnections: %v", err)
	}
	if len(connections) != 1 {
		t.Fatalf("connections = %d, want 1", len(connections))
	}
	connection := connections[0]
	if connection.Server != "host.example.test" || connection.Port != 1195 {
		t.Fatalf("connection endpoint = %s:%d, want host.example.test:1195", connection.Server, connection.Port)
	}
}

func TestVirtualConnectionsOmitDisabledClientsAndInbounds(t *testing.T) {
	initSubDB(t)
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	const email, subID = "disabled@vpn.example", "sub-disabled"
	ib := seedTunnelSubInbound(t, model.OpenVPN, "vpn-openvpn", subID, email, `{"port":1194,"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`, 1194)
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).Updates(map[string]any{"password": "pass", "enable": false}).Error; err != nil {
		t.Fatalf("disable client: %v", err)
	}
	connections, err := NewSubService("").ForRequest("sub.example.com").virtualConnections(subID)
	if err != nil {
		t.Fatalf("virtualConnections: %v", err)
	}
	if len(connections) != 0 {
		t.Fatalf("disabled client received %d connections", len(connections))
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("enable", false).Error; err != nil {
		t.Fatalf("disable inbound: %v", err)
	}
	links, _, _, traffic, err := NewSubService("").GetSubs(subID, "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	if len(links) != 0 || traffic.Enable {
		t.Fatalf("disabled subscription still active: links=%v enabled=%v", links, traffic.Enable)
	}
}
