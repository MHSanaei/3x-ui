package service

import (
	"database/sql/driver"
	"errors"
	"runtime"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func injectXrayRecoveryQueryError(t *testing.T, match func(*gorm.DB) bool) func() {
	t.Helper()
	callbacks := database.GetDB().Callback().Query()
	const name = "test:xray_recovery_query_error"
	if err := callbacks.After("gorm:query").Before("gorm:after_query").Register(name, func(tx *gorm.DB) {
		if match(tx) {
			_ = tx.AddError(driver.ErrBadConn)
		}
	}); err != nil {
		t.Fatal(err)
	}
	remove := func() {
		if err := callbacks.Remove(name); err != nil {
			t.Error(err)
		}
	}
	return remove
}

func TestXrayRecoveryRequiresCompleteSharedClientTraffic(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	inbound, first := prepareXrayRecoveryTest(t)
	db := database.GetDB()
	sibling := model.Inbound{UserId: inbound.UserId, Tag: "disabled-sibling", Protocol: inbound.Protocol, Settings: inbound.Settings}
	if err := db.Create(&sibling).Error; err != nil {
		t.Fatal(err)
	}
	clients, err := (&ClientService{}).ListForInbound(db, inbound.Id)
	if err != nil || len(clients) != 1 || !clients[0].Enable {
		t.Fatalf("expected an enabled canonical client: %v, %v", clients, err)
	}
	if err := (&ClientService{}).SyncInbound(db, sibling.Id, clients); err != nil {
		t.Fatal(err)
	}
	traffic := xray.ClientTraffic{Email: recoveryTestEmail}
	if err := db.Where("email = ?", recoveryTestEmail).Assign(map[string]any{
		"inbound_id": sibling.Id, "enable": false,
	}).FirstOrCreate(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	svc := &XrayService{}
	desired, err := svc.GetXrayConfig()
	if err != nil || retainsPriorXrayConfig(desired, first.GetConfig()) {
		t.Fatalf("complete config did not exclude the disabled shared client: %v", err)
	}
	remove := injectXrayRecoveryQueryError(t, func(tx *gorm.DB) bool {
		return tx.Statement.Table == "client_traffics" && strings.Contains(tx.Statement.SQL.String(), "email IN")
	})
	defer remove()
	if err := db.WithContext(t.Context()).Connection(func(observer *gorm.DB) error {
		before, err := xrayRecoveryRevision(observer)
		if err != nil {
			return err
		}
		incomplete, err := svc.GetXrayConfig()
		if err != nil || !retainsPriorXrayConfig(incomplete, first.GetConfig()) {
			t.Fatalf("injected backfill failure did not reproduce incomplete authorization evidence: %v", err)
		}

		// Avoid traffic maintenance, so authorization data and the revision stay stable.
		lock.Lock()
		err = svc.restartXrayFromLocked(true, XrayOriginManual, "", false, 0, nil)
		lock.Unlock()
		if !errors.Is(err, errXrayRecoveryDBUnavailable) || !errors.Is(err, driver.ErrBadConn) ||
			svc.IsXrayRunning() || xrayState.pendingRecovery() == nil {
			t.Fatalf("an incomplete read should defer recovery without starting Xray: %v", err)
		}
		after, err := xrayRecoveryRevision(observer)
		if err == nil && before != after {
			t.Fatalf("database revision changed during the test: %q to %q", before, after)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestXrayRecoveryRetriesAfterTrafficLockTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	for _, outcome := range []string{"read failures then recover", "client revoked", "database restore", "manual stop"} {
		t.Run(outcome, func(t *testing.T) {
			inbound, first := prepareXrayRecoveryTest(t)
			db := database.GetDB()
			var writer *gorm.DB
			defer func() {
				if writer != nil {
					_ = writer.Rollback().Error
				}
			}()
			svc := XrayService{beforeRecoveryCommit: func() {
				writer = db.Begin()
				if writer.Error != nil {
					t.Fatal(writer.Error)
				}
				if err := writer.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
					UpdateColumn("up", gorm.Expr("up + 1")).Error; err != nil {
					t.Fatal(err)
				}
			}}
			err := svc.RestartXrayFrom(true, XrayOriginWatchdog)
			pending := xrayState.pendingRecovery()
			if !errors.Is(err, errXrayRecoveryDBUnavailable) || pending == nil ||
				xrayState.heldBackReason() != xrayRecoveryPendingReason {
				t.Fatalf("lock timeout did not leave a pending recovery: %v", err)
			}
			if err := writer.Commit().Error; err != nil {
				t.Fatal(err)
			}
			writer = nil
			watchdog := &XrayService{}
			switch outcome {
			case "read failures then recover":
				func() {
					remove := injectXrayRecoveryQueryError(t, func(tx *gorm.DB) bool {
						return tx.Statement.Table == "settings" && len(tx.Statement.Vars) > 0 &&
							tx.Statement.Vars[0] == "xrayTemplateConfig"
					})
					defer remove()
					for range 2 {
						err := watchdog.RestartXrayFrom(false, XrayOriginWatchdog)
						if !errors.Is(err, errXrayRecoveryDBUnavailable) || !errors.Is(err, driver.ErrBadConn) ||
							xrayState.pendingRecovery() != pending || watchdog.IsXrayRunning() {
							t.Fatalf("a transient read lost the pending recovery or started a process: %v", err)
						}
					}
				}()
				if err := watchdog.RestartXrayFrom(false, XrayOriginWatchdog); err != nil {
					t.Fatalf("watchdog could not restore the pending configuration: %v", err)
				}
				requireXrayRecovered(t, first)
			case "client revoked":
				if err := db.Model(&model.ClientRecord{}).Where("email = ?", recoveryTestEmail).Update("enable", false).Error; err != nil {
					t.Fatal(err)
				}
				if err := watchdog.RestartXrayFrom(false, XrayOriginWatchdog); err == nil ||
					!strings.Contains(err.Error(), "exited during startup") || watchdog.IsXrayRunning() {
					t.Fatalf("watchdog restored a revoked client instead of retrying the desired config: %v", err)
				}
			case "database restore":
				if err := watchdog.RestartXrayFrom(true, XrayOriginDatabaseRestore); err == nil ||
					!strings.Contains(err.Error(), "exited during startup") || watchdog.IsXrayRunning() {
					t.Fatalf("restore reused the previous recovery candidate: %v", err)
				}
			case "manual stop":
				if err := watchdog.StopXray(); !errors.Is(err, ErrXrayNotRunning) {
					t.Fatal(err)
				}
				if err := watchdog.RestartXrayFrom(false, XrayOriginWatchdog); err != nil || watchdog.IsXrayRunning() {
					t.Fatalf("watchdog restarted Xray after a manual stop: %v", err)
				}
			}
			if xrayState.pendingRecovery() != nil {
				t.Fatal("handled recovery remained pending")
			}
		})
	}
}
