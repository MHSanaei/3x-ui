package sub

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func seedSubscriptionMetadata(t *testing.T, subID, comment string, limit int, devices ...string) {
	t.Helper()
	db := database.GetDB()
	if err := db.Model(&model.ClientRecord{}).Where("sub_id = ?", subID).Updates(map[string]any{
		"comment":    comment,
		"limit_hwid": limit,
	}).Error; err != nil {
		t.Fatalf("update client metadata: %v", err)
	}
	for _, hwid := range devices {
		if err := db.Create(&model.ClientHwid{
			SubID: subID, HwidHash: hwid, FirstSeen: 1, LastSeen: 1,
		}).Error; err != nil {
			t.Fatalf("seed hwid %q: %v", hwid, err)
		}
	}
}

func TestSubInfoEndpoint_IncludesClientCommentAndHwidSummary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "meta-sub", "meta@x")
	seedSubscriptionMetadata(t, "meta-sub", "Business", 5, "device-one", "device-two")
	if err := database.GetDB().Create(&model.ClientHwid{
		SubID: "meta-sub", HwidHash: "blocked-device", Blocked: true, FirstSeen: 1, LastSeen: 1,
	}).Error; err != nil {
		t.Fatalf("seed blocked hwid: %v", err)
	}

	router := gin.New()
	NewSUBController(router.Group("/"))
	rec := requestSub(t, router, http.MethodGet, "/sub/meta-sub?format=info", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var info map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode info: %v; body=%s", err, rec.Body.String())
	}
	if info["comment"] != "Business" || info["hwidLimit"] != float64(5) || info["hwidCount"] != float64(2) {
		t.Fatalf("metadata fields = comment:%v hwidLimit:%v hwidCount:%v, want Business/5/2",
			info["comment"], info["hwidLimit"], info["hwidCount"])
	}
}

func TestSubPageTemplate_ExposesClientCommentAndHwidSummary(t *testing.T) {
	router, subID := initHwidSubRouter(t, 1)
	seedSubscriptionMetadata(t, subID, "Personal", 5, "device-one")
	theme := t.TempDir()
	if err := os.WriteFile(filepath.Join(theme, "sub.html"), []byte(`{{ .comment }}|{{ .hwidLimit }}|{{ .hwidCount }}`), 0o644); err != nil {
		t.Fatalf("write template: %v", err)
	}
	setPageSetting(t, "subThemeDir", theme)

	rec := requestSub(t, router, http.MethodGet, "/sub/"+subID, "", "text/html")
	if rec.Code != http.StatusOK || rec.Body.String() != "Personal|5|1" {
		t.Fatalf("rendered template = %d %q, want 200 Personal|5|1", rec.Code, rec.Body.String())
	}
}
