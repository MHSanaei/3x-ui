package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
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

type tagTestGate struct {
	pauseErr error
}

func (g tagTestGate) PauseAndDrain() (func(), error) {
	if g.pauseErr != nil {
		return nil, g.pauseErr
	}
	return func() {}, nil
}

type recordingTagGate struct {
	paused  *int
	resumed *int
}

func (g recordingTagGate) PauseAndDrain() (func(), error) {
	*g.paused++
	return func() { *g.resumed++ }, nil
}

func initInboundTagTestDB(t *testing.T) {
	t.Helper()
	t.Setenv("XUI_DB_TYPE", "sqlite")
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
	RegisterTrafficAccountingGate(tagTestGate{})
	t.Cleanup(func() { RegisterTrafficAccountingGate(nil) })
	prevMgr := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{
		APIPort:        func() int { return 0 },
		SetNeedRestart: func() {},
	}))
	t.Cleanup(func() { runtime.SetManager(prevMgr) })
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

func readStoredTemplate(t *testing.T) string {
	t.Helper()
	template, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("GetXrayConfigTemplate: %v", err)
	}
	return template
}

func mustJSONMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("unmarshal json: %v", err)
	}
	return value
}

func TestCheckTagChangePreviewDoesNotMutate(t *testing.T) {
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

	check, err = svc.CheckTagChange(1, ib.Id, "   ")
	if err != nil || check.Valid || check.Reason != inboundTagReasonBlank {
		t.Fatalf("blank check = %+v, %v; want blank reason", check, err)
	}
	check, err = svc.CheckTagChange(1, ib.Id, strings.Repeat("x", maxInboundTagLength+1))
	if err != nil || check.Valid || check.Reason != inboundTagReasonTooLong {
		t.Fatalf("oversized check = %+v, %v; want too-long reason", check, err)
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
	if epochAfter, revocationsAfter := xrayState.currentBuildState(); epochAfter != epochBefore || revocationsAfter != revocationsBefore {
		t.Fatalf("preview changed xray lifecycle state: epoch %d->%d revocations %d->%d", epochBefore, epochAfter, revocationsBefore, revocationsAfter)
	}
}

func TestChangeInboundTagPreservesInboundAndClients(t *testing.T) {
	const enabled = false
	t.Run("disabled", func(t *testing.T) {
		initInboundTagTestDB(t)
		ib := tagTestInbound(t, 1, 200, "in-200-tcp")
		ib.Enable = enabled
		ib.Up, ib.Down, ib.Total = 11, 22, 33
		ib.ExpiryTime = 1234
		ib.OriginNodeGuid = "origin-guid"
		ib.ShareAddrStrategy = "custom"
		ib.ShareAddr = "edge.example.com"
		ib.SubSortIndex = 7
		if err := database.GetDB().Save(ib).Error; err != nil {
			t.Fatalf("set inbound fields: %v", err)
		}
		seedXrayTemplate(t, tagTemplate(ib.Tag))

		client := &model.ClientRecord{Email: "tag-client@example.test", UUID: "11111111-1111-1111-1111-111111111111", Enable: true}
		if err := database.GetDB().Create(client).Error; err != nil {
			t.Fatalf("create client: %v", err)
		}
		if err := database.GetDB().Create(&model.ClientInbound{ClientId: client.Id, InboundId: ib.Id}).Error; err != nil {
			t.Fatalf("link client: %v", err)
		}
		traffic := &xray.ClientTraffic{InboundId: ib.Id, Email: client.Email, Enable: true, Up: 44, Down: 55}
		if err := database.GetDB().Create(traffic).Error; err != nil {
			t.Fatalf("create client traffic: %v", err)
		}

		var before model.Inbound
		if err := database.GetDB().First(&before, ib.Id).Error; err != nil {
			t.Fatalf("read before: %v", err)
		}
		oldTemplate := readStoredTemplate(t)
		needRestart, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, before.Tag, "renamed-200")
		if err != nil {
			t.Fatalf("ChangeInboundTag: %v", err)
		}
		if !needRestart {
			t.Fatal("rename with routing/loopback references must request a restart")
		}

		var after model.Inbound
		if err := database.GetDB().First(&after, ib.Id).Error; err != nil {
			t.Fatalf("read after: %v", err)
		}
		if after.Tag != "renamed-200" {
			t.Fatalf("tag = %q, want renamed-200", after.Tag)
		}
		if after.Id != before.Id || after.UserId != before.UserId || after.Up != 11 || after.Down != 22 ||
			after.Total != 33 || after.Remark != before.Remark || after.SubSortIndex != 7 ||
			after.Enable != enabled || after.ExpiryTime != 1234 || after.TrafficReset != before.TrafficReset ||
			after.TrafficResetDay != before.TrafficResetDay || after.LastTrafficResetTime != before.LastTrafficResetTime ||
			after.Listen != before.Listen || after.Port != before.Port || after.Protocol != before.Protocol ||
			after.Settings != before.Settings || after.StreamSettings != before.StreamSettings ||
			after.Sniffing != before.Sniffing || after.ShareAddrStrategy != "custom" ||
			after.ShareAddr != "edge.example.com" || after.OriginNodeGuid != "origin-guid" {
			t.Fatalf("unrelated inbound fields changed: before=%+v after=%+v", before, after)
		}

		var links int64
		if err := database.GetDB().Model(&model.ClientInbound{}).Where("inbound_id = ?", ib.Id).Count(&links).Error; err != nil {
			t.Fatalf("count client links: %v", err)
		}
		if links != 1 {
			t.Fatalf("client links = %d, want 1", links)
		}
		var storedClient model.ClientRecord
		if err := database.GetDB().First(&storedClient, client.Id).Error; err != nil || storedClient.Email != client.Email {
			t.Fatalf("client membership changed: %+v %v", storedClient, err)
		}
		var storedTraffic xray.ClientTraffic
		if err := database.GetDB().First(&storedTraffic, traffic.Id).Error; err != nil {
			t.Fatalf("read client traffic: %v", err)
		}
		if storedTraffic.Up != 44 || storedTraffic.Down != 55 {
			t.Fatalf("client usage changed: up=%d down=%d", storedTraffic.Up, storedTraffic.Down)
		}

		newTemplate := readStoredTemplate(t)
		beforeCfg, afterCfg := mustJSONMap(t, oldTemplate), mustJSONMap(t, newTemplate)
		if !reflect.DeepEqual(beforeCfg["log"], afterCfg["log"]) ||
			!reflect.DeepEqual(beforeCfg["dns"], afterCfg["dns"]) {
			t.Fatalf("unrelated template fields changed: before=%v after=%v", beforeCfg, afterCfg)
		}
		beforeRouting, _ := beforeCfg["routing"].(map[string]any)
		afterRouting, _ := afterCfg["routing"].(map[string]any)
		if !reflect.DeepEqual(beforeRouting["domainStrategy"], afterRouting["domainStrategy"]) ||
			!reflect.DeepEqual(beforeRouting["balancers"], afterRouting["balancers"]) {
			t.Fatalf("unrelated routing fields changed: before=%v after=%v", beforeRouting, afterRouting)
		}
		rules := routingRulesFromTemplate(t, newTemplate)
		named, multi := false, false
		for _, rule := range rules {
			tags := readInboundTags(rule["inboundTag"])
			if slices.Contains(tags, "renamed-200") {
				named = true
				if slices.Contains(tags, "api") {
					multi = true
				}
			}
		}
		if !named || !multi {
			t.Fatalf("renamed rule tags missing: %+v", rules)
		}
		outbounds := outboundsFromCfg(afterCfg)
		loopback := outbounds[1].(map[string]any)["settings"].(map[string]any)
		if loopback["inboundTag"] != "renamed-200" {
			t.Fatalf("loopback inboundTag = %v", loopback["inboundTag"])
		}
		if !reflect.DeepEqual(outbounds[0].(map[string]any)["settings"], outboundsFromCfg(beforeCfg)[0].(map[string]any)["settings"]) {
			t.Fatal("unrelated outbound settings changed")
		}
	})
}

