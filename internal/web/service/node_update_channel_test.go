package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestStatusReportsTheUpdateChannel(t *testing.T) {
	setupConflictDB(t)
	for dev, want := range map[bool]string{false: "stable", true: "dev"} {
		if err := (&SettingService{}).SetDevChannelEnable(dev); err != nil {
			t.Fatal(err)
		}
		if got := (&ServerService{}).GetStatus(nil).UpdateChannel; got != want {
			t.Errorf("dev setting %v: update channel = %q, want %q", dev, got, want)
		}
	}
}

func TestNodeUpdateChannelReachesTheNodeList(t *testing.T) {
	setupConflictDB(t)
	var reported string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"obj":     map[string]any{"panelGuid": "edge-guid", "updateChannel": reported},
		})
	}))
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(target.Port())
	node := &model.Node{
		Name: "edge", Scheme: "http", Address: target.Hostname(), Port: port, BasePath: "/", ApiToken: "tok",
		Enable: true, AllowPrivateAddress: true, TlsVerifyMode: "verify",
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	svc := &NodeService{}
	// The last two stand for an older node and a value this panel does not know.
	for _, tc := range []struct{ reported, want string }{
		{"dev", "dev"}, {"stable", "stable"}, {"", ""}, {strings.Repeat("x", 1000), ""},
	} {
		reported = tc.reported
		patch, err := svc.Probe(t.Context(), node)
		if err != nil {
			t.Fatal(err)
		}
		patch.Status = "online"
		if err := svc.UpdateHeartbeat(node.Id, patch); err != nil {
			t.Fatal(err)
		}
		views, err := svc.GetNodeTreeView()
		if err != nil || len(views) != 1 {
			t.Fatalf("views = %v, err = %v", views, err)
		}
		if views[0].UpdateChannel != tc.want {
			t.Errorf("node list channel = %q, want %q", views[0].UpdateChannel, tc.want)
		}
		published, err := svc.LocalDescendants()
		if err != nil || len(published) != 1 {
			t.Fatalf("published = %v, err = %v", published, err)
		}
		if published[0].UpdateChannel != tc.want {
			t.Errorf("published channel = %q, want %q", published[0].UpdateChannel, tc.want)
		}
	}
}
