package service

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func initInboundFeaturesTestDB(t *testing.T) {
	t.Helper()
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	prevMgr := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{
		APIPort:        func() int { return 0 },
		SetNeedRestart: func() {},
	}))
	t.Cleanup(func() { runtime.SetManager(prevMgr) })
}

// orderFeatureInbound inserts a minimal valid vless inbound: no TLS, no
// clients, plain TCP, and the auto-tag the service would generate.
func orderFeatureInbound(t *testing.T, user int, port int, remark string, subSortIndex int) *model.Inbound {
	t.Helper()
	ib := &model.Inbound{
		UserId:         user,
		Enable:         false,
		Remark:         remark,
		Port:           port,
		Protocol:       model.VLESS,
		Tag:            fmt.Sprintf("in-%d-tcp", port),
		Settings:       `{"clients":[],"decryption":"none"}`,
		StreamSettings: `{"network":"tcp","security":"none","tcpSettings":{"header":{"type":"none"}}}`,
		Sniffing:       `{}`,
		SubSortIndex:   subSortIndex,
	}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	return ib
}

// seedRoutingTemplate stores a valid xray template with one rule naming tag.
// It avoids geodata so CheckXrayConfig passes without the .dat assets.
func seedRoutingTemplate(t *testing.T, tag string) {
	t.Helper()
	setting := &SettingService{}
	template := `{
		"log": {"loglevel": "warning"},
		"inbounds": [],
		"outbounds": [{"tag": "direct", "protocol": "freedom"}],
		"routing": {
			"domainStrategy": "as-is",
			"final": "direct",
			"rules": [
				{"type": "field", "inboundTag": ["` + tag + `"], "outboundTag": "direct"}
			]
		}
	}`
	if err := setting.saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatalf("save template: %v", err)
	}
}

// TestCheckTagChange drives the pre-flight checks through a real DB and
// template: unchanged targets, blank targets, in-use tags and routing counts.
func TestCheckTagChange(t *testing.T) {
	initInboundFeaturesTestDB(t)
	svc := &InboundService{}

	ib := orderFeatureInbound(t, 1, 100, "probe", 0)
	seedRoutingTemplate(t, ib.Tag)

	check, err := svc.CheckTagChange(1, ib.Id, ib.Tag)
	if err != nil || !check.Unchanged || !check.Valid {
		t.Fatalf("unchanged target: check=%+v err=%v, want unchanged+valid", check, err)
	}

	check, err = svc.CheckTagChange(1, ib.Id, "   ")
	if err != nil || check.Valid || check.Reason != "blank" {
		t.Fatalf("blank target: check=%+v err=%v, want reason=blank", check, err)
	}

	other := orderFeatureInbound(t, 1, 101, "other", 0)
	check, err = svc.CheckTagChange(1, ib.Id, other.Tag)
	if err != nil || check.Valid || check.Reason != "in-use" {
		t.Fatalf("in-use target: check=%+v err=%v, want reason=in-use", check, err)
	}

	check, err = svc.CheckTagChange(1, ib.Id, "renamed-100")
	if err != nil {
		t.Fatalf("free target: %v", err)
	}
	if !check.Valid || check.RoutingRefs != 1 {
		t.Fatalf("free target: check=%+v, want valid with 1 routing ref", check)
	}
}

// TestChangeInboundTagRewritesRouting renames an inbound end-to-end and
// checks the tag and every routing rule that referenced the old tag.
func TestChangeInboundTagRewritesRouting(t *testing.T) {
	initInboundFeaturesTestDB(t)
	ib := orderFeatureInbound(t, 1, 200, "renamer", 0)
	oldTag := ib.Tag
	seedRoutingTemplate(t, oldTag)

	needRestart, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, "renamed-200")
	if err != nil {
		t.Fatalf("ChangeInboundTag: %v", err)
	}
	if !needRestart {
		t.Fatal("a routing rewrite must flag a restart")
	}

	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil {
		t.Fatalf("reload inbound: %v", err)
	}
	if stored.Tag != "renamed-200" {
		t.Fatalf("inbound tag = %q, want renamed-200", stored.Tag)
	}
	template, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	if !strings.Contains(template, `"renamed-200"`) || strings.Contains(template, oldTag) {
		t.Fatalf("routing not rewritten: template=%s", template)
	}
}
