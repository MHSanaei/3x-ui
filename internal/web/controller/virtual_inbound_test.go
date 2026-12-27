package controller

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
)

func setupVirtualInboundControllerTest(t *testing.T) *InboundController {
	t.Helper()
	gin.SetMode(gin.TestMode)
	root := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", root)
	t.Setenv("XUI_BIN_FOLDER", root)
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	return &InboundController{}
}

func newVirtualInboundTestContext() (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/add", nil)
	c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
	return c, w
}

func virtualTestSettings(port int, pool string) string {
	return `{"port":` + strconv.Itoa(port) + `,"transport":"udp","ipv4PoolCidr":"` + pool + `"}`
}

func TestAddVirtualInboundRejectsNodeAssignment(t *testing.T) {
	ctrl := setupVirtualInboundControllerTest(t)
	nodeID := 1
	inbound := &model.Inbound{
		UserId: 1, Protocol: model.OpenVPN, Port: 1194, NodeID: &nodeID,
		Settings: virtualTestSettings(1194, "10.66.0.0/16"),
	}
	c, w := newVirtualInboundTestContext()
	ctrl.addVirtualInbound(c, inbound, 1)
	if !strings.Contains(w.Body.String(), "openvpn inbounds cannot be assigned to a node") {
		t.Fatalf("response = %s, want node assignment rejection", w.Body.String())
	}
	var count int64
	if err := database.GetDB().Model(&model.Inbound{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("inbound rows after rejected add = %d, err=%v", count, err)
	}
}

func TestAddVirtualInboundRejectsPortConflict(t *testing.T) {
	ctrl := setupVirtualInboundControllerTest(t)
	existing := &model.Inbound{
		UserId: 1, Tag: "xray-existing", Protocol: model.VLESS, Port: 1194, Enable: true,
		StreamSettings: `{"network":"tcp"}`, Settings: `{"clients":[],"decryption":"none"}`,
	}
	if err := database.GetDB().Create(existing).Error; err != nil {
		t.Fatal(err)
	}
	inbound := &model.Inbound{
		UserId: 1, Protocol: model.OpenVPN, Port: 1194, Enable: false,
		Settings: virtualTestSettings(1194, "10.66.0.0/16"),
	}
	c, w := newVirtualInboundTestContext()
	ctrl.addVirtualInbound(c, inbound, 1)
	if !strings.Contains(w.Body.String(), "port 1194") || !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatalf("response = %s, want a port conflict rejection", w.Body.String())
	}
	var count int64
	if err := database.GetDB().Model(&model.Inbound{}).Where("protocol = ?", model.OpenVPN).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("OpenVPN rows after rejected add = %d, err=%v", count, err)
	}
}

func TestUpdateVirtualInboundRejectsPoolOverlapAndPortConflict(t *testing.T) {
	ctrl := setupVirtualInboundControllerTest(t)
	first := &model.Inbound{
		UserId: 1, Tag: "vpn-first", Protocol: model.OpenVPN, Port: 1194, Enable: false,
		Settings: virtualTestSettings(1194, "10.66.0.0/16"),
	}
	second := &model.Inbound{
		UserId: 1, Tag: "vpn-second", Protocol: model.OpenVPN, Port: 1195, Enable: false,
		Settings: virtualTestSettings(1195, "10.67.0.0/16"),
	}
	for _, ib := range []*model.Inbound{first, second} {
		if err := database.GetDB().Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}

	overlap := &model.Inbound{
		Id: second.Id, Protocol: model.OpenVPN, Port: 1195, Enable: false,
		Settings: virtualTestSettings(1195, "10.66.0.0/16"),
	}
	c, w := newVirtualInboundTestContext()
	ctrl.updateVirtualInbound(c, second.Id, overlap)
	if !strings.Contains(w.Body.String(), "overlaps the pool of inbound") || !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatalf("response = %s, want a pool overlap rejection", w.Body.String())
	}

	collide := &model.Inbound{
		Id: second.Id, Protocol: model.OpenVPN, Port: 1194, Enable: false,
		Settings: virtualTestSettings(1194, "10.67.0.0/16"),
	}
	c, w = newVirtualInboundTestContext()
	ctrl.updateVirtualInbound(c, second.Id, collide)
	if !strings.Contains(w.Body.String(), "port 1194") || !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatalf("response = %s, want a port conflict rejection", w.Body.String())
	}

	var stored model.Inbound
	if err := database.GetDB().First(&stored, second.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Port != 1195 || stored.Settings != second.Settings {
		t.Fatalf("rejected update changed stored inbound: %+v", stored)
	}
}

func TestUpdateVirtualInboundRejectsStoredNodeRow(t *testing.T) {
	ctrl := setupVirtualInboundControllerTest(t)
	nodeID := 2
	stored := &model.Inbound{
		UserId: 1, Tag: "vpn-node", Protocol: model.OpenVPN, Port: 1194, Enable: false, NodeID: &nodeID,
		Settings: virtualTestSettings(1194, "10.66.0.0/16"),
	}
	if err := database.GetDB().Create(stored).Error; err != nil {
		t.Fatal(err)
	}
	update := &model.Inbound{Protocol: model.OpenVPN, Port: 1194, Settings: stored.Settings}
	c, w := newVirtualInboundTestContext()
	ctrl.updateVirtualInbound(c, stored.Id, update)
	if !strings.Contains(w.Body.String(), "openvpn inbounds cannot be assigned to a node") {
		t.Fatalf("response = %s, want node assignment rejection", w.Body.String())
	}
}
