package controller

import (
	"errors"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// failSQLOn makes one kind of write fail from now on, after everything a request commits before it.
func failSQLOn(t *testing.T, event string) {
	t.Helper()
	trigger := "CREATE TRIGGER fail_late_write BEFORE " + event + " BEGIN SELECT RAISE(ABORT, 'injected late failure'); END"
	if err := database.GetDB().Exec(trigger).Error; err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}
}

// TestBulkHandlersFlagRestartAfterALateFailure: what a bulk request committed before it failed is
// live in the database only, until Xray is flagged for the restart.
func TestBulkHandlersFlagRestartAfterALateFailure(t *testing.T) {
	const email = "late-failure@example.com"
	deplete := func(t *testing.T, cutOff bool) {
		t.Helper()
		if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", email).
			Updates(map[string]any{"total": 10, "up": 20, "enable": !cutOff}).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).
			Updates(map[string]any{"total_gb": 10, "enable": !cutOff}).Error; err != nil {
			t.Fatal(err)
		}
		if cutOff {
			off := gorm.Expr(`REPLACE(settings, '"enable":true', '"enable":false')`)
			if err := database.GetDB().Model(&model.Inbound{}).Where("1 = 1").Update("settings", off).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := []struct {
		name   string
		arm    func(t *testing.T)
		handle func(a *ClientController, c *gin.Context)
		body   any
	}{
		{
			name: "adjust",
			arm: func(t *testing.T) {
				deplete(t, true)
				hostSecondInboundOnNode(t, email)
				failSQLOn(t, "UPDATE OF enable ON client_traffics")
			},
			handle: (*ClientController).bulkAdjust,
			body:   map[string]any{"emails": []string{email}, "addBytes": 1000},
		},
		{
			name: "delete depleted",
			arm: func(t *testing.T) {
				deplete(t, false)
				failDeletesFrom(t, "client_global_traffics")
			},
			handle: (*ClientController).delDepleted,
		},
		{
			name: "switch off",
			arm: func(t *testing.T) {
				hostSecondInboundOnNode(t, email)
				failSQLOn(t, "UPDATE OF enable ON client_traffics")
			},
			handle: (*ClientController).bulkDisable,
			body:   map[string]any{"emails": []string{email}},
		},
		{
			name:   "reset one",
			arm:    func(t *testing.T) { deplete(t, true) },
			handle: (*ClientController).resetTrafficByEmail,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			healthy, broken := seedPartlyApplyingClient(t, email, 43400+10*i)
			if tc.name != "reset one" {
				repairInbound(t, healthy, broken)
			}
			tc.arm(t)
			a := &ClientController{}
			a.xrayService.IsNeedRestartAndSetFalse()
			c, w := postCtx(t, email, tc.body)
			tc.handle(a, c)

			assertPartialApply(t, w)
			if !a.xrayService.IsNeedRestartAndSetFalse() {
				t.Fatalf("the restart of the committed part was dropped; response %s", w.Body)
			}
		})
	}
}

// hostSecondInboundOnNode keeps a bulk switch on the path that commits inbound by inbound.
func hostSecondInboundOnNode(t *testing.T, email string) {
	t.Helper()
	db := database.GetDB()
	node := &model.Node{Name: "away", Address: "127.0.0.1", Port: 1, Enable: false, Status: "offline"}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	second := db.Model(&model.ClientInbound{}).Select("MAX(inbound_id)").
		Where("client_id = (SELECT id FROM clients WHERE email = ?)", email)
	if err := db.Model(&model.Inbound{}).Where("id = (?)", second).Update("node_id", node.Id).Error; err != nil {
		t.Fatal(err)
	}
}

func repairInbound(t *testing.T, healthy, broken int) {
	t.Helper()
	db := database.GetDB()
	var inbound model.Inbound
	if err := db.First(&inbound, healthy).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", broken).Update("settings", inbound.Settings).Error; err != nil {
		t.Fatal(err)
	}
}

func failDeletesFrom(t *testing.T, table string) {
	t.Helper()
	const hook = "test:fail_late_delete"
	callback := database.GetDB().Callback().Delete()
	if err := callback.After("gorm:delete").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == table && tx.Error == nil {
			tx.AddError(errors.New("injected late failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = callback.Remove(hook) })
}