func TestChangeInboundTagRejectsEnabledAndSidecar(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*model.Inbound)
		want   error
		reason string
	}{
		{
			name:   "enabled",
			mutate: func(ib *model.Inbound) { ib.Enable = true },
			want:   ErrInboundTagEnabled,
			reason: inboundTagReasonEnabled,
		},
		{
			name:   "sidecar",
			mutate: func(ib *model.Inbound) { ib.Protocol = model.MTProto },
			want:   ErrInboundTagProtocolUnsupported,
			reason: inboundTagReasonSidecar,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			initInboundTagTestDB(t)
			ib := tagTestInbound(t, 1, 315, "in-315-tcp")
			tc.mutate(ib)
			if err := database.GetDB().Save(ib).Error; err != nil {
				t.Fatalf("save inbound: %v", err)
			}
			seedXrayTemplate(t, tagTemplate(ib.Tag))
			oldTemplate := readStoredTemplate(t)
			epochBefore, revocationsBefore := xrayState.currentBuildState()
			hadPendingRestart := pendingXrayRestart.Load() != nil

			check, err := (&InboundService{}).CheckTagChange(1, ib.Id, "renamed-315")
			if err != nil {
				t.Fatalf("CheckTagChange: %v", err)
			}
			if check.Valid || check.Reason != tc.reason {
				t.Fatalf("preview = %+v, want reason %q", check, tc.reason)
			}
			if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-315"); !errors.Is(err, tc.want) {
				t.Fatalf("rename err = %v, want %v", err, tc.want)
			}
			var stored model.Inbound
			if err := database.GetDB().First(&stored, ib.Id).Error; err != nil {
				t.Fatalf("reload: %v", err)
			}
			if stored.Tag != ib.Tag {
				t.Fatalf("tag changed to %q", stored.Tag)
			}
			if got := readStoredTemplate(t); got != oldTemplate {
				t.Fatal("template changed for an unsupported rename")
			}
			if epochAfter, revocationsAfter := xrayState.currentBuildState(); epochAfter != epochBefore ||
				revocationsAfter != revocationsBefore {
				t.Fatal("unsupported rename changed the Xray lifecycle epoch")
			}
			if (pendingXrayRestart.Load() != nil) != hadPendingRestart {
				t.Fatal("unsupported rename changed the pending restart state")
			}
		})
	}
}

