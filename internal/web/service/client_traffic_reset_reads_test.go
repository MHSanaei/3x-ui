package service

import (
	"slices"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func captureInboundSelects(t *testing.T, fn func()) [][]string {
	t.Helper()
	db := database.GetDB()
	var selects [][]string
	cb := "test:capture_inbound_selects"
	if err := db.Callback().Query().Before("gorm:query").Register(cb, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "inbounds" {
			selects = append(selects, append([]string(nil), tx.Statement.Selects...))
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}
	defer func() {
		if err := db.Callback().Query().Remove(cb); err != nil {
			t.Errorf("remove query callback: %v", err)
		}
	}()
	fn()
	return selects
}

// An enabled entry needs no re-enable, so the reset must not load the full row.
func TestResetClientTrafficEnabledEntryReadsOnlyTheDecisionProjection(t *testing.T) {
	setupBulkDB(t)
	const email = "enabled-reset@x"
	clients := []model.Client{{
		Email: email, ID: "11111111-2222-3333-4444-555555555555", SubID: "sub-enabled", Enable: true,
	}}
	ib := mkInbound(t, 23301, model.VLESS, clientsSettings(t, clients))
	if err := database.GetDB().Create(&model.ClientRecord{Email: email, Enable: true}).Error; err != nil {
		t.Fatalf("create client record: %v", err)
	}
	mkTraffic(t, ib.Id, email, 10, 20, 0, 0, true)

	selects := captureInboundSelects(t, func() {
		if _, err := (&InboundService{}).ResetClientTraffic(ib.Id, email); err != nil {
			t.Fatalf("ResetClientTraffic: %v", err)
		}
	})

	want := []string{"id", "node_id", "settings"}
	if len(selects) != 1 || !slices.Equal(selects[0], want) {
		t.Fatalf("inbound SELECTs = %v, want only the decision projection %v", selects, want)
	}
	if tr := trafficOf(t, email); tr.Up != 0 || tr.Down != 0 || !tr.Enable {
		t.Fatalf("traffic after reset = %+v, want enabled at 0/0", tr)
	}
	if c, _ := settingsClient(t, ib.Id, email); !c.Enable {
		t.Fatal("a no-flip reset changed the stored entry")
	}
}

// A remote re-enable only rewrites settings; it must not materialize the full
// inbound row after the projection chose that branch.
func TestResetClientTrafficRemoteReenableReadsSettingsOnly(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	const email = "remote-reset@x"
	node := &model.Node{
		Name: "reset-node", Address: "127.0.0.1", Port: 1, ApiToken: "fixture",
		Enable: true, Status: "online",
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	clients := []model.Client{{
		Email: email, ID: "aaaaaaaa-2222-3333-4444-555555555555", SubID: "sub-remote", Enable: false,
	}}
	ib := mkInbound(t, 23302, model.VLESS, clientsSettings(t, clients))
	if err := db.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("node_id", node.Id).Error; err != nil {
		t.Fatalf("attach inbound to node: %v", err)
	}
	if err := db.Create(&model.ClientRecord{Email: email, Enable: false}).Error; err != nil {
		t.Fatalf("create client record: %v", err)
	}
	mkTraffic(t, ib.Id, email, 600, 500, 1000, 0, false)

	selects := captureInboundSelects(t, func() {
		if _, err := (&InboundService{}).ResetClientTraffic(ib.Id, email); err != nil {
			t.Fatalf("ResetClientTraffic: %v", err)
		}
	})

	wantProjection := []string{"id", "node_id", "settings"}
	wantSettings := []string{"settings"}
	if len(selects) != 2 || !slices.Equal(selects[0], wantProjection) || !slices.Equal(selects[1], wantSettings) {
		t.Fatalf("inbound SELECTs = %v, want projection then settings only", selects)
	}
	if c, _ := settingsClient(t, ib.Id, email); !c.Enable {
		t.Fatal("remote re-enable left the stored entry off")
	}
	if tr := trafficOf(t, email); !tr.Enable || tr.Up != 0 || tr.Down != 0 {
		t.Fatalf("traffic after remote reset = %+v, want enabled at 0/0", tr)
	}
	var stored model.Node
	if err := db.First(&stored, node.Id).Error; err != nil {
		t.Fatalf("read node: %v", err)
	}
	if !stored.ConfigDirty || stored.ConfigDirtyAt == 0 {
		t.Fatalf("remote re-enable did not dirty the node: %+v", stored)
	}
}
