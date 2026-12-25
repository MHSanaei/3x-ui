package pgmaintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

type fakeTimerController struct {
	enabled        bool
	active         bool
	serviceState   string
	stopCalls      int
	startCalls     int
	enableCalls    int
	disableCalls   int
	reloadCalls    int
	failStart      error
	failEnable     error
	failDisable    error
	failDaemonRel  error
	failNextReload bool
}

func (f *fakeTimerController) StopTimer(_ context.Context) (bool, bool, error) {
	f.stopCalls++
	wasEnabled, wasActive := f.enabled, f.active
	f.active = false
	return wasEnabled, wasActive, nil
}

func (f *fakeTimerController) ServiceActiveState(_ context.Context) (string, error) {
	return f.serviceState, nil
}

func (f *fakeTimerController) StartTimer(_ context.Context) error {
	f.startCalls++
	if f.failStart != nil {
		return f.failStart
	}
	f.active = true
	return nil
}

func (f *fakeTimerController) EnableTimer(_ context.Context) error {
	f.enableCalls++
	if f.failEnable != nil {
		return f.failEnable
	}
	f.enabled = true
	return nil
}

func (f *fakeTimerController) DisableAndStopTimer(_ context.Context) error {
	f.disableCalls++
	if f.failDisable != nil {
		return f.failDisable
	}
	f.enabled = false
	f.active = false
	return nil
}

func (f *fakeTimerController) DaemonReload(_ context.Context) error {
	f.reloadCalls++
	if f.failNextReload {
		f.failNextReload = false
		return errors.New("injected daemon-reload failure")
	}
	return f.failDaemonRel
}

