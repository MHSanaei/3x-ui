package service

import (
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const tagRenameTemplate = `{
	"log": {"loglevel": "warning"},
	"dns": {"servers": ["1.1.1.1"]},
	"routing": {
		"domainStrategy": "IPIfNonMatch",
		"rules": [
			{"type": "field", "inboundTag": ["__TAG__"], "outboundTag": "direct"},
			{"type": "field", "inboundTag": ["api", "__TAG__"], "outboundTag": "direct"},
			{"type": "field", "domain": ["example.com"], "outboundTag": "direct"}
		],
		"balancers": [{"tag": "edge", "selector": ["direct"]}]
	},
	"outbounds": [
		{"tag": "direct", "protocol": "freedom", "settings": {"keep": "direct"}},
		{"tag": "edge-out", "protocol": "loopback", "settings": {"inboundTag": "__TAG__"}},
		{"tag": "other", "protocol": "freedom", "settings": {"keep": "other"}}
	]
}`

func initInboundTagTestDB(t *testing.T) {
	t.Helper()
	t.Setenv("XUI_DB_TYPE", "sqlite")
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
}

func tagTestInbound(t *testing.T, user int, port int, tag string) *model.Inbound {
	t.Helper()
	ib := &model.Inbound{
		UserId:         user,
		Remark:         tag,
		Port:           port,
		Protocol:       model.VLESS,
		Tag:            tag,
		Settings:       `{"clients":[],"decryption":"none"}`,
		StreamSettings: `{"network":"tcp","security":"none","tcpSettings":{"header":{"type":"none"}}}`,
		Sniffing:       `{}`,
		SubSortIndex:   9,
	}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	return ib
}

func tagTemplate(tag string) string {
	return strings.ReplaceAll(tagRenameTemplate, "__TAG__", tag)
}

func TestCheckTagChangePreviewIsReadOnly(t *testing.T) {
	initInboundTagTestDB(t)
	svc := &InboundService{}
	ib := tagTestInbound(t, 1, 100, "in-100-tcp")
	other := tagTestInbound(t, 1, 101, "in-101-tcp")
	template := strings.Replace(tagTemplate(ib.Tag), `"log":`, `"inbounds": [{"tag": "reserved-tag"}], "log":`, 1)
	seedXrayTemplate(t, template)

	db := database.GetDB()
	var writes, statsQueries int
	writeHook := func(*gorm.DB) { writes++ }
	if err := db.Callback().Create().After("gorm:create").Register("test:tag_preview_create", writeHook); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Update().After("gorm:update").Register("test:tag_preview_update", writeHook); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Delete().After("gorm:delete").Register("test:tag_preview_delete", writeHook); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Create().Remove("test:tag_preview_create")
		_ = db.Callback().Update().Remove("test:tag_preview_update")
		_ = db.Callback().Delete().Remove("test:tag_preview_delete")
	})
	statsHook := func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "client_traffics" {
			statsQueries++
		}
	}
	if err := db.Callback().Query().After("gorm:query").Register("test:tag_preview_stats", statsHook); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove("test:tag_preview_stats") })
	epochBefore, revocationsBefore := xrayState.currentBuildState()

	check, err := svc.CheckTagChange(1, ib.Id, ib.Tag)
	if err != nil {
		t.Fatalf("unchanged check: %v", err)
	}
	if !check.Unchanged || !check.Valid || check.RoutingRefs != 2 || check.LoopbackRefs != 1 {
		t.Fatalf("unchanged check = %+v, want unchanged+valid with 2 rules and 1 loopback", check)
	}

	check, err = svc.CheckTagChange(1, ib.Id, "")
	if err != nil || !check.Valid || check.Unchanged {
		t.Fatalf("empty check = %+v, %v; want valid automatic target", check, err)
	}
	check, err = svc.CheckTagChange(1, ib.Id, strings.Repeat("x", maxInboundTagLength+1))
	if err != nil || check.Valid || check.Reason != inboundTagReasonTooLong {
		t.Fatalf("oversized check = %+v, %v; want too-long reason", check, err)
	}
	// Advisory length uses UTF-8 bytes: 64 two-byte runes = 128 bytes (valid), 65 = 130 bytes (too-long).
	check, err = svc.CheckTagChange(1, ib.Id, strings.Repeat("é", maxInboundTagLength/2))
	if err != nil || !check.Valid || check.Reason != "" {
		t.Fatalf("multibyte exact-boundary check = %+v, %v; want valid", check, err)
	}
	check, err = svc.CheckTagChange(1, ib.Id, strings.Repeat("é", maxInboundTagLength/2+1))
	if err != nil || check.Valid || check.Reason != inboundTagReasonTooLong {
		t.Fatalf("multibyte over-boundary check = %+v, %v; want too-long reason", check, err)
	}
	check, err = svc.CheckTagChange(1, ib.Id, other.Tag)
	if err != nil || check.Valid || check.Reason != inboundTagReasonInUse {
		t.Fatalf("occupied check = %+v, %v; want in-use reason", check, err)
	}
	check, err = svc.CheckTagChange(1, ib.Id, "reserved-tag")
	if err != nil || check.Valid || check.Reason != inboundTagReasonInUse {
		t.Fatalf("reserved check = %+v, %v; want in-use reason", check, err)
	}
	check, err = svc.CheckTagChange(1, ib.Id, "free-tag")
	if err != nil || !check.Valid || check.Unchanged || check.RoutingRefs != 2 || check.LoopbackRefs != 1 {
		t.Fatalf("free check = %+v, %v; want valid with impact", check, err)
	}

	if writes != 0 {
		t.Fatalf("preview wrote %d rows, want 0", writes)
	}
	if statsQueries != 0 {
		t.Fatalf("preview queried client_traffics %d times, want 0", statsQueries)
	}
	if epochAfter, revocationsAfter := xrayState.currentBuildState(); epochAfter != epochBefore ||
		revocationsAfter != revocationsBefore {
		t.Fatalf("preview changed xray lifecycle state: epoch %d->%d revocations %d->%d", epochBefore, epochAfter, revocationsBefore, revocationsAfter)
	}
}

func TestCheckTagChangePreviewRejectsOtherOwner(t *testing.T) {
	initInboundTagTestDB(t)
	ib := tagTestInbound(t, 1, 102, "in-102-tcp")
	if _, err := (&InboundService{}).CheckTagChange(2, ib.Id, "renamed-102"); err == nil {
		t.Fatal("preview accepted an inbound owned by another user")
	}
}