func TestChangeInboundTagDisabledWithoutReferencesDoesNotRestart(t *testing.T) {
	initInboundTagTestDB(t)
	ib := tagTestInbound(t, 1, 201, "in-201-tcp")
	seedXrayTemplate(t, `{"inbounds":[],"outbounds":[{"tag":"direct","protocol":"freedom"}],"routing":{"rules":[]}}`)
	needRestart, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-201")
	if err != nil {
		t.Fatalf("ChangeInboundTag: %v", err)
	}
	if needRestart {
		t.Fatal("disabled inbound without references must not request a restart")
	}
}

func TestChangeInboundTagNoopAndValidation(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(t *testing.T) (expected, target string)
		userID  int
		wantErr error
	}{
		{
			name: "unchanged",
			mutate: func(t *testing.T) (string, string) {
				return "in-300-tcp", "in-300-tcp"
			},
			userID: 1,
		},
		{
			name: "blank",
			mutate: func(t *testing.T) (string, string) {
				return "in-300-tcp", "   "
			},
			userID:  1,
			wantErr: ErrInboundTagBlank,
		},
		{
			name: "too-long",
			mutate: func(t *testing.T) (string, string) {
				return "in-300-tcp", strings.Repeat("x", maxInboundTagLength+1)
			},
			userID:  1,
			wantErr: ErrInboundTagTooLong,
		},
		{
			name: "stale",
			mutate: func(t *testing.T) (string, string) {
				return "not-the-current-tag", "renamed-300"
			},
			userID:  1,
			wantErr: ErrInboundTagStale,
		},
		{
			name: "ownership",
			mutate: func(t *testing.T) (string, string) {
				return "in-300-tcp", "renamed-300"
			},
			userID: 2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			initInboundTagTestDB(t)
			ib := tagTestInbound(t, 1, 300, "in-300-tcp")
			seedXrayTemplate(t, tagTemplate(ib.Tag))
			expected, target := tc.mutate(t)
			db := database.GetDB()
			var writes int
			hook := func(*gorm.DB) { writes++ }
			if err := db.Callback().Update().After("gorm:update").Register("test:tag_noop_update", hook); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Update().Remove("test:tag_noop_update") })

			_, err := (&InboundService{}).ChangeInboundTag(tc.userID, ib.Id, expected, target)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			} else if tc.name == "ownership" {
				if err == nil {
					t.Fatal("ownership mismatch must fail")
				}
			} else if err != nil {
				t.Fatalf("ChangeInboundTag: %v", err)
			}

			var stored model.Inbound
			if err := db.First(&stored, ib.Id).Error; err != nil {
				t.Fatalf("reload: %v", err)
			}
			if stored.Tag != "in-300-tcp" {
				t.Fatalf("tag = %q, want in-300-tcp", stored.Tag)
			}
			if writes != 0 {
				t.Fatalf("rejected/no-op rename wrote %d rows, want 0", writes)
			}
		})
	}
}

