package service

import (
	"context"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestHealthEndpointsFromTLSLink(t *testing.T) {
	endpoints, reason := healthEndpointsFromLink(
		"vless://11111111-2222-4333-8444-555555555555@edge.example.com:8443?type=tcp&security=tls&sni=cdn.example.com#Node",
	)
	if reason != "" || len(endpoints) != 1 {
		t.Fatalf("endpoints = %v, reason = %q", endpoints, reason)
	}
	ep := endpoints[0]
	if ep.address != "edge.example.com" || ep.port != 8443 || !ep.tls || ep.sni != "cdn.example.com" {
		t.Fatalf("endpoint = %+v", ep)
	}
}

func TestHealthEndpointsFromVnextAndServers(t *testing.T) {
	for _, link := range []string{
		"vmess://eyJ2IjoiMiIsInBzIjoiTm9kZSIsImFkZCI6ImVkZ2UuZXhhbXBsZS5jb20iLCJwb3J0IjoiNDQzIiwiaWQiOiIxMTExMTExMS0yMjIyLTQzMzMtODQ0NC01NTU1NTU1NTU1NTUiLCJuZXQiOiJ3cyIsInRscyI6InRscyIsInNuaSI6ImNkbi5leGFtcGxlLmNvbSJ9",
		"trojan://pass@edge.example.com:8443?type=tcp&security=tls&sni=cdn.example.com#Node",
	} {
		endpoints, reason := healthEndpointsFromLink(link)
		if len(endpoints) != 1 || reason != "" {
			t.Fatalf("link %q -> endpoints %v reason %q", link, endpoints, reason)
		}
		if endpoints[0].address != "edge.example.com" || endpoints[0].port <= 0 || !endpoints[0].tls {
			t.Fatalf("link %q endpoint = %+v", link, endpoints[0])
		}
	}
}

func TestHealthEndpointsSkipUDP(t *testing.T) {
	if endpoints, reason := healthEndpointsFromLink("hysteria2://pass@example.com:443"); len(endpoints) != 0 || reason == "" {
		t.Fatalf("UDP link produced endpoints=%v reason=%q", endpoints, reason)
	}
}

func TestProbeHealthEndpoint(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portText)
	ep := healthEndpoint{address: host, port: port}
	if _, err := probeHealthEndpoint(context.Background(), ep); err != nil {
		t.Fatalf("healthy endpoint failed: %v", err)
	}
	_ = listener.Close()
	time.Sleep(20 * time.Millisecond)
	if _, err := probeHealthEndpoint(context.Background(), ep); err == nil {
		t.Fatal("closed endpoint reported healthy")
	}
}

type healthTestProvider struct{ link string }

func (p healthTestProvider) SubLinksForSubId(string, string) ([]string, error) { return nil, nil }
func (p healthTestProvider) LinksForClient(string, *model.Inbound, string) []string {
	return []string{p.link}
}
func (p healthTestProvider) LinksForInbounds(string, []*model.Inbound) []string {
	return []string{p.link}
}
func (p healthTestProvider) HandImportSubLinksForSubId(string, string) ([]string, error) {
	return nil, nil
}

func TestCheckInboundsUsesClientLink(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	_, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portText)

	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	if err := db.Model(&model.Setting{}).Where("key = ?", "subDomain").Update("value", "127.0.0.1").Error; err != nil {
		t.Fatal(err)
	}
	inbound := &model.Inbound{
		UserId: 1, Tag: "health", Remark: "edge", Port: port,
		Protocol: model.VLESS, Enable: true, Listen: "127.0.0.1",
		Settings: `{"clients":[{"id":"11111111-2222-4333-8444-555555555555","email":"a@b","enable":true}]}`,
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	record := (&model.Client{Email: "a@b", SubID: "sub-health", ID: "11111111-2222-4333-8444-555555555555", Enable: true}).ToRecord()
	if err := db.Create(record).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: record.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: "a@b", Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	RegisterSubLinkProvider(healthTestProvider{link: "vless://11111111-2222-4333-8444-555555555555@127.0.0.1:" + portText + "?type=tcp&security=none#edge"})
	t.Cleanup(func() { RegisterSubLinkProvider(nil) })

	report, err := (&InboundHealthService{}).CheckInbounds()
	if err != nil {
		t.Fatal(err)
	}
	if report.Checked != 1 || report.Healthy != 1 || report.Percent != 100 {
		t.Fatalf("report = checked %d healthy %d percent %.1f probes %+v", report.Checked, report.Healthy, report.Percent, report.Probes)
	}
}