func writeTestBundleSources(t *testing.T, version string) (panelBin, serviceSrc, timerSrc string) {
	t.Helper()
	srcDir := t.TempDir()
	panelBin = filepath.Join(srcDir, "x-ui")
	serviceSrc = filepath.Join(srcDir, "3x-ui-pg-maintenance.service")
	timerSrc = filepath.Join(srcDir, "3x-ui-pg-maintenance.timer")
	if err := os.WriteFile(panelBin, []byte("#!/bin/sh\necho runner-"+version+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(serviceSrc, []byte("[Unit]\nDescription=svc-"+version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(timerSrc, []byte("[Unit]\nDescription=timer-"+version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return panelBin, serviceSrc, timerSrc
}

func TestApplySetupContinuousCoordinationAndRollback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux host")
	}
	adminConn, adminDSN, panelDSN, _, _, dataDir := setupDisposableProvisionDB(t, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE", true)
	stateDir := t.TempDir()
	t.Setenv(StateDirEnv, stateDir)

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	// Build a valid dummy executable path so this coordination/rollback test runs on PG16 even without pg_repack installed.
	fakeRepack := filepath.Join(t.TempDir(), "pg_repack")
	if err := os.WriteFile(fakeRepack, []byte("#!/bin/sh\necho 'pg_repack 1.5.3'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	unitDir := filepath.Join(t.TempDir(), "systemd")
	runnerBin := filepath.Join(t.TempDir(), "libexec", "3x-ui-pg-maintenance")
	panelV1, svcV1, timerV1 := writeTestBundleSources(t, "v1")
	panelV2, svcV2, timerV2 := writeTestBundleSources(t, "v2")

	var sysID string
	if err := adminConn.QueryRow(ctx, `SELECT system_identifier::text FROM pg_catalog.pg_control_system()`).Scan(&sysID); err != nil {
		t.Fatal(err)
	}
	session, err := OpenPreflightSession(ctx, panelDSN)
	if err != nil {
		t.Fatalf("OpenPreflightSession: %v", err)
	}
	dbOID, relOID := session.DatabaseOID, session.RelationOID
	session.Close()
	expectedTarget := SetupTargetKey(sysID, dbOID, relOID)

	assertConcurrentOpBlocked := func(t *testing.T, phase string) {
		t.Helper()
		tryCtx, cancelTry := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancelTry()
		other, err := database.AcquirePostgresCoordination(tryCtx, adminDSN, false)
		if err == nil {
			_ = other.Close()
			t.Fatalf("concurrent backup coordination succeeded during %s (lease was not held continuously)", phase)
		}
		if !errors.Is(err, database.ErrBackupCompactionBusy) && !errors.Is(err, database.ErrMaintenanceBusy) {
			t.Fatalf("unexpected error during %s contention check: %v", phase, err)
		}
	}

	makeStageEnroll := func(versionTag string) func(context.Context, database.PostgresCoordinationOwner, string, ApplySetupPlan) (Enrollment, State, error) {
		return func(ctx context.Context, owner database.PostgresCoordinationOwner, _ string, plan ApplySetupPlan) (Enrollment, State, error) {
			// Verify the supervising process's PostgreSQL coordination lease directly via pg_locks.
			s, err := OpenPreflightSession(ctx, panelDSN)
			if err != nil {
				return Enrollment{}, State{}, err
			}
			defer s.Close()
			if err := database.VerifyExclusivePostgresCoordination(ctx, s.conn, owner); err != nil {
				return Enrollment{}, State{}, fmt.Errorf("owner lease not verified in stage enrollment: %w", err)
			}
			assertConcurrentOpBlocked(t, "stage_enrollment")
			e := Enrollment{
				Version:            EnrollmentVersion,
				Database:           s.Config.Database,
				Host:               s.Config.Host,
				Port:               s.Config.Port,
				SystemIdentifier:   sysID,
				DatabaseOID:        s.DatabaseOID,
				RelationOID:        s.RelationOID,
				PgRepackVersion:    "1.5.3",
				PgstattupleVersion: "1.5",
				DataDir:            plan.DataDir,
				EnrolledUTC:        time.Now().UTC(),
			}
			st := newState()
			st.EnrolledTarget = TargetKey(e)
			st.Reason = versionTag
			if existing, err := ReadState(StatePath()); err == nil && existing.EnrolledTarget == st.EnrolledTarget {
				st.LastAttemptLocalDate = existing.LastAttemptLocalDate
				st.LastAttemptUTC = existing.LastAttemptUTC
				st.LastSuccessUTC = existing.LastSuccessUTC
				if existing.Outcome == OutcomeCompletedVerified {
					st.Outcome = existing.Outcome
				}
			}
			return e, st, nil
		}
	}

	// 1. Pre-existing backup/restore blocks ApplySetup before Prepare runs.
	preBackup, err := database.AcquirePostgresCoordination(ctx, adminDSN, false)
	if err != nil {
		t.Fatal(err)
	}
	timer := &fakeTimerController{enabled: false, active: false}
	prepareRan := false
	blockCtx, cancelBlock := context.WithTimeout(ctx, 400*time.Millisecond)
	_, err = ApplySetup(blockCtx, ApplySetupRequest{
		PanelDSN:    panelDSN,
		MaintainDSN: panelDSN,
		Plan:        ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
		Paths:       BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV1, ServiceSrc: svcV1, TimerSrc: timerV1, RunnerUID: -1, RunnerGID: -1},
		Timer:       timer,
		Prepare: func(context.Context, database.PostgresCoordinationOwner, *PreflightSession, *ApplySetupPlan) error {
			prepareRan = true
			return nil
		},
		StageEnrollment: makeStageEnroll("v1"),
	})
	cancelBlock()
	_ = preBackup.Close()
	var se *SetupError
	if !errors.As(err, &se) || se.Reason != "database_operation_active" || prepareRan {
		t.Fatalf("pre-existing backup did not block setup before preparation: err=%v prepareRan=%t", err, prepareRan)
	}

	// 2. First enrollment failure during publication cleans up all staged/published files AND new host lock; retry succeeds.
	_, err = ApplySetup(ctx, ApplySetupRequest{
		PanelDSN:        panelDSN,
		MaintainDSN:     panelDSN,
		Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
		Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV1, ServiceSrc: svcV1, TimerSrc: timerV1, RunnerUID: -1, RunnerGID: -1},
		Timer:           timer,
		StageEnrollment: makeStageEnroll("v1"),
		beforePublishStep: func(step string) error {
			if step == "publish_enrollment" {
				return errors.New("injected first-install failure")
			}
			return nil
		},
	})
	if !errors.As(err, &se) || se.Reason != "bundle_publication_rolled_back" {
		t.Fatalf("first install failure = %v, want bundle_publication_rolled_back", err)
	}
	for _, p := range []string{runnerBin, filepath.Join(stateDir, "runner.env"), StatePath(), EnrollmentPath(), hostLockPath(session.Config.Host, session.Config.Port, session.Config.Database)} {
		if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("failed first install left %s behind: %v", p, statErr)
		}
	}

	// 3. Clean v1 install verifies continuous lease across Prepare, Provision, StageEnrollment, and Publication.
	timer = &fakeTimerController{enabled: true, active: true}
	var phasesSeen []string
	resV1, err := ApplySetup(ctx, ApplySetupRequest{
		PanelDSN:    panelDSN,
		MaintainDSN: panelDSN,
		Plan:        ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
		Paths:       BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV1, ServiceSrc: svcV1, TimerSrc: timerV1, RunnerUID: -1, RunnerGID: -1},
		Timer:       timer,
		Prepare: func(ctx context.Context, owner database.PostgresCoordinationOwner, s *PreflightSession, _ *ApplySetupPlan) error {
			phasesSeen = append(phasesSeen, "prepare")
			if err := database.VerifyExclusivePostgresCoordination(ctx, s.conn, owner); err != nil {
				return err
			}
			assertConcurrentOpBlocked(t, "prepare")
			return nil
		},
		Provision: func(ctx context.Context, owner database.PostgresCoordinationOwner, s *PreflightSession, _ *ApplySetupPlan) (AdminInspectResult, error) {
			phasesSeen = append(phasesSeen, "provision")
			if err := database.VerifyExclusivePostgresCoordination(ctx, s.conn, owner); err != nil {
				return AdminInspectResult{}, err
			}
			assertConcurrentOpBlocked(t, "provision")
			return AdminInspectResult{DataDir: dataDir, SystemIdentifier: sysID}, nil
		},
		StageEnrollment: makeStageEnroll("v1"),
		beforePublishStep: func(step string) error {
			if step == "publish_enrollment" {
				phasesSeen = append(phasesSeen, "publish")
				assertConcurrentOpBlocked(t, "publish")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("clean v1 ApplySetup: %v", err)
	}
	if strings.Join(phasesSeen, ",") != "prepare,provision,publish" {
		t.Fatalf("unexpected phases executed: %v", phasesSeen)
	}

	// Locks must be released once ApplySetup returns so the timer/backups can proceed immediately.
	postCoord, err := database.AcquirePostgresCoordination(ctx, adminDSN, false)
	if err != nil {
		t.Fatalf("coordination was not released after ApplySetup: %v", err)
	}
	_ = postCoord.Close()

	// Record stable host lock inode and seed cooldown history into state.json.
	lockPath := hostLockPath(resV1.Enrollment.Host, resV1.Enrollment.Port, resV1.Enrollment.Database)
	lockInfoBefore, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatalf("missing host lock after v1 install: %v", err)
	}
	cooldownTime := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	seededState := resV1.State
	seededState.Outcome = OutcomeCompletedVerified
	seededState.LastAttemptLocalDate = "2026-12-23"
	seededState.LastAttemptUTC = cooldownTime
	seededState.LastSuccessUTC = cooldownTime
	seededState.LastObservedUTC = time.Now().UTC().Truncate(time.Second)
	if err := WriteState(StatePath(), seededState); err != nil {
		t.Fatal(err)
	}

	// 4. Active runner service must block repeat setup without touching bundle or losing active timer.
	activeTimer := &fakeTimerController{enabled: true, active: true, serviceState: "active"}
	_, err = ApplySetup(ctx, ApplySetupRequest{
		PanelDSN:        panelDSN,
		MaintainDSN:     panelDSN,
		Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
		Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2, RunnerUID: -1, RunnerGID: -1},
		Timer:           activeTimer,
		StageEnrollment: makeStageEnroll("v2"),
	})
	if !errors.As(err, &se) || se.Reason != "maintenance_active" || !activeTimer.active {
		t.Fatalf("active service refusal = %v, timer.active=%t", err, activeTimer.active)
	}

	t.Run("active_service_with_inherited_publication_guard", func(t *testing.T) {
		retryStateDir := t.TempDir()
		marker := filepath.Join(retryStateDir, SetupPublicationMarker)
		const interrupted = "interrupted publication\n"
		if err := os.WriteFile(marker, []byte(interrupted), 0o600); err != nil {
			t.Fatal(err)
		}
		timer := &fakeTimerController{enabled: true, active: true, serviceState: "active"}
		_, err := ApplySetup(ctx, ApplySetupRequest{
			PanelDSN:    panelDSN,
			MaintainDSN: panelDSN,
			Paths: BundlePaths{
				StateDir: retryStateDir, RunnerBin: runnerBin, UnitDir: unitDir,
				PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2,
			},
			Timer: timer,
		})
		if !errors.Is(err, ErrMaintenanceActive) {
			t.Fatalf("early service-state failure = %v, want ErrMaintenanceActive", err)
		}
		if timer.enabled || timer.active || timer.startCalls != 0 || timer.enableCalls != 0 || timer.disableCalls != 1 {
			t.Fatalf("early failure did not keep the timer disabled: %+v", timer)
		}
		if got, err := os.ReadFile(marker); err != nil || string(got) != interrupted {
			t.Fatalf("inherited publication marker changed: %q, %v", got, err)
		}
	})

	// 5. Injected failure before EVERY publication step (including final lease check) must roll back v2 to coherent v1,
	// clear the publication guard, preserve inode & cooldown, and restore prior enabled+active timer state.
	publishSteps := []string{
		"publish_runner", "publish_env", "publish_service", "publish_timer",
		"publish_state", "publish_enrollment", "daemon_reload", "final_lease_check",
	}
	for _, failStep := range publishSteps {
		t.Run("rollback_before_"+failStep, func(t *testing.T) {
			rbTimer := &fakeTimerController{enabled: true, active: true}
			_, err := ApplySetup(ctx, ApplySetupRequest{
				PanelDSN:        panelDSN,
				MaintainDSN:     panelDSN,
				Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
				Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2, RunnerUID: -1, RunnerGID: -1},
				Timer:           rbTimer,
				StageEnrollment: makeStageEnroll("v2"),
				beforePublishStep: func(step string) error {
					if step == failStep {
						return errors.New("injected failure at " + step)
					}
					return nil
				},
			})
			if !errors.As(err, &se) || se.Reason != "bundle_publication_rolled_back" {
				t.Fatalf("step %s err = %v, want bundle_publication_rolled_back", failStep, err)
			}
			if !rbTimer.enabled || !rbTimer.active || SetupPublicationIncomplete() {
				t.Fatalf("step %s did not restore timer/clear guard: enabled=%t active=%t guard=%t", failStep, rbTimer.enabled, rbTimer.active, SetupPublicationIncomplete())
			}
			runnerBytes, err := os.ReadFile(runnerBin)
			if err != nil || !strings.Contains(string(runnerBytes), "runner-v1") {
				t.Fatalf("step %s did not restore runner v1: %q, %v", failStep, string(runnerBytes), err)
			}
			svcBytes, err := os.ReadFile(filepath.Join(unitDir, "3x-ui-pg-maintenance.service"))
			if err != nil || !strings.Contains(string(svcBytes), "svc-v1") {
				t.Fatalf("step %s did not restore service v1: %q, %v", failStep, string(svcBytes), err)
			}
			restoredState, err := ReadState(StatePath())
			if err != nil || restoredState.Outcome != OutcomeCompletedVerified || !restoredState.LastSuccessUTC.Equal(cooldownTime) || restoredState.LastAttemptLocalDate != "2026-12-23" {
				t.Fatalf("step %s lost cooldown state: %+v, %v", failStep, restoredState, err)
			}
			lockInfoAfter, err := os.Lstat(lockPath)
			if err != nil || !os.SameFile(lockInfoBefore, lockInfoAfter) {
				t.Fatalf("step %s altered host lock inode: err=%v", failStep, err)
			}
		})
	}

	// 5b. Pre-publication error must report timer restart failure truthfully instead of swallowing it.
	t.Run("pre_publication_error_reports_timer_restart_failure", func(t *testing.T) {
		badTimer := &fakeTimerController{enabled: true, active: true, failStart: errors.New("injected start error")}
		_, err := ApplySetup(ctx, ApplySetupRequest{
			PanelDSN:    panelDSN,
			MaintainDSN: panelDSN,
			Plan:        ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
			Paths:       BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2, RunnerUID: -1, RunnerGID: -1},
			Timer:       badTimer,
			Prepare: func(context.Context, database.PostgresCoordinationOwner, *PreflightSession, *ApplySetupPlan) error {
				return errors.New("injected prepare failure")
			},
			StageEnrollment: makeStageEnroll("v2"),
		})
		if err == nil || !strings.Contains(err.Error(), "injected prepare failure") || !strings.Contains(err.Error(), "injected start error") {
			t.Fatalf("pre-publication error dropped timer restart failure: %v", err)
		}
	})

	// 6. Rollback failure on runner, env, and state must RETAIN actual old backup bytes, keep publication guard,
	// fail closed across reboot, and report timer disable failures truthfully without leaking DSNs.
	for _, tc := range []struct {
		step         string
		backupDir    string
		backupGlob   string
		wantContains string
		wantMode     os.FileMode
	}{
		{step: "publish_runner", backupDir: filepath.Dir(runnerBin), backupGlob: ".3x-ui-pg-maintenance.bak.*", wantContains: "runner-v1", wantMode: 0o755},
		{step: "publish_env", backupDir: stateDir, backupGlob: ".runner.env.bak.*", wantContains: "XUI_PG_MAINTENANCE_DATA_DIR=", wantMode: 0o640},
		{step: "publish_state", backupDir: stateDir, backupGlob: ".state.json.bak.*", wantContains: `"completed_verified"`, wantMode: 0o640},
	} {
		t.Run("incomplete_rollback_retains_backup_"+tc.step, func(t *testing.T) {
			_, cleanErr := ApplySetup(ctx, ApplySetupRequest{
				PanelDSN:        panelDSN,
				MaintainDSN:     panelDSN,
				Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
				Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV1, ServiceSrc: svcV1, TimerSrc: timerV1, RunnerUID: -1, RunnerGID: -1},
				Timer:           &fakeTimerController{},
				StageEnrollment: makeStageEnroll("v1"),
			})
			if cleanErr != nil {
				t.Fatalf("reset v1: %v", cleanErr)
			}
			if err := WriteState(StatePath(), seededState); err != nil {
				t.Fatal(err)
			}

			failClosedTimer := &fakeTimerController{enabled: true, active: true}
			_, err := ApplySetup(ctx, ApplySetupRequest{
				PanelDSN:        panelDSN,
				MaintainDSN:     panelDSN,
				Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
				Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2, RunnerUID: -1, RunnerGID: -1},
				Timer:           failClosedTimer,
				StageEnrollment: makeStageEnroll("v2"),
				beforePublishStep: func(step string) error {
					if step == "publish_enrollment" {
						return errors.New("injected publish error")
					}
					return nil
				},
				beforeRollbackStep: func(step string) error {
					if step == tc.step {
						return errors.New("injected rollback error on " + tc.step)
					}
					return nil
				},
			})
			if !errors.As(err, &se) || se.Reason != "bundle_publication_failed_closed" {
				t.Fatalf("incomplete rollback err = %v, want bundle_publication_failed_closed", err)
			}
			if failClosedTimer.enabled || failClosedTimer.active || failClosedTimer.disableCalls == 0 {
				t.Fatalf("incomplete rollback did not fail closed across reboot: %+v", failClosedTimer)
			}
			if !SetupPublicationIncomplete() {
				t.Fatal("incomplete rollback removed publication.in_progress guard")
			}
			if st, runErr := NewRunner().Run(ctx); runErr == nil || st.Reason != "setup_publication_incomplete" {
				t.Fatalf("runner ran despite incomplete publication: state=%+v err=%v", st, runErr)
			}
			matches, globErr := filepath.Glob(filepath.Join(tc.backupDir, tc.backupGlob))
			if globErr != nil || len(matches) == 0 {
				t.Fatalf("backup file for %s was deleted instead of retained (glob=%s, err=%v)", tc.step, tc.backupGlob, globErr)
			}
			bakPath := matches[len(matches)-1]
			bakInfo, statErr := os.Stat(bakPath)
			if statErr != nil || bakInfo.Mode().Perm() != tc.wantMode {
				t.Fatalf("retained backup %s mode = %v, want %v (err=%v)", bakPath, bakInfo.Mode().Perm(), tc.wantMode, statErr)
			}
			bakBytes, readErr := os.ReadFile(bakPath)
			if readErr != nil || !strings.Contains(string(bakBytes), tc.wantContains) {
				t.Fatalf("retained backup %s missing expected prior bytes: %v", bakPath, readErr)
			}
			if strings.Contains(err.Error(), "Provision-Secret-Password") {
				t.Fatalf("fail-closed guidance leaked secret: %v", err)
			}
			for _, m := range matches {
				_ = os.Remove(m)
			}
			if lockInfoAfter, err := os.Lstat(lockPath); err != nil || !os.SameFile(lockInfoBefore, lockInfoAfter) {
				t.Fatalf("fail-closed rollback altered host lock inode: %v", err)
			}
		})
	}

	// 6b. If DisableAndStopTimer itself fails during fail-closed handling, report truthfully and never claim disabled.
	t.Run("incomplete_rollback_reports_disable_failure_truthfully", func(t *testing.T) {
		if _, cleanErr := ApplySetup(ctx, ApplySetupRequest{
			PanelDSN:        panelDSN,
			MaintainDSN:     panelDSN,
			Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
			Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV1, ServiceSrc: svcV1, TimerSrc: timerV1, RunnerUID: -1, RunnerGID: -1},
			Timer:           &fakeTimerController{},
			StageEnrollment: makeStageEnroll("v1"),
		}); cleanErr != nil {
			t.Fatalf("reset v1: %v", cleanErr)
		}
		if err := WriteState(StatePath(), seededState); err != nil {
			t.Fatal(err)
		}
		disableFailTimer := &fakeTimerController{enabled: false, active: true, failDisable: errors.New("systemctl disable failed")}
		_, err := ApplySetup(ctx, ApplySetupRequest{
			PanelDSN:        panelDSN,
			MaintainDSN:     panelDSN,
			Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
			Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2, RunnerUID: -1, RunnerGID: -1},
			Timer:           disableFailTimer,
			StageEnrollment: makeStageEnroll("v2"),
			beforePublishStep: func(step string) error {
				if step == "publish_enrollment" {
					return errors.New("injected publish error")
				}
				return nil
			},
			beforeRollbackStep: func(step string) error {
				if step == "publish_runner" {
					return errors.New("injected rollback error")
				}
				return nil
			},
		})
		if !errors.As(err, &se) || se.Reason != "bundle_publication_failed_closed" {
			t.Fatalf("err = %v, want bundle_publication_failed_closed", err)
		}
		if !strings.Contains(se.Guidance, "failed to verify") || !errors.Is(err, disableFailTimer.failDisable) {
			t.Fatalf("guidance falsely claimed timer disabled or dropped disableErr: guidance=%q err=%v", se.Guidance, err)
		}
		if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(runnerBin), ".3x-ui-pg-maintenance.bak.*")); len(matches) > 0 {
			for _, m := range matches {
				_ = os.Remove(m)
			}
		}
	})

	// 6c. Marker unlink succeeded but directory sync failed: re-establish guard durably before rollback,
	// or if re-establishment also fails, fail closed truthfully without claiming the guard exists.
	t.Run("marker_unlink_sync_failure_reestablishes_or_reports_truthfully", func(t *testing.T) {
		// Reset cleanly to v1 first.
		_, cleanErr := ApplySetup(ctx, ApplySetupRequest{
			PanelDSN:        panelDSN,
			MaintainDSN:     panelDSN,
			Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
			Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV1, ServiceSrc: svcV1, TimerSrc: timerV1, RunnerUID: -1, RunnerGID: -1},
			Timer:           &fakeTimerController{},
			StageEnrollment: makeStageEnroll("v1"),
		})
		if cleanErr != nil {
			t.Fatalf("reset v1: %v", cleanErr)
		}
		if err := WriteState(StatePath(), seededState); err != nil {
			t.Fatal(err)
		}

		syncFailErr := errors.New("injected stateDir sync EIO")
		// Case A: StateDir sync fails persistently after marker unlink -> re-establish fails -> fail closed truthfully.
		persistentTimer := &fakeTimerController{enabled: true, active: true}
		seenFinalLease := false
		_, err := ApplySetup(ctx, ApplySetupRequest{
			PanelDSN:        panelDSN,
			MaintainDSN:     panelDSN,
			Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
			Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2, RunnerUID: -1, RunnerGID: -1},
			Timer:           persistentTimer,
			StageEnrollment: makeStageEnroll("v2"),
			beforePublishStep: func(step string) error {
				if step == "final_lease_check" {
					seenFinalLease = true
				}
				return nil
			},
			syncDirFn: func(dir string) error {
				if seenFinalLease && dir == stateDir {
					return syncFailErr
				}
				return syncDir(dir)
			},
		})
		if !errors.As(err, &se) || se.Reason != "bundle_publication_failed_closed" {
			t.Fatalf("persistent marker sync failure err = %v, want bundle_publication_failed_closed", err)
		}
		if !errors.Is(err, syncFailErr) || !strings.Contains(se.Guidance, "could not be durably preserved") {
			t.Fatalf("guidance must truthfully report missing guard and sync error: guidance=%q err=%v", se.Guidance, err)
		}
		if persistentTimer.enabled || persistentTimer.active {
			t.Fatalf("timer not disabled on guard re-establish failure: %+v", persistentTimer)
		}
		// Clean up retained backups from Case A before Case B.
		for _, pat := range []string{
			filepath.Join(filepath.Dir(runnerBin), ".3x-ui-pg-maintenance.bak.*"),
			filepath.Join(stateDir, ".*.bak.*"),
			filepath.Join(unitDir, ".*.bak.*"),
		} {
			if matches, _ := filepath.Glob(pat); len(matches) > 0 {
				for _, m := range matches {
					_ = os.Remove(m)
				}
			}
		}

		// Case B: StateDir sync fails once right after marker unlink, then succeeds when re-establishing guard.
		_, cleanErr = ApplySetup(ctx, ApplySetupRequest{
			PanelDSN:        panelDSN,
			MaintainDSN:     panelDSN,
			Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
			Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV1, ServiceSrc: svcV1, TimerSrc: timerV1, RunnerUID: -1, RunnerGID: -1},
			Timer:           &fakeTimerController{},
			StageEnrollment: makeStageEnroll("v1"),
		})
		if cleanErr != nil {
			t.Fatalf("reset v1 for case B: %v", cleanErr)
		}
		if err := WriteState(StatePath(), seededState); err != nil {
			t.Fatal(err)
		}
		oneShotTimer := &fakeTimerController{enabled: true, active: true}
		seenFinalLease = false
		failedOnce := false
		_, err = ApplySetup(ctx, ApplySetupRequest{
			PanelDSN:        panelDSN,
			MaintainDSN:     panelDSN,
			Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
			Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2, RunnerUID: -1, RunnerGID: -1},
			Timer:           oneShotTimer,
			StageEnrollment: makeStageEnroll("v2"),
			beforePublishStep: func(step string) error {
				if step == "final_lease_check" {
					seenFinalLease = true
				}
				return nil
			},
			syncDirFn: func(dir string) error {
				if seenFinalLease && !failedOnce && dir == stateDir {
					failedOnce = true
					return syncFailErr
				}
				return syncDir(dir)
			},
		})
		if !errors.As(err, &se) || se.Reason != "bundle_publication_rolled_back" {
			t.Fatalf("one-shot marker sync failure err = %v, want bundle_publication_rolled_back", err)
		}
		if !oneShotTimer.enabled || !oneShotTimer.active || SetupPublicationIncomplete() {
			t.Fatalf("clean rollback after guard re-establish did not restore coherent state: timer=%+v guard=%t", oneShotTimer, SetupPublicationIncomplete())
		}
		if runnerBytes, err := os.ReadFile(runnerBin); err != nil || !strings.Contains(string(runnerBytes), "runner-v1") {
			t.Fatalf("rollback did not restore v1 runner: %q, %v", string(runnerBytes), err)
		}
	})

	// 7. Subsequent retry succeeds cleanly, publishes v2, and keeps the exact same host lock inode and cooldown history.
	retryTimer := &fakeTimerController{enabled: false, active: false}
	resV2, err := ApplySetup(ctx, ApplySetupRequest{
		PanelDSN:        panelDSN,
		MaintainDSN:     panelDSN,
		ExpectedTarget:  expectedTarget,
		Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
		Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2, RunnerUID: -1, RunnerGID: -1},
		Timer:           retryTimer,
		StageEnrollment: makeStageEnroll("v2"),
	})
	if err != nil {
		t.Fatalf("retry ApplySetup after fail-closed: %v", err)
	}
	if resV2.State.Outcome != OutcomeCompletedVerified || !resV2.State.LastSuccessUTC.Equal(cooldownTime) {
		t.Fatalf("retry lost cooldown history: %+v", resV2.State)
	}
	if runnerBytes, err := os.ReadFile(runnerBin); err != nil || !strings.Contains(string(runnerBytes), "runner-v2") {
		t.Fatalf("retry did not publish runner v2: %q, %v", string(runnerBytes), err)
	}
	if lockInfoFinal, err := os.Lstat(lockPath); err != nil || !os.SameFile(lockInfoBefore, lockInfoFinal) {
		t.Fatalf("retry changed host lock inode: %v", err)
	}

	// 8. Context cancellation (interrupt) mid-publication rolls back cleanly using a fresh non-cancelled context.
	t.Run("interrupt_mid_publication_rolls_back", func(t *testing.T) {
		intCtx, cancelInt := context.WithCancel(ctx)
		intTimer := &fakeTimerController{enabled: true, active: true}
		_, err := ApplySetup(intCtx, ApplySetupRequest{
			PanelDSN:        panelDSN,
			MaintainDSN:     panelDSN,
			Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
			Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV1, ServiceSrc: svcV1, TimerSrc: timerV1, RunnerUID: -1, RunnerGID: -1},
			Timer:           intTimer,
			StageEnrollment: makeStageEnroll("v1-interrupted"),
			beforePublishStep: func(step string) error {
				if step == "publish_state" {
					cancelInt()
					return intCtx.Err()
				}
				return nil
			},
		})
		cancelInt()
		if !errors.As(err, &se) || se.Reason != "bundle_publication_rolled_back" {
			t.Fatalf("interrupted publication err = %v, want bundle_publication_rolled_back", err)
		}
		if !intTimer.active {
			t.Fatal("interrupted publication did not restore prior active timer")
		}
		if runnerBytes, err := os.ReadFile(runnerBin); err != nil || !strings.Contains(string(runnerBytes), "runner-v2") {
			t.Fatalf("interrupted publication did not restore v2 runner: %q, %v", string(runnerBytes), err)
		}
		if lockInfoAfter, err := os.Lstat(lockPath); err != nil || !os.SameFile(lockInfoBefore, lockInfoAfter) {
			t.Fatalf("interrupted publication altered host lock inode: %v", err)
		}
	})

	// 9. First enrollment over an already-existing host lock inode must never unlink that inode on failure.
	t.Run("first_enrollment_preserves_preexisting_host_lock_inode_on_failure", func(t *testing.T) {
		freshStateDir := t.TempDir()
		t.Setenv(StateDirEnv, freshStateDir)
		preLockPath := hostLockPath(resV1.Enrollment.Host, resV1.Enrollment.Port, resV1.Enrollment.Database)
		if err := os.WriteFile(preLockPath, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		preLockInfo, err := os.Lstat(preLockPath)
		if err != nil {
			t.Fatal(err)
		}
		freshUnitDir := filepath.Join(t.TempDir(), "systemd")
		freshRunner := filepath.Join(t.TempDir(), "libexec", "3x-ui-pg-maintenance")
		_, err = ApplySetup(ctx, ApplySetupRequest{
			PanelDSN:        panelDSN,
			MaintainDSN:     panelDSN,
			Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
			Paths:           BundlePaths{StateDir: freshStateDir, RunnerBin: freshRunner, UnitDir: freshUnitDir, PanelBin: panelV1, ServiceSrc: svcV1, TimerSrc: timerV1, RunnerUID: -1, RunnerGID: -1},
			Timer:           &fakeTimerController{},
			StageEnrollment: makeStageEnroll("fresh-fail"),
			beforePublishStep: func(step string) error {
				if step == "publish_enrollment" {
					return errors.New("injected failure")
				}
				return nil
			},
		})
		if err == nil {
			t.Fatal("expected injected failure")
		}
		afterInfo, err := os.Lstat(preLockPath)
		if err != nil || !os.SameFile(preLockInfo, afterInfo) {
			t.Fatalf("failed enrollment unlinked or replaced pre-existing host lock inode: err=%v", err)
		}
	})
}

