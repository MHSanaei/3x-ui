package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

// A node id means nothing on another panel; the export also names the server the inbound ran on.
func TestImportPutsAnInboundOnTheServerItRanOn(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	engine.POST("/import", func(c *gin.Context) {
		session.SetAPIAuthUser(c, &model.User{Id: 1})
		(&InboundController{}).importInbound(c)
	})
	previous := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(previous) })
	db := database.GetDB()
	for i, guid := range []string{"guid-a", "guid-b", "cloned", "cloned"} {
		if err := db.Create(&model.Node{Name: fmt.Sprint("n", i+1), Address: "192.0.2.1", Port: 2053, ApiToken: "t", Enable: true, Status: "offline", PanelVersion: "v3.13.0", Guid: guid}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, tc := range []struct {
		name, export string
		node         int
	}{
		{"exported here", `"nodeId":1,"originNodeGuid":"guid-a"`, 1},
		{"the server is another node here", `"nodeId":1,"originNodeGuid":"guid-b"`, 2},
		{"the server is no node here", `"nodeId":1,"originNodeGuid":"guid-x"`, 0},
		{"one of two clones", `"nodeId":4,"originNodeGuid":"cloned"`, 4},
		{"either of two clones", `"nodeId":1,"originNodeGuid":"cloned"`, 0},
		{"the export does not name the server", `"nodeId":2`, 2},
		{"the server had no GUID of its own", `"nodeId":2,"originNodeGuid":"node:2"`, 2},
		{"no such node, and no server", `"nodeId":9`, 0},
		{"an inbound of the panel itself", `"originNodeGuid":"guid-a"`, 0},
	} {
		tag := fmt.Sprint("imported-", i)
		data := fmt.Sprintf(`{"tag":%q,"port":%d,"protocol":"vless","enable":false,"settings":"{\"clients\":[],\"decryption\":\"none\"}","streamSettings":"{\"network\":\"tcp\",\"security\":\"none\"}",%s}`, tag, 46000+i, tc.export)
		req := httptest.NewRequest(http.MethodPost, "/import", strings.NewReader(url.Values{"data": {data}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res := httptest.NewRecorder()
		engine.ServeHTTP(res, req)
		var stored model.Inbound
		if err := db.Where("port = ?", 46000+i).Take(&stored).Error; err != nil {
			t.Fatalf("%s: %v: %s", tc.name, err, res.Body)
		}
		got := 0
		if stored.NodeID != nil {
			got = *stored.NodeID
		}
		if got != tc.node {
			t.Errorf("%s: imported on node %d, want %d", tc.name, got, tc.node)
		}
	}
}
