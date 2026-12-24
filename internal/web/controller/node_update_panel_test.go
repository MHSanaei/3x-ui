package controller

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestNodeUpdatePanelForwardsTheChannel(t *testing.T) {
	newHostTestDB(t)
	previous := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(previous) })
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(target.Port())
	node := &model.Node{
		Name: "edge", Scheme: "http", Address: target.Hostname(), Port: port, BasePath: "/", ApiToken: "tok",
		Enable: true, Status: "online", AllowPrivateAddress: true, TlsVerifyMode: "verify",
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	NewNodeController(engine.Group("/panel/api/nodes"))

	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{"omitted", map[string]any{}, ""},
		{"node", map[string]any{"channel": "node"}, ""},
		{"stable", map[string]any{"channel": "stable"}, "dev=false"},
		{"dev", map[string]any{"channel": "dev"}, "dev=true"},
		{"older caller, dev off", map[string]any{"dev": false}, ""},
		{"older caller, dev on", map[string]any{"dev": true}, "dev=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			form = url.Values{"untouched": {"1"}}
			tc.body["ids"] = []int{node.Id}
			if env := doHostReq(t, engine, http.MethodPost, "/panel/api/nodes/updatePanel", tc.body); !env.Success {
				t.Fatalf("update refused: %s", env.Msg)
			}
			if got := form.Encode(); got != tc.want {
				t.Errorf("node received %q, want %q", got, tc.want)
			}
		})
	}

	form = nil
	body := map[string]any{"ids": []int{node.Id}, "channel": "beta"}
	if env := doHostReq(t, engine, http.MethodPost, "/panel/api/nodes/updatePanel", body); env.Success || form != nil {
		t.Errorf("unknown channel: success = %v, node received %v", env.Success, form)
	}
}