func TestChangeInboundTagRejectsTargetOccupiedAfterPreview(t *testing.T) {
	initInboundTagTestDB(t)
	svc := &InboundService{}
	ib := tagTestInbound(t, 1, 301, "in-301-tcp")
	seedXrayTemplate(t, tagTemplate(ib.Tag))
	check, err := svc.CheckTagChange(1, ib.Id, "renamed-301")
	if err != nil || !check.Valid {
		t.Fatalf("preview = %+v, %v; want valid", check, err)
	}
	other := tagTestInbound(t, 1, 302, "renamed-301")
	if _, err := svc.ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-301"); !errors.Is(err, ErrInboundTagInUse) {
		t.Fatalf("rename err = %v, want ErrInboundTagInUse", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || stored.Tag != ib.Tag {
		t.Fatalf("source tag changed: %q %v", stored.Tag, err)
	}
	var occupied model.Inbound
	if err := database.GetDB().First(&occupied, other.Id).Error; err != nil || occupied.Tag != "renamed-301" {
		t.Fatalf("occupied inbound changed: %q %v", occupied.Tag, err)
	}
}

func TestChangeInboundTagPreservesConcurrentUnrelatedEdit(t *testing.T) {
	initInboundTagTestDB(t)
	svc := &InboundService{}
	a := tagTestInbound(t, 1, 303, "in-303-tcp")
	b := tagTestInbound(t, 1, 304, "in-304-tcp")
	seedXrayTemplate(t, tagTemplate(a.Tag))
	if _, err := svc.CheckTagChange(1, a.Id, "renamed-303"); err != nil {
		t.Fatalf("preview: %v", err)
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", a.Id).Update("remark", "edited while open").Error; err != nil {
		t.Fatalf("concurrent edit: %v", err)
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", b.Id).Update("remark", "neighbour edited").Error; err != nil {
		t.Fatalf("neighbour edit: %v", err)
	}
	if _, err := svc.ChangeInboundTag(1, a.Id, a.Tag, "renamed-303"); err != nil {
		t.Fatalf("ChangeInboundTag: %v", err)
	}
	var afterA, afterB model.Inbound
	if err := database.GetDB().First(&afterA, a.Id).Error; err != nil {
		t.Fatalf("reload A: %v", err)
	}
	if err := database.GetDB().First(&afterB, b.Id).Error; err != nil {
		t.Fatalf("reload B: %v", err)
	}
	if afterA.Remark != "edited while open" || afterA.Tag != "renamed-303" {
		t.Fatalf("A = tag %q remark %q", afterA.Tag, afterA.Remark)
	}
	if afterB.Remark != "neighbour edited" || afterB.Tag != b.Tag {
		t.Fatalf("B = tag %q remark %q", afterB.Tag, afterB.Remark)
	}
}

func TestChangeInboundTagRespectsMoveFence(t *testing.T) {
	initInboundTagTestDB(t)
	ib := tagTestInbound(t, 1, 305, "in-305-tcp")
	seedXrayTemplate(t, tagTemplate(ib.Tag))
	job := model.InboundMoveJob{
		OperationID:       "00000000-0000-0000-0000-000000000305",
		InboundID:         ib.Id,
		ActiveInboundID:   &ib.Id,
		SourceNodeID:      0,
		DestinationNodeID: 1,
		SnapshotDigest:    strings.Repeat("a", 64),
		Phase:             inboundmove.Reserved,
	}
	if err := database.GetDB().Create(&job).Error; err != nil {
		t.Fatalf("create move job: %v", err)
	}
	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-305"); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("rename err = %v, want ErrReserved", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || stored.Tag != ib.Tag {
		t.Fatalf("tag changed under fence: %q %v", stored.Tag, err)
	}
}

