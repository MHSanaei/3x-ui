package service

import (
	"database/sql/driver"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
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
			shortenTimeout(t, &xrayRecoveryLockWait, 500*time.Millisecond)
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

// Uncovered drop generations left by an earlier test make the recovery fence
// treat the config as changed; this test asserts the recovery outcome instead.
func isolateSessionDropGenerations(t *testing.T) {
	t.Helper()
	sessionDropMu.Lock()
	requested, covered := sessionDropRequestedGen.Load(), sessionDropCoveredGen.Load()
	pending := pendingXraySessionDrop.Load()
	sessionDropCoveredGen.Store(requested)
	pendingXraySessionDrop.Store(false)
	sessionDropMu.Unlock()
	t.Cleanup(func() {
		sessionDropMu.Lock()
		sessionDropRequestedGen.Store(requested)
		sessionDropCoveredGen.Store(covered)
		pendingXraySessionDrop.Store(pending)
		sessionDropMu.Unlock()
	})
}

// A recovery that restores a previous config and then cannot publish the TUIC
// relays has two independent problems: the config mismatch and the relay.
func TestRecoveryReportsMismatchAlongsideTuicFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	const mismatchOnly = "candidate failed to start; previous authorized inbounds were restored"

	setup := func(t *testing.T, withTuic bool) *XrayService {
		t.Helper()
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
		isolateSessionDropGenerations(t)
		previousHeldBack := xrayState.snapshotHeldBack()
		wasPending := isNeedXrayReconcile.Swap(false)
		t.Cleanup(func() {
			xrayState.restoreHeldBack(previousHeldBack)
			isNeedXrayReconcile.Store(wasPending)
		})
		xrayState.restoreHeldBack(heldBackState{})
		if withTuic {
			// A configured TUIC inbound yields a managed relay; with no
			// tuic-server running, publishing its readiness fails after startup.
			seedInboundConflict(t, "tuic-relay-inbound", "0.0.0.0", freeLoopbackPort(t), model.TUIC, ``,
				`{"clients":[{"uuid":"11111111-1111-4111-8111-111111111111","password":"p","email":"relay@test"}]}`)
		}
		seedInboundConflict(t, "recovery-kept", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
			`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
		seedInboundConflict(t, "recovery-extra", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
			`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
		return svc
	}
	recoverPrior := func(t *testing.T, svc *XrayService) (*xray.Process, xray.LifecycleEvent, error) {
		t.Helper()
		desired, err := svc.GetXrayConfig()
		if err != nil {
			t.Fatal(err)
		}
		prior := *desired
		prior.InboundConfigs = make([]xray.InboundConfig, 0, len(desired.InboundConfigs)-1)
		for _, inbound := range desired.InboundConfigs {
			if inbound.Tag != "recovery-extra" {
				prior.InboundConfigs = append(prior.InboundConfigs, inbound)
			}
		}
		if len(prior.InboundConfigs) != len(desired.InboundConfigs)-1 || !retainsPriorXrayConfig(desired, &prior) {
			t.Fatal("setup: prior config is not an additive subset of desired")
		}
		var event xray.LifecycleEvent
		recovered, recoveryErr := svc.attemptXrayRecovery(&xrayRecoveryCandidate{
			config: &prior, generation: database.ConnectionGeneration(),
		}, &event)
		return recovered, event, recoveryErr
	}

	t.Run("tuic failure keeps both causes", func(t *testing.T) {
		shortenTimeout(t, &tuicRelayReadinessTimeout, 500*time.Millisecond)
		svc := setup(t, true)
		recovered, event, recoveryErr := recoverPrior(t, svc)
		if recovered == nil || recoveryErr == nil {
			t.Fatalf("recovery with unready TUIC = (%v, %v), want a restored core plus the TUIC error", recovered, recoveryErr)
		}
		want := "candidate failed to start; previous authorized inbounds were restored, but a TUIC relay is not ready"
		if got := xrayState.heldBackReason(); got != want {
			t.Fatalf("held-back reason = %q, want both the mismatch and TUIC facts %q", got, want)
		}
		if event.Event != "apply_failed" || event.Reason != "tuic_relay_unready" {
			t.Fatalf("recovery event = %q/%q, want apply_failed/tuic_relay_unready", event.Event, event.Reason)
		}
	})

	// The TUIC-ok branch keeps its exact single-cause report.
	t.Run("tuic success keeps the existing cause", func(t *testing.T) {
		svc := setup(t, false)
		recovered, event, recoveryErr := recoverPrior(t, svc)
		if recovered == nil || recoveryErr != nil {
			t.Fatalf("recovery without TUIC = (%v, %v), want a restored core and no error", recovered, recoveryErr)
		}
		if got := xrayState.heldBackReason(); got != mismatchOnly {
			t.Fatalf("held-back reason = %q, want the unchanged single cause %q", got, mismatchOnly)
		}
		if event.Event != "restored" || event.Reason != "candidate_start_failed" {
			t.Fatalf("recovery event = %q/%q, want restored/candidate_start_failed", event.Event, event.Reason)
		}
	})
}
