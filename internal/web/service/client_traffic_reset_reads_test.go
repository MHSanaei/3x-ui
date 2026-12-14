package service

import (
	"slices"
	"sync"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

func isolateResetReadTest(t *testing.T) {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("client_reset_reads")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
}

func captureInboundSelects(t *testing.T, fn func()) [][]string {
	t.Helper()
	db := database.GetDB()
	var mu sync.Mutex
	var selects [][]string
	cb := "test:capture_inbound_selects"
	if err := db.Callback().Query().Before("gorm:query").Register(cb, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "inbounds" {
			mu.Lock()
			selects = append(selects, slices.Clone(tx.Statement.Selects))
			mu.Unlock()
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
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(selects)
}

func TestResetClientTrafficEnabledEntryReadsSettingsOnce(t *testing.T) {
	isolateResetReadTest(t)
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

	if len(selects) != 1 || len(selects[0]) != 0 {
		t.Fatalf("inbound SELECTs = %v, want only the full decision row", selects)
	}
	if tr := trafficOf(t, email); tr.Up != 0 || tr.Down != 0 || !tr.Enable {
		t.Fatalf("traffic after reset = %+v, want enabled at 0/0", tr)
	}
	if c, _ := settingsClient(t, ib.Id, email); !c.Enable {
		t.Fatal("a no-flip reset changed the stored entry")
	}
}

func TestResetClientTrafficRemoteReenableReadsSettingsTwice(t *testing.T) {
	isolateResetReadTest(t)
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

	if len(selects) != 2 || len(selects[0]) != 0 || !slices.Equal(selects[1], []string{"settings"}) {
		t.Fatalf("inbound SELECTs = %v, want one full decision row then settings only", selects)
	}
	assertEnableEverywhere(t, &ClientService{}, &InboundService{}, ib.Id, email, true)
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

func TestResetClientTrafficLocalReenableReadsSettingsTwice(t *testing.T) {
	isolateResetReadTest(t)
	const email = "wg-reset-reads@x"
	ib, probe := seedQuotaDisabledClient(t, 51843, model.WireGuard, model.Client{
		Email: email, SubID: "sub-" + email, PublicKey: resetProbePeerKey,
		AllowedIPs: []string{"10.0.0.9/32"}, KeepAlive: model.KeepAlivePtr(25),
	})
	svc := &InboundService{}

	selects := captureInboundSelects(t, func() {
		needRestart, err := svc.ResetClientTraffic(ib.Id, email)
		if err != nil || needRestart {
			t.Fatalf("ResetClientTraffic restart=%v, err=%v", needRestart, err)
		}
	})

	probe.mu.Lock()
	users, errs := probe.addUsers, probe.addErrs
	probe.mu.Unlock()
	if len(users) != 1 || errs[0] != nil || users[0]["publicKey"] != resetProbePeerKey {
		t.Fatalf("core re-adds = %v, errors = %v, want one accepted WireGuard peer", users, errs)
	}
	assertEnableEverywhere(t, &ClientService{}, svc, ib.Id, email, true)
	if tr := trafficOf(t, email); tr.Up != 0 || tr.Down != 0 {
		t.Fatalf("traffic after local reset = %d/%d, want 0/0", tr.Up, tr.Down)
	}

	if len(selects) != 2 || len(selects[0]) != 0 || !slices.Equal(selects[1], []string{"settings"}) {
		t.Fatalf("inbound SELECTs = %v, want one full decision row then settings only", selects)
	}
}
