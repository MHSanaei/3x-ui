package pgmaintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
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
	disableCalls   int
	reloadCalls    int
	failStart      error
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

func (f *fakeTimerController) DisableAndStopTimer(_ context.Context) error {
	f.disableCalls++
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

	// 5. Injected failure before EVERY publication step must roll back v2 to coherent v1, preserve inode & cooldown, and restart prior active timer.
	publishSteps := []string{
		"publish_runner", "publish_env", "publish_service", "publish_timer",
		"publish_state", "publish_enrollment", "daemon_reload",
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
			if !rbTimer.active || rbTimer.disableCalls != 0 {
				t.Fatalf("step %s did not restore prior active timer: active=%t disableCalls=%d", failStep, rbTimer.active, rbTimer.disableCalls)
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

	// 6. Rollback failure must FAIL CLOSED across reboot (disable+stop timer) while preserving lock inode and evidence.
	failClosedTimer := &fakeTimerController{enabled: true, active: true}
	_, err = ApplySetup(ctx, ApplySetupRequest{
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
			if step == "publish_runner" {
				return errors.New("injected rollback error")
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
	if lockInfoAfter, err := os.Lstat(lockPath); err != nil || !os.SameFile(lockInfoBefore, lockInfoAfter) {
		t.Fatalf("fail-closed rollback removed or replaced host lock inode: %v", err)
	}
	if preservedState, err := ReadState(StatePath()); err != nil || !preservedState.LastSuccessUTC.Equal(cooldownTime) {
		t.Fatalf("fail-closed rollback erased cooldown evidence: %+v, %v", preservedState, err)
	}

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
