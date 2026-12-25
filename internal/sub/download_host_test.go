package sub

import (
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func explicitDownloadAddress(t *testing.T, srv *Server, subID string) (string, int) {
	t.Helper()
	body, err := srv.RenderSubscriptionDownload(
		t.Context(), subID, "standard", SubscriptionDownloadTarget{
			ConfiguredURI: "https://reverse.example.test:8443/prefix/sub/",
			RequestHost:   "panel.example.test",
		},
	)
	if err != nil {
		t.Fatalf("render standard download: %v", err)
	}
	line := strings.Split(strings.TrimSpace(body), "\n")[0]
	parsed, err := url.Parse(line)
	if err != nil || parsed.Hostname() == "" {
		t.Fatalf("parse link %q: %v", line, err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	return parsed.Hostname(), port
}

func TestServerRenderSubscriptionDownload_ExplicitURIOnlyLastResort(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	ib := seedSubInbound(t, "sub-prec", "prec", 44301, 0, `{"network":"tcp","security":"none"}`)
	if err := database.GetDB().Model(ib).Updates(map[string]any{
		"share_addr_strategy": "custom",
		"share_addr":          "203.0.113.7",
		"listen":              "198.51.100.20",
	}).Error; err != nil {
		t.Fatalf("configure custom address: %v", err)
	}
	srv, _ := startTestSubServer(t, map[string]string{
		"subEncrypt": "false",
		"subDomain":  "backend.internal.test",
		"subURI":     "https://reverse.example.test:8443/prefix/sub/",
	})

	if host, port := explicitDownloadAddress(t, srv, "sub-prec"); host != "203.0.113.7" || port != 44301 {
		t.Fatalf("custom share address download = %s:%d, want 203.0.113.7:44301", host, port)
	}

	if err := database.GetDB().Model(ib).Update("share_addr_strategy", "listen").Error; err != nil {
		t.Fatalf("configure listen strategy: %v", err)
	}
	if host, port := explicitDownloadAddress(t, srv, "sub-prec"); host != "198.51.100.20" || port != 44301 {
		t.Fatalf("listen strategy download = %s:%d, want 198.51.100.20:44301", host, port)
	}

	node := &model.Node{Name: "precedence-node", Address: "node.example.test", Port: 2053, Enable: true}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	if err := database.GetDB().Model(ib).Updates(map[string]any{
		"share_addr_strategy": "node",
		"listen":              "",
		"node_id":             node.Id,
	}).Error; err != nil {
		t.Fatalf("configure node strategy: %v", err)
	}
	if host, port := explicitDownloadAddress(t, srv, "sub-prec"); host != "node.example.test" || port != 44301 {
		t.Fatalf("node strategy download = %s:%d, want node.example.test:44301", host, port)
	}

	host := &model.Host{InboundId: ib.Id, Address: "managed-host.example.test", Port: 8443, Security: "same"}
	if err := database.GetDB().Create(host).Error; err != nil {
		t.Fatalf("create managed host: %v", err)
	}
	if gotHost, gotPort := explicitDownloadAddress(t, srv, "sub-prec"); gotHost != "managed-host.example.test" || gotPort != 8443 {
		t.Fatalf("managed Host download = %s:%d, want managed-host.example.test:8443", gotHost, gotPort)
	}
}

func TestServerRenderSubscriptionDownload_ExplicitURIRespectsGroupHostScoping(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	ib := seedSubInbound(t, "sub-group", "group", 44302, 0, `{"network":"tcp","security":"none"}`)
	if err := database.GetDB().Model(&model.ClientRecord{}).
		Where("sub_id = ?", "sub-group").Update("group_name", "staff").Error; err != nil {
		t.Fatalf("set client group: %v", err)
	}
	staff := &model.ClientGroup{Name: "staff"}
	if err := database.GetDB().Create(staff).Error; err != nil {
		t.Fatalf("create client group: %v", err)
	}
	if err := database.GetDB().Create(&model.HostGroupClientGroup{
		HostGroupId: "ga", ClientGroupId: staff.Id,
	}).Error; err != nil {
		t.Fatalf("bind host group: %v", err)
	}
	for _, host := range []*model.Host{
		{InboundId: ib.Id, GroupId: "ga", Address: "a.cdn.example.test", Port: 8443, Security: "same", SortOrder: 0},
		{InboundId: ib.Id, GroupId: "gb", Address: "b.cdn.example.test", Port: 9443, Security: "same", SortOrder: 1},
	} {
		if err := database.GetDB().Create(host).Error; err != nil {
			t.Fatalf("create host %s: %v", host.Address, err)
		}
	}
	srv, _ := startTestSubServer(t, map[string]string{
		"subEncrypt": "false",
		"subURI":     "https://reverse.example.test:8443/prefix/sub/",
	})
	if host, port := explicitDownloadAddress(t, srv, "sub-group"); host != "a.cdn.example.test" || port != 8443 {
		t.Fatalf("group-scoped download = %s:%d, want a.cdn.example.test:8443", host, port)
	}
}
