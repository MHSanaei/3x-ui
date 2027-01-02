package sub

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func seedNodeWithReportedFallbacks(t *testing.T, childListen string, parent *model.FallbackParentInfo) (*model.Node, *service.InboundService, func(*model.FallbackParentInfo)) {
	t.Helper()
	seedSubDB(t)
	db := database.GetDB()
	if err := db.Create(&model.User{Username: "admin", Password: "pw"}).Error; err != nil {
		t.Fatal(err)
	}
	node := &model.Node{Name: "edge-1", Address: "edge.example.com", Port: 2053, Enable: true, Status: "online", Guid: "edge-guid"}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	svc := &service.InboundService{}
	syncParent := func(next *model.FallbackParentInfo) {
		t.Helper()
		child := &model.Inbound{
			Id:             20,
			Tag:            "in-child-ws",
			Remark:         "child-ws",
			Enable:         true,
			Listen:         childListen,
			Port:           10086,
			Protocol:       model.VLESS,
			Settings:       `{"clients":[{"id":"11111111-2222-4333-8444-555555555555","email":"alice@edge","subId":"sub-edge","enable":true}],"decryption":"none"}`,
			StreamSettings: `{"network":"ws","security":"none","wsSettings":{"path":"/ws"}}`,
			FallbackParent: next,
			ClientStats:    []xray.ClientTraffic{{Email: "alice@edge", Enable: true}},
		}
		master := &model.Inbound{
			Id:             10,
			Tag:            "in-front-443",
			Remark:         "front-443",
			Enable:         true,
			Listen:         "",
			Port:           443,
			Protocol:       model.VLESS,
			Settings:       `{"clients":[],"decryption":"none"}`,
			StreamSettings: `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"edge.example.com"}}`,
		}
		// Place child before master to verify ID resolution is order-independent (#7952).
		snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{child, master}}
		if _, err := svc.SetRemoteTraffic(node.Id, snap, false, false); err != nil {
			t.Fatalf("SetRemoteTraffic: %v", err)
		}
	}
	syncParent(parent)
	return node, svc, syncParent
}

// Node-reported fallback parents must project loopback/unix-socket children in every link generator (#7952).
func TestSub_NodeReportedFallbackParentProjection(t *testing.T) {
	for _, listen := range []string{"127.0.0.1", "@vless-ws"} {
		t.Run("listen="+listen, func(t *testing.T) {
			_, _, syncParent := seedNodeWithReportedFallbacks(t, listen, &model.FallbackParentInfo{MasterId: 10, Path: "/ws"})

			links, _, _, _, err := NewSubService("").GetSubs("sub-edge", "master.example.com")
			if err != nil {
				t.Fatalf("GetSubs: %v", err)
			}
			joined := strings.Join(links, "\n")
			if !strings.Contains(joined, "edge.example.com:443") || !strings.Contains(joined, "security=tls") || !strings.Contains(joined, "sni=edge.example.com") {
				t.Fatalf("GetSubs did not project node fallback parent: %s", joined)
			}
			if strings.Contains(joined, ":10086") {
				t.Fatalf("GetSubs leaked child port 10086: %s", joined)
			}

			var child model.Inbound
			if err := database.GetDB().Where("remark = ?", "child-ws").First(&child).Error; err != nil {
				t.Fatal(err)
			}
			clientLinks := NewLinkProvider().LinksForClient("master.example.com", &child, "alice@edge")
			if got := strings.Join(clientLinks, "\n"); !strings.Contains(got, "edge.example.com:443") || !strings.Contains(got, "security=tls") {
				t.Fatalf("LinksForClient did not project node fallback parent: %s", got)
			}

			jsonOut, _, err := NewSubJsonService("", "", "", "", NewSubService("")).GetJson("sub-edge", "master.example.com", true)
			if err != nil {
				t.Fatalf("GetJson: %v", err)
			}
			if !strings.Contains(jsonOut, `"port": 443`) && !strings.Contains(jsonOut, `"port":443`) {
				t.Fatalf("GetJson did not project shared port 443: %s", jsonOut)
			}
			if !strings.Contains(jsonOut, `"security": "tls"`) && !strings.Contains(jsonOut, `"security":"tls"`) {
				t.Fatalf("GetJson did not project master TLS: %s", jsonOut)
			}

			clashOut, _, err := NewSubClashService(false, "", false, NewSubService("")).GetClash("sub-edge", "master.example.com")
			if err != nil {
				t.Fatalf("GetClash: %v", err)
			}
			if !strings.Contains(clashOut, "port: 443") || !strings.Contains(clashOut, "tls: true") {
				t.Fatalf("GetClash did not project shared port/TLS: %s", clashOut)
			}

			// Clearing the fallback on the node must revert links on the next sync.
			syncParent(nil)
			clearedLinks, _, _, _, err := NewSubService("").GetSubs("sub-edge", "master.example.com")
			if err != nil {
				t.Fatalf("GetSubs after clear: %v", err)
			}
			if got := strings.Join(clearedLinks, "\n"); !strings.Contains(got, ":10086") || strings.Contains(got, "security=tls") {
				t.Fatalf("GetSubs after node fallback removal = %s, want child port 10086 without TLS", got)
			}
		})
	}
}

// Public-listen children stay unprojected even with a node-reported fallback parent (#4987).
func TestSub_NodeReportedFallbackParentRespectsPublicListenGuard(t *testing.T) {
	seedNodeWithReportedFallbacks(t, "0.0.0.0", &model.FallbackParentInfo{MasterId: 10, Path: "/ws"})
	links, _, _, _, err := NewSubService("").GetSubs("sub-edge", "master.example.com")
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	if got := strings.Join(links, "\n"); !strings.Contains(got, ":10086") || strings.Contains(got, "security=tls") {
		t.Fatalf("public-listen child must not project through node fallback parent: %s", got)
	}
}

// Master-owned inbound_fallbacks rules must take precedence over node-reported fallback parents.
func TestSub_MasterOwnedFallbackWinsOverNodeReportedParent(t *testing.T) {
	node, _, _ := seedNodeWithReportedFallbacks(t, "127.0.0.1", &model.FallbackParentInfo{MasterId: 10, Path: "/ws"})
	db := database.GetDB()
	var child model.Inbound
	if err := db.Where("remark = ?", "child-ws").First(&child).Error; err != nil {
		t.Fatal(err)
	}
	override := &model.Inbound{
		UserId: 1, NodeID: &node.Id, Tag: "in-override-8443", Remark: "override-8443",
		Enable: true, Port: 8443, Protocol: model.VLESS,
		Settings:       `{"clients":[],"decryption":"none"}`,
		StreamSettings: `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"override.example.com"}}`,
	}
	if err := db.Create(override).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.InboundFallback{MasterId: override.Id, ChildId: child.Id, Path: "/override"}).Error; err != nil {
		t.Fatal(err)
	}

	links, _, _, _, err := NewSubService("").GetSubs("sub-edge", "master.example.com")
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	got := strings.Join(links, "\n")
	if !strings.Contains(got, "edge.example.com:8443") || !strings.Contains(got, "sni=override.example.com") {
		t.Fatalf("master-owned fallback did not take precedence: %s", got)
	}
}