func TestChangeInboundTagTemplateWriteFailureRollsBack(t *testing.T) {
	initInboundTagTestDB(t)
	ib := tagTestInbound(t, 1, 306, "in-306-tcp")
	seedXrayTemplate(t, tagTemplate(ib.Tag))
	oldTemplate := readStoredTemplate(t)
	db := database.GetDB()
	hook := func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "settings" {
			tx.AddError(errors.New("injected template write failure"))
		}
	}
	if err := db.Callback().Update().Before("gorm:update").Register("test:tag_template_failure", hook); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove("test:tag_template_failure") })

	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-306"); err == nil {
		t.Fatal("rename must fail when the template write fails")
	}
	var stored model.Inbound
	if err := db.First(&stored, ib.Id).Error; err != nil || stored.Tag != ib.Tag {
		t.Fatalf("partial rename persisted: %q %v", stored.Tag, err)
	}
	if got := readStoredTemplate(t); got != oldTemplate {
		t.Fatal("template changed despite the failed transaction")
	}
}

func TestChangeInboundTagRejectsReservedTemplateTag(t *testing.T) {
	initInboundTagTestDB(t)
	ib := tagTestInbound(t, 1, 311, "in-311-tcp")
	template := strings.Replace(tagTemplate(ib.Tag), `"log":`, `"inbounds": [{"tag": "reserved-tag"}], "log":`, 1)
	seedXrayTemplate(t, template)
	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "reserved-tag"); !errors.Is(err, ErrInboundTagInUse) {
		t.Fatalf("rename err = %v, want ErrInboundTagInUse", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || stored.Tag != ib.Tag {
		t.Fatalf("reserved rename changed the tag: %q %v", stored.Tag, err)
	}
}

func TestChangeInboundTagInvalidatesCachesAndLifecycle(t *testing.T) {
	initInboundTagTestDB(t)
	ib := tagTestInbound(t, 1, 312, "in-312-tcp")
	seedXrayTemplate(t, `{"inbounds":[],"outbounds":[{"tag":"direct","protocol":"freedom"}],"routing":{"rules":[]}}`)
	var invalidations int
	release := RegisterSubDataInvalidator(func() { invalidations++ })
	t.Cleanup(release)
	epochBefore, _ := xrayState.currentBuildState()
	hadPendingRestart := pendingXrayRestart.Load() != nil
	needRestart, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-312")
	if err != nil {
		t.Fatalf("ChangeInboundTag: %v", err)
	}
	if needRestart {
		t.Fatal("disabled inbound without references must not request a restart")
	}
	if invalidations == 0 {
		t.Fatal("rename did not invalidate subscription data")
	}
	if epochAfter, _ := xrayState.currentBuildState(); epochAfter != epochBefore {
		t.Fatalf("config epoch = %d, want unchanged %d", epochAfter, epochBefore)
	}
	if (pendingXrayRestart.Load() != nil) != hadPendingRestart {
		t.Fatal("rename changed the pending restart state without a runtime change")
	}
}

func TestChangeInboundTagRejectsInvalidPreparedTemplate(t *testing.T) {
	initInboundTagTestDB(t)
	ib := tagTestInbound(t, 1, 313, "in-313-tcp")
	template := fmt.Sprintf(`{"inbounds":[{"tag":"hy","port":18446,"protocol":"hysteria","settings":{"version":2,"clients":[]},"streamSettings":%s}],"routing":{"rules":[{"type":"field","inboundTag":["%s"],"outboundTag":"direct"}]},"outbounds":[{"protocol":"freedom","tag":"direct"}]}`, hysteriaSalamanderStream(t, ""), ib.Tag)
	seedXrayTemplate(t, template)
	epochBefore, revocationsBefore := xrayState.currentBuildState()
	hadPendingRestart := pendingXrayRestart.Load() != nil
	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-313"); err == nil ||
		!strings.Contains(err.Error(), "salamander finalmask password must be at least 4 bytes") {
		t.Fatalf("rename err = %v, want the CheckXrayConfig rejection", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || stored.Tag != ib.Tag {
		t.Fatalf("tag changed after failed validation: %q %v", stored.Tag, err)
	}
	if got := readStoredTemplate(t); got != template {
		t.Fatal("template changed after failed validation")
	}
	if epochAfter, revocationsAfter := xrayState.currentBuildState(); epochAfter != epochBefore ||
		revocationsAfter != revocationsBefore {
		t.Fatal("failed validation changed the Xray lifecycle epoch")
	}
	if (pendingXrayRestart.Load() != nil) != hadPendingRestart {
		t.Fatal("failed validation changed the pending restart state")
	}
}

func TestChangeInboundTagRejectsAccountingGateFailure(t *testing.T) {
	initInboundTagTestDB(t)
	RegisterTrafficAccountingGate(tagTestGate{pauseErr: errors.New("traffic poll is busy")})
	t.Cleanup(func() { RegisterTrafficAccountingGate(tagTestGate{}) })
	ib := tagTestInbound(t, 1, 314, "in-314-tcp")
	seedXrayTemplate(t, tagTemplate(ib.Tag))
	oldTemplate := readStoredTemplate(t)
	epochBefore, _ := xrayState.currentBuildState()
	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-314"); !errors.Is(err, ErrInboundTagAccountingBusy) {
		t.Fatalf("rename err = %v, want ErrInboundTagAccountingBusy", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || stored.Tag != ib.Tag {
		t.Fatalf("tag changed despite gate failure: %q %v", stored.Tag, err)
	}
	if got := readStoredTemplate(t); got != oldTemplate {
		t.Fatal("template changed despite gate failure")
	}
	if epochAfter, _ := xrayState.currentBuildState(); epochAfter != epochBefore {
		t.Fatal("gate failure changed the Xray lifecycle epoch")
	}
}

func TestChangeInboundTagRejectsLiveRuntimeTag(t *testing.T) {
	initInboundTagTestDB(t)
	ib := tagTestInbound(t, 1, 317, "in-317-tcp")
	seedXrayTemplate(t, tagTemplate(ib.Tag))
	previous := liveInboundTagsForRename
	liveInboundTagsForRename = func(context.Context) (map[string]struct{}, error) {
		return map[string]struct{}{ib.Tag: {}}, nil
	}
	t.Cleanup(func() { liveInboundTagsForRename = previous })
	epochBefore, _ := xrayState.currentBuildState()
	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-317"); !errors.Is(err, ErrInboundTagRuntimeActive) {
		t.Fatalf("rename err = %v, want ErrInboundTagRuntimeActive", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || stored.Tag != ib.Tag {
		t.Fatalf("tag changed while live: %q %v", stored.Tag, err)
	}
	if epochAfter, _ := xrayState.currentBuildState(); epochAfter != epochBefore {
		t.Fatal("live-tag rejection changed the Xray lifecycle epoch")
	}
}

func TestChangeInboundTagPausesAndResumesAccounting(t *testing.T) {
	initInboundTagTestDB(t)
	var paused, resumed int
	RegisterTrafficAccountingGate(recordingTagGate{paused: &paused, resumed: &resumed})
	t.Cleanup(func() { RegisterTrafficAccountingGate(tagTestGate{}) })
	ib := tagTestInbound(t, 1, 318, "in-318-tcp")
	seedXrayTemplate(t, tagTemplate(ib.Tag))
	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-318"); err != nil {
		t.Fatalf("ChangeInboundTag: %v", err)
	}
	if paused != 1 || resumed != 1 {
		t.Fatalf("accounting gate pause/resume = %d/%d, want 1/1", paused, resumed)
	}
}

func TestChangeInboundTagRetriesInterleavedAutomaticRewrite(t *testing.T) {
	initInboundTagTestDB(t)
	db := database.GetDB()
	if err := db.Where("key = ?", xrayTemplateSettingKey).Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("delete template setting: %v", err)
	}
	InvalidateSettingKey(xrayTemplateSettingKey)
	ib := tagTestInbound(t, 1, 316, "in-316-tcp")
	autoTemplate := fmt.Sprintf(`{"log":{"loglevel":"debug"},"routing":{"rules":[{"type":"field","inboundTag":["%s","auto-old"],"outboundTag":"direct"}]},"outbounds":[{"tag":"direct","protocol":"freedom","settings":{"auto":true}}]}`, ib.Tag)
	previousDefault := defaultValueMap[xrayTemplateSettingKey]
	defaultValueMap[xrayTemplateSettingKey] = autoTemplate
	t.Cleanup(func() { defaultValueMap[xrayTemplateSettingKey] = previousDefault })
	fired := false
	previousHook := beforeXrayTemplateCAS
	beforeXrayTemplateCAS = func() {
		if fired {
			return
		}
		fired = true
		if err := (&SettingService{}).saveSetting(xrayTemplateSettingKey, autoTemplate); err != nil {
			t.Fatalf("seed interleaved template: %v", err)
		}
		if _, err := (&XraySettingService{}).PropagateInboundTagRename("auto-old", "auto-new"); err != nil {
			t.Fatalf("interleaved automatic rewrite: %v", err)
		}
	}
	t.Cleanup(func() { beforeXrayTemplateCAS = previousHook })

	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-316"); err != nil {
		t.Fatalf("ChangeInboundTag: %v", err)
	}
	var stored model.Inbound
	if err := db.First(&stored, ib.Id).Error; err != nil || stored.Tag != "renamed-316" {
		t.Fatalf("stored tag = %q, %v", stored.Tag, err)
	}
	template := readStoredTemplate(t)
	rules := routingRulesFromTemplate(t, template)
	found := false
	for _, rule := range rules {
		tags := readInboundTags(rule["inboundTag"])
		if slices.Contains(tags, "renamed-316") && slices.Contains(tags, "auto-new") {
			found = true
		}
	}
	if !found {
		t.Fatalf("interleaved rule tags = %+v", rules)
	}
	cfg := mustJSONMap(t, template)
	if !reflect.DeepEqual(cfg["log"], map[string]any{"loglevel": "debug"}) {
		t.Fatalf("automatic writer's log field was lost: %v", cfg["log"])
	}
	settings := outboundsFromCfg(cfg)[0].(map[string]any)["settings"]
	if !reflect.DeepEqual(settings, map[string]any{"auto": true}) {
		t.Fatalf("automatic writer's outbound settings were lost: %v", settings)
	}
}

func TestChangeInboundTagOldTagReuseMapsToNewInbound(t *testing.T) {
	initInboundTagTestDB(t)
	ib := tagTestInbound(t, 1, 319, "in-319-tcp")
	seedXrayTemplate(t, tagTemplate(ib.Tag))
	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-319"); err != nil {
		t.Fatalf("ChangeInboundTag: %v", err)
	}
	reused := tagTestInbound(t, 1, 320, ib.Tag)
	if _, _, err := (&InboundService{}).AddXrayTrafficBatch("reuse-batch", []*xray.Traffic{
		{IsInbound: true, Tag: ib.Tag, Up: 5, Down: 6},
	}, nil); err != nil {
		t.Fatalf("AddXrayTrafficBatch: %v", err)
	}
	var renamed, replacement model.Inbound
	if err := database.GetDB().First(&renamed, ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&replacement, reused.Id).Error; err != nil {
		t.Fatal(err)
	}
	if renamed.Up != 0 || renamed.Down != 0 {
		t.Fatalf("old inbound received reused-tag traffic: up %d down %d", renamed.Up, renamed.Down)
	}
	if replacement.Up != 5 || replacement.Down != 6 {
		t.Fatalf("reused tag traffic = up %d down %d, want 5/6", replacement.Up, replacement.Down)
	}
}

func TestCheckTagChangeNodeHostedRejected(t *testing.T) {
	initInboundTagTestDB(t)
	nodeID := 1
	ib := tagTestInbound(t, 1, 307, "in-307-tcp")
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("node_id", nodeID).Error; err != nil {
		t.Fatalf("assign node: %v", err)
	}
	check, err := (&InboundService{}).CheckTagChange(1, ib.Id, "renamed-307")
	if err != nil {
		t.Fatalf("CheckTagChange: %v", err)
	}
	if check.Valid || check.Reason != inboundTagReasonNodeUnsupported {
		t.Fatalf("node preview = %+v, want node-unsupported", check)
	}
	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-307"); !errors.Is(err, ErrInboundTagNodeUnsupported) {
		t.Fatalf("rename err = %v, want ErrInboundTagNodeUnsupported", err)
	}
}