type fileTimerState struct {
	Enabled bool `json:"enabled"`
	Active  bool `json:"active"`
}

type fileTimerController struct {
	path string
}

func (c fileTimerController) read() fileTimerState {
	var st fileTimerState
	if data, err := os.ReadFile(c.path); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func (c fileTimerController) write(st fileTimerState) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return os.WriteFile(c.path, data, 0o600)
}

func (c fileTimerController) StopTimer(_ context.Context) (bool, bool, error) {
	st := c.read()
	wasEnabled, wasActive := st.Enabled, st.Active
	st.Active = false
	return wasEnabled, wasActive, c.write(st)
}

func (c fileTimerController) ServiceActiveState(_ context.Context) (string, error) { return "", nil }

func (c fileTimerController) StartTimer(_ context.Context) error {
	st := c.read()
	st.Active = true
	return c.write(st)
}

func (c fileTimerController) EnableTimer(_ context.Context) error {
	st := c.read()
	st.Enabled = true
	return c.write(st)
}

func (c fileTimerController) DisableAndStopTimer(_ context.Context) error {
	return c.write(fileTimerState{Enabled: false, Active: false})
}

func (c fileTimerController) DaemonReload(_ context.Context) error { return nil }

func TestApplySetupCrashHelper(t *testing.T) {
	if os.Getenv("XUI_TEST_APPLY_CRASH_HELPER") != "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	panelDSN := os.Getenv("XUI_TEST_CRASH_DSN")
	dataDir := os.Getenv("XUI_TEST_CRASH_DATADIR")
	fakeRepack := os.Getenv("XUI_TEST_CRASH_REPACK")
	sysID := os.Getenv("XUI_TEST_CRASH_SYSID")
	stateDir := os.Getenv(StateDirEnv)
	runnerBin := os.Getenv("XUI_TEST_CRASH_RUNNER")
	unitDir := os.Getenv("XUI_TEST_CRASH_UNITDIR")
	panelBin := os.Getenv("XUI_TEST_CRASH_PANELBIN")
	svcSrc := os.Getenv("XUI_TEST_CRASH_SVCSRC")
	timerSrc := os.Getenv("XUI_TEST_CRASH_TIMERSRC")
	timerFile := os.Getenv("XUI_TEST_CRASH_TIMERFILE")
	readyFile := os.Getenv("XUI_TEST_CRASH_READYFILE")

	_, err := ApplySetup(ctx, ApplySetupRequest{
		PanelDSN:    panelDSN,
		MaintainDSN: panelDSN,
		Plan:        ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
		Paths:       BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelBin, ServiceSrc: svcSrc, TimerSrc: timerSrc, RunnerUID: -1, RunnerGID: -1},
		Timer:       fileTimerController{path: timerFile},
		StageEnrollment: func(ctx context.Context, owner database.PostgresCoordinationOwner, _ string, plan ApplySetupPlan) (Enrollment, State, error) {
			s, err := OpenPreflightSession(ctx, panelDSN)
			if err != nil {
				return Enrollment{}, State{}, err
			}
			defer s.Close()
			if err := database.VerifyExclusivePostgresCoordination(ctx, s.conn, owner); err != nil {
				return Enrollment{}, State{}, err
			}
			e := Enrollment{
				Version: EnrollmentVersion, Database: s.Config.Database, Host: s.Config.Host, Port: s.Config.Port,
				SystemIdentifier: sysID, DatabaseOID: s.DatabaseOID, RelationOID: s.RelationOID,
				PgRepackVersion: "1.5.3", PgstattupleVersion: "1.5", DataDir: plan.DataDir, EnrolledUTC: time.Now().UTC(),
			}
			st := newState()
			st.EnrolledTarget = TargetKey(e)
			if existing, err := ReadState(StatePath()); err == nil && existing.EnrolledTarget == st.EnrolledTarget {
				st.LastAttemptLocalDate = existing.LastAttemptLocalDate
				st.LastAttemptUTC = existing.LastAttemptUTC
				st.LastSuccessUTC = existing.LastSuccessUTC
				if existing.Outcome == OutcomeCompletedVerified {
					st.Outcome = existing.Outcome
				}
			}
			return e, st, nil
		},
		beforePublishStep: func(step string) error {
			if step == "publish_enrollment" {
				if err := os.WriteFile(readyFile, []byte("ready\n"), 0o600); err != nil {
					return err
				}
				time.Sleep(30 * time.Second)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("crash helper unexpectedly exited before kill: %v", err)
	}
}

func TestApplySetupAbruptKillFailClosed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux host")
	}
	adminConn, _, panelDSN, _, _, dataDir := setupDisposableProvisionDB(t, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE", true)
	stateDir := t.TempDir()
	t.Setenv(StateDirEnv, stateDir)

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	var sysID string
	if err := adminConn.QueryRow(ctx, `SELECT system_identifier::text FROM pg_catalog.pg_control_system()`).Scan(&sysID); err != nil {
		t.Fatal(err)
	}
	fakeRepack := filepath.Join(t.TempDir(), "pg_repack")
	if err := os.WriteFile(fakeRepack, []byte("#!/bin/sh\necho 'pg_repack 1.5.3'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	unitDir := filepath.Join(t.TempDir(), "systemd")
	runnerBin := filepath.Join(t.TempDir(), "libexec", "3x-ui-pg-maintenance")
	panelV1, svcV1, timerV1 := writeTestBundleSources(t, "v1")
	panelV2, svcV2, timerV2 := writeTestBundleSources(t, "v2")
	timerFile := filepath.Join(t.TempDir(), "timer-state.json")
	timerCtrl := fileTimerController{path: timerFile}
	if err := timerCtrl.write(fileTimerState{Enabled: true, Active: true}); err != nil {
		t.Fatal(err)
	}

	stageEnroll := func(ctx context.Context, owner database.PostgresCoordinationOwner, _ string, plan ApplySetupPlan) (Enrollment, State, error) {
		s, err := OpenPreflightSession(ctx, panelDSN)
		if err != nil {
			return Enrollment{}, State{}, err
		}
		defer s.Close()
		if err := database.VerifyExclusivePostgresCoordination(ctx, s.conn, owner); err != nil {
			return Enrollment{}, State{}, err
		}
		e := Enrollment{
			Version: EnrollmentVersion, Database: s.Config.Database, Host: s.Config.Host, Port: s.Config.Port,
			SystemIdentifier: sysID, DatabaseOID: s.DatabaseOID, RelationOID: s.RelationOID,
			PgRepackVersion: "1.5.3", PgstattupleVersion: "1.5", DataDir: plan.DataDir, EnrolledUTC: time.Now().UTC(),
		}
		st := newState()
		st.EnrolledTarget = TargetKey(e)
		if existing, err := ReadState(StatePath()); err == nil && existing.EnrolledTarget == st.EnrolledTarget {
			st.LastAttemptLocalDate = existing.LastAttemptLocalDate
			st.LastAttemptUTC = existing.LastAttemptUTC
			st.LastSuccessUTC = existing.LastSuccessUTC
			if existing.Outcome == OutcomeCompletedVerified {
				st.Outcome = existing.Outcome
			}
		}
		return e, st, nil
	}

	// Seed coherent v1 bundle with verified cooldown history and enabled+active timer.
	resV1, err := ApplySetup(ctx, ApplySetupRequest{
		PanelDSN:        panelDSN,
		MaintainDSN:     panelDSN,
		Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
		Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV1, ServiceSrc: svcV1, TimerSrc: timerV1, RunnerUID: -1, RunnerGID: -1},
		Timer:           timerCtrl,
		StageEnrollment: stageEnroll,
	})
	if err != nil {
		t.Fatalf("seed v1: %v", err)
	}
	cooldownTime := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	seeded := resV1.State
	seeded.Outcome = OutcomeCompletedVerified
	seeded.LastAttemptLocalDate = "2026-12-23"
	seeded.LastAttemptUTC = cooldownTime
	seeded.LastSuccessUTC = cooldownTime
	seeded.LastObservedUTC = time.Now().UTC().Truncate(time.Second)
	if err := WriteState(StatePath(), seeded); err != nil {
		t.Fatal(err)
	}
	lockPath := hostLockPath(resV1.Enrollment.Host, resV1.Enrollment.Port, resV1.Enrollment.Database)
	lockInfoBefore, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatal(err)
	}

	// Spawn a real subprocess that pauses mid-publication, then abruptly SIGKILL it.
	readyFile := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestApplySetupCrashHelper$")
	cmd.Env = append(os.Environ(),
		"XUI_TEST_APPLY_CRASH_HELPER=1",
		"XUI_TEST_CRASH_DSN="+panelDSN,
		"XUI_TEST_CRASH_DATADIR="+dataDir,
		"XUI_TEST_CRASH_REPACK="+fakeRepack,
		"XUI_TEST_CRASH_SYSID="+sysID,
		StateDirEnv+"="+stateDir,
		"XUI_TEST_CRASH_RUNNER="+runnerBin,
		"XUI_TEST_CRASH_UNITDIR="+unitDir,
		"XUI_TEST_CRASH_PANELBIN="+panelV2,
		"XUI_TEST_CRASH_SVCSRC="+svcV2,
		"XUI_TEST_CRASH_TIMERSRC="+timerV2,
		"XUI_TEST_CRASH_TIMERFILE="+timerFile,
		"XUI_TEST_CRASH_READYFILE="+readyFile,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start crash helper: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatal("crash helper did not reach publication boundary in time")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL crash helper: %v", err)
	}
	_ = cmd.Wait()

	// After abrupt SIGKILL: timer is durably disabled+stopped across reboot, publication guard exists,
	// runner and activation refuse execution, and backups/cooldown/lock inode survive intact.
	afterKillTimer := timerCtrl.read()
	if afterKillTimer.Enabled || afterKillTimer.Active {
		t.Fatalf("timer remained enabled/active across abrupt kill: %+v", afterKillTimer)
	}
	if !SetupPublicationIncomplete() {
		t.Fatal("publication.in_progress marker missing after abrupt kill")
	}
	if st, runErr := NewRunner().Run(ctx); runErr == nil || st.Reason != "setup_publication_incomplete" {
		t.Fatalf("runner executed after abrupt kill: state=%+v err=%v", st, runErr)
	}
	if err := WithVerifiedEnrollment(ctx, panelDSN, "", func() error { return nil }); err == nil || !strings.Contains(err.Error(), "publication is incomplete") {
		t.Fatalf("activation accepted incomplete publication: %v", err)
	}
	envPath := filepath.Join(t.TempDir(), "x-ui")
	if err := os.WriteFile(envPath, []byte("XUI_DB_TYPE=postgres\nXUI_DB_DSN="+panelDSN+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hostSt := InspectHostStatus(ctx, envPath)
	if hostSt.PreflightOK || hostSt.PreflightReason != "setup_publication_incomplete" || hostSt.EnrollmentHealthy || hostSt.PanelStatus == StatusReady {
		t.Fatalf("status did not report incomplete publication: %+v", hostSt)
	}
	runnerBaks, _ := filepath.Glob(filepath.Join(filepath.Dir(runnerBin), ".3x-ui-pg-maintenance.bak.*"))
	if len(runnerBaks) == 0 {
		t.Fatal("v1 runner backup missing after abrupt kill")
	}
	if bakBytes, err := os.ReadFile(runnerBaks[0]); err != nil || !strings.Contains(string(bakBytes), "runner-v1") {
		t.Fatalf("retained runner backup corrupted: %q, %v", string(bakBytes), err)
	}
	if lockInfoAfter, err := os.Lstat(lockPath); err != nil || !os.SameFile(lockInfoBefore, lockInfoAfter) {
		t.Fatalf("abrupt kill altered host lock inode: %v", err)
	}
	origBakPath := runnerBaks[0]

	// A FAILED retry over the inherited incomplete installation must NEVER clear publication.in_progress
	// or restore a timer even when that retry's own rollback succeeds cleanly.
	var se *SetupError
	_, retryFailErr := ApplySetup(ctx, ApplySetupRequest{
		PanelDSN:        panelDSN,
		MaintainDSN:     panelDSN,
		Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
		Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2, RunnerUID: -1, RunnerGID: -1},
		Timer:           timerCtrl,
		StageEnrollment: stageEnroll,
		beforePublishStep: func(step string) error {
			if step == "publish_enrollment" {
				return errors.New("injected second retry failure")
			}
			return nil
		},
	})
	if !errors.As(retryFailErr, &se) || se.Reason != "bundle_publication_failed_closed" {
		t.Fatalf("failed retry over inherited guard err = %v, want bundle_publication_failed_closed", retryFailErr)
	}
	if !SetupPublicationIncomplete() {
		t.Fatal("failed retry cleared inherited publication.in_progress guard")
	}
	if afterFailRetryTimer := timerCtrl.read(); afterFailRetryTimer.Enabled || afterFailRetryTimer.Active {
		t.Fatalf("failed retry re-enabled or restarted timer over incomplete bundle: %+v", afterFailRetryTimer)
	}
	if st, runErr := NewRunner().Run(ctx); runErr == nil || st.Reason != "setup_publication_incomplete" {
		t.Fatalf("runner ran after failed retry over inherited guard: state=%+v err=%v", st, runErr)
	}
	if err := WithVerifiedEnrollment(ctx, panelDSN, "", func() error { return nil }); err == nil || !strings.Contains(err.Error(), "publication is incomplete") {
		t.Fatalf("activation accepted bundle after failed retry over inherited guard: %v", err)
	}
	if bakBytes, err := os.ReadFile(origBakPath); err != nil || !strings.Contains(string(bakBytes), "runner-v1") {
		t.Fatalf("failed retry removed or altered original SIGKILL recovery backup %s: %v", origBakPath, err)
	}
	if lockInfoMid, err := os.Lstat(lockPath); err != nil || !os.SameFile(lockInfoBefore, lockInfoMid) {
		t.Fatalf("failed retry altered host lock inode: %v", err)
	}

	// Explicit successful retry clears publication guard, commits v2, and keeps lock inode & cooldown history.
	resRetry, err := ApplySetup(ctx, ApplySetupRequest{
		PanelDSN:        panelDSN,
		MaintainDSN:     panelDSN,
		Plan:            ApplySetupPlan{DataDir: dataDir, PGRepackPath: fakeRepack, SystemID: sysID},
		Paths:           BundlePaths{StateDir: stateDir, RunnerBin: runnerBin, UnitDir: unitDir, PanelBin: panelV2, ServiceSrc: svcV2, TimerSrc: timerV2, RunnerUID: -1, RunnerGID: -1},
		Timer:           timerCtrl,
		StageEnrollment: stageEnroll,
	})
	if err != nil {
		t.Fatalf("retry ApplySetup after abrupt kill: %v", err)
	}
	if SetupPublicationIncomplete() {
		t.Fatal("publication.in_progress marker was not cleared after clean retry")
	}
	if resRetry.State.Outcome != OutcomeCompletedVerified || !resRetry.State.LastSuccessUTC.Equal(cooldownTime) {
		t.Fatalf("retry lost cooldown history: %+v", resRetry.State)
	}
	if lockInfoFinal, err := os.Lstat(lockPath); err != nil || !os.SameFile(lockInfoBefore, lockInfoFinal) {
		t.Fatalf("retry changed host lock inode: %v", err)
	}
}

func TestSetupPublicationIncompleteFailsClosedOnStatError(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(StateDirEnv, notADir)
	if !SetupPublicationIncomplete() {
		t.Fatal("SetupPublicationIncomplete returned false on non-ENOENT Lstat error")
	}
}

func TestPostLockPublicationGuardRecheck(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux host")
	}
	adminConn, _, panelDSN, panelRole, _, dataDir := setupDisposableProvisionDB(t, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE", true)
	stateDir := t.TempDir()
	t.Setenv(StateDirEnv, stateDir)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// Grant pg_control_system so resolvePanelTarget verifies the target cleanly.
	quotedPanel := `"` + strings.ReplaceAll(panelRole, `"`, `""`) + `"`
	if _, err := adminConn.Exec(ctx, "GRANT EXECUTE ON FUNCTION pg_catalog.pg_control_system() TO "+quotedPanel); err != nil {
		t.Fatal(err)
	}

	var sysID string
	if err := adminConn.QueryRow(ctx, `SELECT system_identifier::text FROM pg_catalog.pg_control_system()`).Scan(&sysID); err != nil {
		t.Fatal(err)
	}
	session, err := OpenPreflightSession(ctx, panelDSN)
	if err != nil {
		t.Fatalf("OpenPreflightSession: %v", err)
	}
	e := Enrollment{
		Version:            EnrollmentVersion,
		Database:           session.Config.Database,
		Host:               session.Config.Host,
		Port:               session.Config.Port,
		SystemIdentifier:   sysID,
		DatabaseOID:        session.DatabaseOID,
		RelationOID:        session.RelationOID,
		PgRepackVersion:    "1.5.3",
		PgstattupleVersion: "1.5",
		DataDir:            dataDir,
		EnrolledUTC:        time.Now().UTC().Add(-time.Minute),
	}
	session.Close()
	if err := WriteEnrollment(EnrollmentPath(), e); err != nil {
		t.Fatal(err)
	}
	initialState := newState()
	initialState.EnrolledTarget = TargetKey(e)
	initialState.LastObservedUTC = time.Now().UTC()
	if err := WriteState(StatePath(), initialState); err != nil {
		t.Fatal(err)
	}
	lockPath := hostLockPath(e.Host, e.Port, e.Database)

	// 1. WithVerifiedEnrollment passes early pre-lock check, blocks on hostLock, then sees publication.in_progress after lock release.
	heldLock, err := acquireHostLock(ctx, lockPath, true)
	if err != nil {
		t.Fatalf("acquire exclusive hostLock: %v", err)
	}
	activated := false
	errCh := make(chan error, 1)
	go func() {
		errCh <- WithVerifiedEnrollment(ctx, panelDSN, "", func() error {
			activated = true
			return nil
		})
	}()
	// Give the goroutine time to pass the pre-lock check and block inside acquireHostLock.
	time.Sleep(150 * time.Millisecond)
	if err := writeDurablePublicationMarker(SetupPublicationMarkerPath(), stateDir, syncDir); err != nil {
		_ = heldLock.Close()
		t.Fatal(err)
	}
	_ = heldLock.Close()

	if err := <-errCh; err == nil || !strings.Contains(err.Error(), "publication is incomplete") {
		t.Fatalf("WithVerifiedEnrollment after post-lock guard = %v, want publication incomplete refusal", err)
	}
	if activated {
		t.Fatal("WithVerifiedEnrollment invoked activate() despite post-lock publication guard")
	}

	// 2. Runner.Run substantive path passes pre-lock check, blocks on hostLock, then refuses after lock release without mutating state.
	if err := os.Remove(SetupPublicationMarkerPath()); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := adminConn.Exec(ctx, `UPDATE public.settings SET value = 'true' WHERE key = 'postgresAutoMaintenanceEnabled'`); err != nil {
		t.Fatal(err)
	}
	if _, err := adminConn.Exec(ctx, `UPDATE public.settings SET value = $1 WHERE key = 'postgresAutoMaintenanceTime'`, now.Format("15:04")); err != nil {
		t.Fatal(err)
	}
	fakeRepack := filepath.Join(t.TempDir(), "pg_repack")
	if err := os.WriteFile(fakeRepack, []byte("#!/bin/sh\necho 'pg_repack 1.5.3'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(DSNEnv, panelDSN)
	t.Setenv(DataDirEnv, dataDir)
	t.Setenv(PGRepackEnv, fakeRepack)

	heldLock2, err := acquireHostLock(ctx, lockPath, true)
	if err != nil {
		t.Fatalf("acquire exclusive hostLock2: %v", err)
	}
	type runRes struct {
		st  State
		err error
	}
	runCh := make(chan runRes, 1)
	go func() {
		st, err := (&Runner{Now: func() time.Time { return now }, LoadConfig: LoadRunnerConfig}).Run(ctx)
		runCh <- runRes{st: st, err: err}
	}()
	time.Sleep(150 * time.Millisecond)
	if err := writeDurablePublicationMarker(SetupPublicationMarkerPath(), stateDir, syncDir); err != nil {
		_ = heldLock2.Close()
		t.Fatal(err)
	}
	_ = heldLock2.Close()

	res := <-runCh
	if res.err == nil || res.st.Reason != "setup_publication_incomplete" {
		t.Fatalf("Runner.Run after post-lock guard = %+v, err=%v; want setup_publication_incomplete", res.st, res.err)
	}
	persisted, err := ReadState(StatePath())
	if err != nil || persisted.LastAttemptLocalDate != "" || !persisted.UpdatedUTC.Equal(initialState.UpdatedUTC) {
		t.Fatalf("Runner.Run mutated state despite post-lock guard: got=%+v want=%+v err=%v", persisted, initialState, err)
	}
}
