package service

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

const directOff = `{"outbounds":[{"protocol":"freedom","tag":"direct","enabled":false}],"routing":{"rules":[]}}`

func outboundChangePostgresDB(t *testing.T, template string) *gorm.DB {
	t.Helper()
	db := durablePostgresDB(t)
	reset := func() {
		if err := db.Exec("TRUNCATE outbound_subscriptions RESTART IDENTITY").Error; err != nil {
			t.Fatalf("reset subscriptions: %v", err)
		}
		if err := db.Exec("DELETE FROM settings WHERE key IN ('xrayTemplateConfig', 'panelOutbound')").Error; err != nil {
			t.Fatalf("reset settings: %v", err)
		}
		InvalidateSettingKey("xrayTemplateConfig")
		InvalidateSettingKey("panelOutbound")
	}
	reset()
	t.Cleanup(reset)
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatal(err)
	}
	return db
}

func waitForSettingsLockWaiter(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var waiting int64
		if err := database.GetDB().Raw("SELECT count(*) FROM pg_locks WHERE NOT granted AND relation = 'settings'::regclass").Scan(&waiting).Error; err != nil {
			t.Errorf("read locks: %v", err)
			return
		}
		if waiting > 0 || done() {
			return
		}
	}
	t.Error("nothing waited for the first change")
}

// holdFirstWrite stops the first change between its check and its write until meet returns.
func holdFirstWrite(t *testing.T, db *gorm.DB, meet func(arrived *atomic.Int32)) {
	t.Helper()
	var arrived atomic.Int32
	hold := func(tx *gorm.DB) {
		if table := tx.Statement.Table; table != "settings" && table != "outbound_subscriptions" {
			return
		}
		if arrived.Add(1) == 1 {
			meet(&arrived)
		}
	}
	if err := db.Callback().Update().Before("gorm:update").Register("test:hold_update", hold); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Delete().Before("gorm:delete").Register("test:hold_delete", hold); err != nil {
		t.Fatal(err)
	}
}

// Each change leaves one outbound running when it is alone; both together would leave none.
func TestCompetingOutboundChangesOnPostgres(t *testing.T) {
	const directOn = `{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"rules":[]}}`
	type change func(t *testing.T, p *provider) func() error
	switchOff := func(t *testing.T, p *provider) func() error {
		item, _ := importedItem(t, p.sub.TagPrefix+"hk")
		return func() error {
			return (&XraySettingService{}).SaveXraySettingWithSwitches(directOff, []SubscriptionSwitch{{item.SubscriptionId, item.Key, false}})
		}
	}
	remove := func(_ *testing.T, p *provider) func() error {
		return func() error { return (&OutboundSubscriptionService{}).Delete(p.sub.Id) }
	}
	empty := func(_ *testing.T, p *provider) func() error {
		p.links = nil
		return func() error {
			_, err := (&OutboundSubscriptionService{}).Refresh(p.sub.Id)
			return err
		}
	}
	saveWithoutSwitches := func(*testing.T, *provider) func() error {
		return func() error { return (&XraySettingService{}).SaveXraySetting(directOff) }
	}
	tests := []struct {
		name, template string
		first, second  change
	}{
		{"two switches", directOff, switchOff, switchOff},
		{"switch and refresh", directOff, switchOff, empty},
		{"switch and deletion", directOff, switchOff, remove},
		{"refresh and deletion", directOff, empty, remove},
		{"template save and deletion", directOn, saveWithoutSwitches, remove},
		{"template save and refresh", directOn, saveWithoutSwitches, empty},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := outboundChangePostgresDB(t, tt.template)
			var a *provider
			if tt.template == directOff {
				a = newProvider(t, "a-", vlessLink(1, "1.1.1.1", "HK"))
			}
			b := newProvider(t, "b-", vlessLink(2, "2.2.2.2", "HK"))
			changes := []func() error{tt.first(t, a), tt.second(t, b)}
			holdFirstWrite(t, db, func(arrived *atomic.Int32) {
				waitForSettingsLockWaiter(t, func() bool { return arrived.Load() > 1 })
			})
			results := make(chan error, len(changes))
			for _, change := range changes {
				go func() { results <- change() }()
			}
			var refused int
			for range changes {
				if err := <-results; err == nil {
					continue
				} else if !strings.Contains(err.Error(), "at least one outbound must stay enabled") {
					t.Errorf("unexpected failure: %v", err)
				}
				refused++
			}
			if refused != 1 {
				t.Errorf("%d changes were refused, want 1", refused)
			}
			InvalidateSettingKey("xrayTemplateConfig")
			cfg, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				t.Fatal(err)
			}
			var running []any
			if err := json.Unmarshal(cfg.OutboundConfigs, &running); err != nil {
				t.Fatal(err)
			}
			if len(running) != 1 {
				t.Errorf("the core gets %d outbounds, want 1: %s", len(running), cfg.OutboundConfigs)
			}
		})
	}
}

func TestOutboundChangeAndCoreRecoveryDoNotDeadlockOnPostgres(t *testing.T) {
	recovery := func(held func()) error {
		return database.GetDB().Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(xrayRecoveryLock).Error; err != nil {
				return err
			}
			held()
			return nil
		})
	}
	setup := func(t *testing.T) (*gorm.DB, func() error) {
		db := outboundChangePostgresDB(t, directOff)
		newProvider(t, "a-", vlessLink(1, "1.1.1.1", "HK"))
		b := newProvider(t, "b-", vlessLink(2, "2.2.2.2", "HK"))
		return db, func() error { return (&OutboundSubscriptionService{}).Delete(b.sub.Id) }
	}
	never := func() bool { return false }
	t.Run("change first", func(t *testing.T) {
		db, change := setup(t)
		recovered := make(chan error, 1)
		holdFirstWrite(t, db, func(*atomic.Int32) {
			go func() { recovered <- recovery(func() {}) }()
			waitForSettingsLockWaiter(t, never)
		})
		if err := change(); err != nil {
			t.Errorf("change: %v", err)
		}
		if err := <-recovered; err != nil {
			t.Errorf("recovery: %v", err)
		}
	})
	t.Run("recovery first", func(t *testing.T) {
		_, change := setup(t)
		changed := make(chan error, 1)
		if err := recovery(func() {
			go func() { changed <- change() }()
			waitForSettingsLockWaiter(t, never)
		}); err != nil {
			t.Errorf("recovery: %v", err)
		}
		if err := <-changed; err != nil {
			t.Errorf("change: %v", err)
		}
	})
}