func TestChangeInboundTagSubscriptionOrderUnchanged(t *testing.T) {
	initInboundTagTestDB(t)
	a := tagTestInbound(t, 1, 308, "in-308-tcp")
	b := tagTestInbound(t, 1, 309, "in-309-tcp")
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", a.Id).Update("sub_sort_index", 2).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", b.Id).Update("sub_sort_index", 1).Error; err != nil {
		t.Fatal(err)
	}
	seedXrayTemplate(t, tagTemplate(a.Tag))
	if _, err := (&InboundService{}).ChangeInboundTag(1, a.Id, a.Tag, "renamed-308"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := (&SettingService{}).setString("inboundListOrder", "subSortIndex"); err != nil {
		t.Fatalf("set inbound list order: %v", err)
	}
	list, err := (&InboundService{}).GetInboundsSlim(1)
	if err != nil {
		t.Fatalf("GetInboundsSlim: %v", err)
	}
	if len(list) != 2 || list[0].Id != b.Id || list[1].Id != a.Id {
		t.Fatalf("subscription order changed: %+v", list)
	}
}

func TestChangeInboundTagPostgres(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to run the PostgreSQL inbound tag rename test")
	}
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open PostgreSQL admin connection: %v", err)
	}
	handle, err := admin.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	schema := fmt.Sprintf("inbound_tag_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = database.CloseDB()
		if err := admin.Exec("DROP SCHEMA " + schema + " CASCADE").Error; err != nil {
			t.Error(err)
		}
	})
	scoped := dsn
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		if parsed, err := url.Parse(dsn); err == nil {
			query := parsed.Query()
			query.Set("search_path", schema)
			parsed.RawQuery = query.Encode()
			scoped = parsed.String()
		}
	} else {
		scoped = dsn + " search_path=" + schema
	}
	t.Setenv("XUI_DB_TYPE", "postgres")
	t.Setenv("XUI_DB_DSN", scoped)
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "pg.db"))
	RegisterTrafficAccountingGate(tagTestGate{})
	t.Cleanup(func() { RegisterTrafficAccountingGate(nil) })
	prevMgr := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{
		APIPort:        func() int { return 0 },
		SetNeedRestart: func() {},
	}))
	t.Cleanup(func() { runtime.SetManager(prevMgr) })

	ib := tagTestInbound(t, 1, 310, "in-310-tcp")
	seedXrayTemplate(t, tagTemplate(ib.Tag))
	if _, err := (&InboundService{}).ChangeInboundTag(1, ib.Id, ib.Tag, "renamed-310"); err != nil {
		t.Fatalf("ChangeInboundTag: %v", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || stored.Tag != "renamed-310" {
		t.Fatalf("stored tag = %q, %v", stored.Tag, err)
	}
	template := readStoredTemplate(t)
	rules := routingRulesFromTemplate(t, template)
	found := false
	for _, rule := range rules {
		if slices.Contains(readInboundTags(rule["inboundTag"]), "renamed-310") {
			found = true
		}
	}
	if !found {
		t.Fatalf("rule tags = %+v", rules)
	}
}
