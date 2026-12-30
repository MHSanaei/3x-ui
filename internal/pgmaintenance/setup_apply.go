package pgmaintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

// BundlePaths names the live host files managed as one coherent maintenance bundle.
type BundlePaths struct {
	StateDir   string
	RunnerBin  string
	UnitDir    string
	PanelBin   string
	ServiceSrc string
	TimerSrc   string
	RunnerUser string
	RunnerUID  int
	RunnerGID  int
}

// TimerController isolates systemd timer/unit lifecycle actions for setup and tests.
type TimerController interface {
	StopTimer(ctx context.Context) (wasEnabled, wasActive bool, err error)
	ServiceActiveState(ctx context.Context) (string, error)
	StartTimer(ctx context.Context) error
	EnableTimer(ctx context.Context) error
	DisableAndStopTimer(ctx context.Context) error
	DaemonReload(ctx context.Context) error
}

// SystemdTimerController manages the real 3x-ui PostgreSQL maintenance systemd units.
type SystemdTimerController struct {
	UnitDir string
}

func (c SystemdTimerController) StopTimer(ctx context.Context) (bool, bool, error) {
	timerPath := filepath.Join(c.UnitDir, "3x-ui-pg-maintenance.timer")
	if _, err := os.Lstat(timerPath); errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	wasEnabled := exec.CommandContext(ctx, "systemctl", "is-enabled", "--quiet", "3x-ui-pg-maintenance.timer").Run() == nil
	wasActive := exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", "3x-ui-pg-maintenance.timer").Run() == nil
	if err := exec.CommandContext(ctx, "systemctl", "stop", "3x-ui-pg-maintenance.timer").Run(); err != nil {
		return wasEnabled, wasActive, fmt.Errorf("stop 3x-ui-pg-maintenance.timer: %w", err)
	}
	return wasEnabled, wasActive, nil
}

func (c SystemdTimerController) ServiceActiveState(ctx context.Context) (string, error) {
	svcPath := filepath.Join(c.UnitDir, "3x-ui-pg-maintenance.service")
	if _, err := os.Lstat(svcPath); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--property=ActiveState", "--value", "3x-ui-pg-maintenance.service").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (c SystemdTimerController) StartTimer(ctx context.Context) error {
	return exec.CommandContext(ctx, "systemctl", "start", "3x-ui-pg-maintenance.timer").Run()
}

func (c SystemdTimerController) EnableTimer(ctx context.Context) error {
	return exec.CommandContext(ctx, "systemctl", "enable", "3x-ui-pg-maintenance.timer").Run()
}

func (c SystemdTimerController) DisableAndStopTimer(ctx context.Context) error {
	timerPath := filepath.Join(c.UnitDir, "3x-ui-pg-maintenance.timer")
	_, statErr := os.Lstat(timerPath)
	unitExists := !errors.Is(statErr, os.ErrNotExist)
	var errs []error
	if unitExists {
		if err := exec.CommandContext(ctx, "systemctl", "disable", "--now", "3x-ui-pg-maintenance.timer").Run(); err != nil {
			errs = append(errs, fmt.Errorf("disable timer: %w", err))
		}
	}
	if exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", "3x-ui-pg-maintenance.timer").Run() == nil {
		if err := exec.CommandContext(ctx, "systemctl", "stop", "3x-ui-pg-maintenance.timer").Run(); err != nil {
			errs = append(errs, fmt.Errorf("stop timer: %w", err))
		}
	}
	if exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", "3x-ui-pg-maintenance.timer").Run() == nil {
		errs = append(errs, errors.New("3x-ui-pg-maintenance.timer is still active"))
	}
	if unitExists && exec.CommandContext(ctx, "systemctl", "is-enabled", "--quiet", "3x-ui-pg-maintenance.timer").Run() == nil {
		errs = append(errs, errors.New("3x-ui-pg-maintenance.timer is still enabled"))
	}
	return errors.Join(errs...)
}

func (c SystemdTimerController) DaemonReload(ctx context.Context) error {
	return exec.CommandContext(ctx, "systemctl", "daemon-reload").Run()
}

// ApplySetupPlan holds validated paths that may be finalized under the held coordination lease.
type ApplySetupPlan struct {
	DataDir      string
	PGRepackPath string
	SystemID     string
	ACLPaths     []string
}

// ApplySetupRequest drives one continuous locked preparation, provisioning, enrollment,
// and coherent bundle publication transaction.
type ApplySetupRequest struct {
	PanelDSN           string
	MaintainDSN        string
	ExpectedTarget     string
	Plan               ApplySetupPlan
	Paths              BundlePaths
	Timer              TimerController
	Prepare            func(ctx context.Context, coordOwner database.PostgresCoordinationOwner, session *PreflightSession, plan *ApplySetupPlan) error
	Provision          func(ctx context.Context, coordOwner database.PostgresCoordinationOwner, session *PreflightSession, plan *ApplySetupPlan) (AdminInspectResult, error)
	PostProvisionPrep  func(ctx context.Context, coordOwner database.PostgresCoordinationOwner, plan *ApplySetupPlan) error
	StageEnrollment    func(ctx context.Context, coordOwner database.PostgresCoordinationOwner, stagedRunnerPath string, plan ApplySetupPlan) (Enrollment, State, error)
	beforePublishStep  func(step string) error
	beforeRollbackStep func(step string) error
	syncDirFn          func(dir string) error
}

// ApplySetupResult summarizes the committed bundle and prior timer state.
type ApplySetupResult struct {
	Enrollment      Enrollment
	State           State
	WasTimerEnabled bool
	WasTimerActive  bool
}

// ApplySetup holds host-first and exclusive PostgreSQL coordination continuously across
// host preparation, SQL provisioning, runner enrollment validation, and atomic bundle publication.
func ApplySetup(ctx context.Context, req ApplySetupRequest) (res ApplySetupResult, retErr error) {
	if runtime.GOOS != "linux" || isContainerHost() {
		return ApplySetupResult{}, &SetupError{
			Reason:   "unsupported_host",
			Guidance: "automatic PostgreSQL maintenance is supported only on non-container Linux Debian/Ubuntu hosts with systemd",
		}
	}
	if req.PanelDSN == "" || req.MaintainDSN == "" {
		return ApplySetupResult{}, errors.New("panel and maintenance DSNs are required")
	}
	if req.Paths.StateDir == "" || req.Paths.RunnerBin == "" || req.Paths.UnitDir == "" ||
		req.Paths.PanelBin == "" || req.Paths.ServiceSrc == "" || req.Paths.TimerSrc == "" {
		return ApplySetupResult{}, errors.New("bundle paths are incomplete")
	}
	if req.Timer == nil {
		req.Timer = SystemdTimerController{UnitDir: req.Paths.UnitDir}
	}

	session, err := OpenPreflightSession(ctx, req.PanelDSN)
	if err != nil {
		return ApplySetupResult{}, err
	}
	defer session.Close()

	// Stop only the timer first so no new tick races setup, while refusing any active service.
	wasEnabled, wasActive, err := req.Timer.StopTimer(ctx)
	if err != nil {
		return ApplySetupResult{}, err
	}
	pubMarkerPath := filepath.Join(req.Paths.StateDir, SetupPublicationMarker)
	publishStarted := false
	timerDisabledForPublish := false
	inheritedPubGuard := false
	defer func() {
		if publishStarted || retErr == nil {
			return
		}
		bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, markerStatErr := os.Lstat(pubMarkerPath)
		if inheritedPubGuard || !errors.Is(markerStatErr, os.ErrNotExist) {
			if wasEnabled || wasActive {
				if err := req.Timer.DisableAndStopTimer(bgCtx); err != nil {
					retErr = errors.Join(retErr, fmt.Errorf("keep timer disabled for incomplete publication: %w", err))
				}
			}
			return
		}
		if timerDisabledForPublish && wasEnabled {
			if err := req.Timer.EnableTimer(bgCtx); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("restore prior enabled timer: %w", err))
			}
		}
		if wasActive {
			if err := req.Timer.StartTimer(bgCtx); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("restore prior active timer: %w", err))
			}
		}
	}()

	svcState, err := req.Timer.ServiceActiveState(ctx)
	if err != nil {
		return ApplySetupResult{}, fmt.Errorf("inspect maintenance service state: %w", err)
	}
	switch svcState {
	case "active", "activating", "deactivating", "reloading":
		return ApplySetupResult{}, &SetupError{
			Reason:   "maintenance_active",
			Guidance: fmt.Sprintf("PostgreSQL maintenance service is currently %s; wait for it to finish before repeating setup", svcState),
			Cause:    ErrMaintenanceActive,
		}
	}
	if err := checkStateAndMarkersForSetup(); err != nil {
		return ApplySetupResult{}, err
	}

	// Acquire host lock first (if already provisioned), then exclusive PostgreSQL coordination.
	lockCtx, cancelLock := context.WithTimeout(ctx, database.MaintenanceWait)
	hostLock, err := AcquireExistingHostLockForSetup(lockCtx, session.Config)
	if err != nil {
		cancelLock()
		return ApplySetupResult{}, err
	}
	hadHostLock := hostLock != nil
	defer func() {
		if hostLock != nil {
			_ = hostLock.Close()
		}
	}()

	coord, err := database.AcquirePostgresCoordination(lockCtx, req.PanelDSN, true)
	cancelLock()
	if err != nil {
		if errors.Is(err, database.ErrPostgresRestorePending) {
			return ApplySetupResult{}, &SetupError{Reason: "restore_pending", Guidance: "a PostgreSQL restore is pending", Cause: err}
		}
		return ApplySetupResult{}, &SetupError{
			Reason:   "database_operation_active",
			Guidance: "another PostgreSQL backup, restore, migration, or compaction is active; retry after it completes",
			Cause:    err,
		}
	}
	defer func() { _ = coord.Close() }()

	coordOwner, err := coord.ExclusiveOwner(ctx)
	if err != nil {
		return ApplySetupResult{}, &SetupError{Reason: "coordination_lost", Guidance: "could not verify exclusive PostgreSQL coordination lease", Cause: err}
	}

	if err := revalidateSessionUnderLease(ctx, session, coord, req.ExpectedTarget); err != nil {
		return ApplySetupResult{}, err
	}
	if _, markerStatErr := os.Lstat(pubMarkerPath); markerStatErr == nil {
		inheritedPubGuard = true
	} else if !errors.Is(markerStatErr, os.ErrNotExist) {
		inheritedPubGuard = true
		return ApplySetupResult{}, fmt.Errorf("inspect publication guard: %w", markerStatErr)
	}

	syncDirOp := req.syncDirFn
	if syncDirOp == nil {
		syncDirOp = syncDir
	}

	plan := req.Plan
	if req.Prepare != nil {
		if err := req.Prepare(ctx, coordOwner, session, &plan); err != nil {
			return ApplySetupResult{}, err
		}
		if err := coord.Check(ctx); err != nil {
			return ApplySetupResult{}, &SetupError{Reason: "coordination_lost", Guidance: "PostgreSQL coordination lease was lost during host preparation", Cause: err}
		}
	}

	if req.Provision != nil {
		adminRes, err := req.Provision(ctx, coordOwner, session, &plan)
		if err != nil {
			return ApplySetupResult{}, err
		}
		if adminRes.DataDir != "" {
			plan.DataDir = adminRes.DataDir
		}
		if adminRes.SystemIdentifier != "" {
			plan.SystemID = adminRes.SystemIdentifier
		}
		if len(adminRes.ACLPaths) > 0 {
			plan.ACLPaths = adminRes.ACLPaths
		}
		if err := coord.Check(ctx); err != nil {
			return ApplySetupResult{}, &SetupError{Reason: "coordination_lost", Guidance: "PostgreSQL coordination lease was lost during SQL provisioning", Cause: err}
		}
		if req.PostProvisionPrep != nil {
			if err := req.PostProvisionPrep(ctx, coordOwner, &plan); err != nil {
				return ApplySetupResult{}, err
			}
			if err := coord.Check(ctx); err != nil {
				return ApplySetupResult{}, &SetupError{Reason: "coordination_lost", Guidance: "PostgreSQL coordination lease was lost during post-provision ACL verification", Cause: err}
			}
		}
	}

	if !filepath.IsAbs(plan.DataDir) || !filepath.IsAbs(plan.PGRepackPath) {
		return ApplySetupResult{}, errors.New("verified PostgreSQL data directory and pg_repack executable paths must be absolute")
	}

	// Stage all runner, env, and unit artifacts in their destination directories before live writes.
	if err := os.MkdirAll(filepath.Dir(req.Paths.RunnerBin), 0o755); err != nil {
		return ApplySetupResult{}, err
	}
	if err := os.MkdirAll(req.Paths.UnitDir, 0o755); err != nil {
		return ApplySetupResult{}, err
	}
	if err := checkDirectory(req.Paths.StateDir); err != nil {
		return ApplySetupResult{}, err
	}

	var tempFiles []string
	defer func() {
		for _, p := range tempFiles {
			_ = os.Remove(p)
		}
	}()
	trackTemp := func(p string) string {
		tempFiles = append(tempFiles, p)
		return p
	}

	stagedRunner, err := stageFileCopy(req.Paths.PanelBin, filepath.Dir(req.Paths.RunnerBin), "."+filepath.Base(req.Paths.RunnerBin)+".stage.", 0o755, -1, -1)
	if err != nil {
		return ApplySetupResult{}, fmt.Errorf("stage runner binary: %w", err)
	}
	trackTemp(stagedRunner)

	runnerUID, runnerGID := req.Paths.RunnerUID, req.Paths.RunnerGID
	if req.Paths.RunnerUser != "" && os.Geteuid() == 0 {
		u, lookupErr := user.Lookup(req.Paths.RunnerUser)
		if lookupErr != nil {
			return ApplySetupResult{}, fmt.Errorf("lookup runner user %q: %w", req.Paths.RunnerUser, lookupErr)
		}
		uid, errU := strconv.Atoi(u.Uid)
		gid, errG := strconv.Atoi(u.Gid)
		if errU != nil || errG != nil {
			return ApplySetupResult{}, fmt.Errorf("parse runner user %q ids", req.Paths.RunnerUser)
		}
		runnerUID, runnerGID = uid, gid
	}

	envBytes := formatRunnerEnvFile(req.MaintainDSN, plan.PGRepackPath, plan.DataDir)
	envUID, envGID := -1, -1
	if runnerGID >= 0 && os.Geteuid() == 0 {
		envUID, envGID = 0, runnerGID
	}
	stagedEnv, err := stageBytes(req.Paths.StateDir, ".runner.env.stage.", envBytes, 0o640, envUID, envGID)
	if err != nil {
		return ApplySetupResult{}, fmt.Errorf("stage runner.env: %w", err)
	}
	trackTemp(stagedEnv)

	stagedService, err := stageFileCopy(req.Paths.ServiceSrc, req.Paths.UnitDir, ".3x-ui-pg-maintenance.service.stage.", 0o644, -1, -1)
	if err != nil {
		return ApplySetupResult{}, fmt.Errorf("stage service unit: %w", err)
	}
	trackTemp(stagedService)

	stagedTimer, err := stageFileCopy(req.Paths.TimerSrc, req.Paths.UnitDir, ".3x-ui-pg-maintenance.timer.stage.", 0o644, -1, -1)
	if err != nil {
		return ApplySetupResult{}, fmt.Errorf("stage timer unit: %w", err)
	}
	trackTemp(stagedTimer)

	// Validate enrollment under the held coordination lease without mutating live state files.
	var enrollment Enrollment
	var state State
	if req.StageEnrollment != nil {
		enrollment, state, err = req.StageEnrollment(ctx, coordOwner, stagedRunner, plan)
	} else {
		cfg, cfgErr := ParseTrustedDSN(req.MaintainDSN)
		if cfgErr != nil {
			return ApplySetupResult{}, cfgErr
		}
		resolvedRepack, evalErr := filepath.EvalSymlinks(plan.PGRepackPath)
		if evalErr != nil {
			return ApplySetupResult{}, evalErr
		}
		cfg.PGRepackPath = resolvedRepack
		cfg.DataDir = plan.DataDir
		enrollment, state, err = PrepareEnrollmentWithCoordination(ctx, cfg, coordOwner)
	}
	if err != nil {
		return ApplySetupResult{}, err
	}
	if err := enrollment.Validate(); err != nil {
		return ApplySetupResult{}, err
	}
	if err := state.Validate(); err != nil {
		return ApplySetupResult{}, err
	}
	if req.ExpectedTarget != "" && req.ExpectedTarget != SetupTargetKey(enrollment.SystemIdentifier, enrollment.DatabaseOID, enrollment.RelationOID) {
		return ApplySetupResult{}, errors.New("PostgreSQL enrollment target changed since setup preflight")
	}

	stateUID, stateGID := -1, -1
	if runnerUID >= 0 && runnerGID >= 0 && os.Geteuid() == 0 {
		stateUID, stateGID = runnerUID, runnerGID
	}
	stagedState, err := stageJSON(req.Paths.StateDir, ".state.json.stage.", state, 0o640, stateUID, stateGID)
	if err != nil {
		return ApplySetupResult{}, fmt.Errorf("stage state.json: %w", err)
	}
	trackTemp(stagedState)

	stagedEnrollment, err := stageJSON(req.Paths.StateDir, ".enrollment.json.stage.", enrollment, 0o640, stateUID, stateGID)
	if err != nil {
		return ApplySetupResult{}, fmt.Errorf("stage enrollment.json: %w", err)
	}
	trackTemp(stagedEnrollment)

	// Final pre-commit verification before touching any live file or creating a new lock inode.
	if err := revalidateSessionUnderLease(ctx, session, coord, req.ExpectedTarget); err != nil {
		return ApplySetupResult{}, err
	}

	liveFiles := []bundleFileSpec{
		{step: "publish_runner", livePath: req.Paths.RunnerBin, stagedPath: stagedRunner},
		{step: "publish_env", livePath: filepath.Join(req.Paths.StateDir, "runner.env"), stagedPath: stagedEnv},
		{step: "publish_service", livePath: filepath.Join(req.Paths.UnitDir, "3x-ui-pg-maintenance.service"), stagedPath: stagedService, touchesUnits: true},
		{step: "publish_timer", livePath: filepath.Join(req.Paths.UnitDir, "3x-ui-pg-maintenance.timer"), stagedPath: stagedTimer, touchesUnits: true},
		{step: "publish_state", livePath: filepath.Join(req.Paths.StateDir, StateFileName), stagedPath: stagedState},
		{step: "publish_enrollment", livePath: filepath.Join(req.Paths.StateDir, EnrollmentFileName), stagedPath: stagedEnrollment},
	}

	priorEnrollPath := filepath.Join(req.Paths.StateDir, EnrollmentFileName)
	_, priorEnrollErr := os.Lstat(priorEnrollPath)
	hadPriorEnrollment := priorEnrollErr == nil

	// Snapshot every existing live file into same-directory backups kept separate from staged temp files.
	cleanupBackups := func() {
		for _, spec := range liveFiles {
			if spec.backupPath != "" {
				_ = os.Remove(spec.backupPath)
			}
		}
	}
	for i := range liveFiles {
		backupPath, existed, err := backupExistingFile(liveFiles[i].livePath, "."+filepath.Base(liveFiles[i].livePath)+".bak.")
		if err != nil {
			cleanupBackups()
			return ApplySetupResult{}, fmt.Errorf("backup prior %s: %w", filepath.Base(liveFiles[i].livePath), err)
		}
		if existed {
			liveFiles[i].backupPath = backupPath
			liveFiles[i].existed = true
		}
	}
	// Make backup directory entries durable before modifying any live path.
	for _, dir := range []string{filepath.Dir(req.Paths.RunnerBin), req.Paths.StateDir, req.Paths.UnitDir} {
		if err := syncDirOp(dir); err != nil {
			cleanupBackups()
			return ApplySetupResult{}, fmt.Errorf("sync backup directory %s: %w", dir, err)
		}
	}

	// Publish a brand-new host lock inode only after full admission and backup preparation.
	createdLock := false
	lockPath := hostLockPath(enrollment.Host, enrollment.Port, enrollment.Database)
	if !hadHostLock {
		newLock, err := createHostLockExclusive(ctx, enrollment, stateUID, stateGID)
		if err != nil {
			cleanupBackups()
			if errors.Is(err, os.ErrExist) {
				return ApplySetupResult{}, errors.New("PostgreSQL maintenance host lock appeared concurrently; retry setup")
			}
			return ApplySetupResult{}, fmt.Errorf("create maintenance host lock: %w", err)
		}
		hostLock = newLock
		createdLock = true
	}

	// Durably disable the prior timer and write the root-owned publication guard before any live rename,
	// so SIGKILL or reboot mid-publication cannot auto-start or manually execute an unknown bundle.
	if wasEnabled || inheritedPubGuard {
		if err := req.Timer.DisableAndStopTimer(ctx); err != nil {
			cleanupBackups()
			if createdLock && !hadPriorEnrollment {
				_ = os.Remove(lockPath)
			}
			return ApplySetupResult{}, fmt.Errorf("disable timer before publication: %w", err)
		}
		timerDisabledForPublish = true
	}
	if err := writeDurablePublicationMarker(pubMarkerPath, req.Paths.StateDir, syncDirOp); err != nil {
		cleanupBackups()
		if createdLock && !hadPriorEnrollment {
			_ = os.Remove(lockPath)
		}
		return ApplySetupResult{}, fmt.Errorf("write publication guard: %w", err)
	}

	publishStarted = true
	publishedCount := 0
	touchedUnits := false
	guardPresent := true
	var pubErr error

	for i := range liveFiles {
		if err := ctx.Err(); err != nil {
			pubErr = fmt.Errorf("interrupted before %s: %w", liveFiles[i].step, err)
			break
		}
		if req.beforePublishStep != nil {
			if err := req.beforePublishStep(liveFiles[i].step); err != nil {
				pubErr = fmt.Errorf("%s: %w", liveFiles[i].step, err)
				break
			}
		}
		if err := checkRegularTarget(liveFiles[i].livePath); err != nil {
			pubErr = fmt.Errorf("%s: %w", liveFiles[i].step, err)
			break
		}
		if err := os.Rename(liveFiles[i].stagedPath, liveFiles[i].livePath); err != nil {
			pubErr = fmt.Errorf("%s: %w", liveFiles[i].step, err)
			break
		}
		publishedCount = i + 1
		if liveFiles[i].touchesUnits {
			touchedUnits = true
		}
	}

	if pubErr == nil {
		if err := ctx.Err(); err != nil {
			pubErr = fmt.Errorf("interrupted before daemon_reload: %w", err)
		} else if req.beforePublishStep != nil {
			if err := req.beforePublishStep("daemon_reload"); err != nil {
				pubErr = fmt.Errorf("daemon_reload: %w", err)
			}
		}
	}
	if pubErr == nil {
		reloadCtx, cancelReload := context.WithTimeout(context.Background(), 15*time.Second)
		err := req.Timer.DaemonReload(reloadCtx)
		cancelReload()
		if err != nil {
			pubErr = fmt.Errorf("daemon_reload: %w", err)
		}
	}
	if pubErr == nil {
		for _, dir := range []string{filepath.Dir(req.Paths.RunnerBin), req.Paths.StateDir, req.Paths.UnitDir} {
			if err := syncDirOp(dir); err != nil {
				pubErr = fmt.Errorf("sync %s: %w", dir, err)
				break
			}
		}
	}
	if pubErr == nil {
		if req.beforePublishStep != nil {
			if err := req.beforePublishStep("final_lease_check"); err != nil {
				pubErr = fmt.Errorf("final_lease_check: %w", err)
			}
		}
	}
	if pubErr == nil {
		if err := revalidateSessionUnderLease(ctx, session, coord, req.ExpectedTarget); err != nil {
			pubErr = fmt.Errorf("final lease check: %w", err)
		}
	}

	var guardReestablishErr error
	if pubErr == nil {
		unlinked, err := removeDurablePublicationMarker(pubMarkerPath, req.Paths.StateDir, syncDirOp)
		if err != nil {
			pubErr = fmt.Errorf("clear publication guard: %w", err)
			if unlinked {
				guardPresent = false
				// Re-establish the guard durably before any rollback rename touches live paths.
				if reErr := writeDurablePublicationMarker(pubMarkerPath, req.Paths.StateDir, syncDirOp); reErr != nil {
					guardReestablishErr = fmt.Errorf("re-establish publication guard: %w", reErr)
				} else {
					guardPresent = true
				}
			}
		}
	}

	if pubErr == nil {
		cleanupBackups()
		if timerDisabledForPublish && wasEnabled && !inheritedPubGuard {
			restoreCtx, cancelRestore := context.WithTimeout(context.Background(), 15*time.Second)
			var timerErr error
			if err := req.Timer.EnableTimer(restoreCtx); err != nil {
				timerErr = errors.Join(timerErr, fmt.Errorf("re-enable timer after commit: %w", err))
			} else if wasActive {
				if err := req.Timer.StartTimer(restoreCtx); err != nil {
					timerErr = errors.Join(timerErr, fmt.Errorf("restart timer after commit: %w", err))
				}
			}
			cancelRestore()
			if timerErr != nil {
				return ApplySetupResult{}, fmt.Errorf("bundle committed cleanly, but restoring previous timer state failed: %w", timerErr)
			}
		}
		return ApplySetupResult{
			Enrollment:      enrollment,
			State:           state,
			WasTimerEnabled: wasEnabled,
			WasTimerActive:  wasActive,
		}, nil
	}

	// Clean up unused backups for files whose live paths were never modified.
	for i := publishedCount; i < len(liveFiles); i++ {
		if liveFiles[i].backupPath != "" {
			_ = os.Remove(liveFiles[i].backupPath)
			liveFiles[i].backupPath = ""
		}
	}

	// Roll back every published file in reverse order using a fresh non-cancelled context.
	// Retain any backup copy whose restoration fails so prior bytes stay recoverable on disk.
	rbCtx, cancelRB := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelRB()
	var rbErr error
	var retainedBackups []string
	if guardReestablishErr != nil {
		// Refuse live rollback renames when the guard could not be re-established durably.
		rbErr = guardReestablishErr
		for i := publishedCount - 1; i >= 0; i-- {
			if liveFiles[i].backupPath != "" {
				retainedBackups = append(retainedBackups, liveFiles[i].backupPath)
			}
		}
	} else {
		for i := publishedCount - 1; i >= 0; i-- {
			spec := liveFiles[i]
			if req.beforeRollbackStep != nil {
				if err := req.beforeRollbackStep(spec.step); err != nil {
					rbErr = errors.Join(rbErr, fmt.Errorf("rollback %s: %w", spec.step, err))
					if spec.backupPath != "" {
						retainedBackups = append(retainedBackups, spec.backupPath)
					}
					continue
				}
			}
			if spec.existed {
				if err := os.Rename(spec.backupPath, spec.livePath); err != nil {
					rbErr = errors.Join(rbErr, fmt.Errorf("restore %s: %w", filepath.Base(spec.livePath), err))
					retainedBackups = append(retainedBackups, spec.backupPath)
				}
			} else {
				if err := os.Remove(spec.livePath); err != nil && !errors.Is(err, os.ErrNotExist) {
					rbErr = errors.Join(rbErr, fmt.Errorf("remove %s: %w", filepath.Base(spec.livePath), err))
				}
			}
		}
		if touchedUnits {
			if err := req.Timer.DaemonReload(rbCtx); err != nil {
				rbErr = errors.Join(rbErr, fmt.Errorf("rollback daemon-reload: %w", err))
			}
		}
		for _, dir := range []string{filepath.Dir(req.Paths.RunnerBin), req.Paths.StateDir, req.Paths.UnitDir} {
			if err := syncDirOp(dir); err != nil {
				rbErr = errors.Join(rbErr, fmt.Errorf("rollback sync %s: %w", dir, err))
			}
		}
	}

	if rbErr == nil && createdLock && !hadPriorEnrollment {
		if _, statErr := os.Lstat(priorEnrollPath); errors.Is(statErr, os.ErrNotExist) {
			_ = os.Remove(lockPath)
		}
	}

	// Never remove an inherited guard or re-enable a timer over an already-incomplete bundle.
	if rbErr == nil && !inheritedPubGuard {
		unlinked, err := removeDurablePublicationMarker(pubMarkerPath, req.Paths.StateDir, syncDirOp)
		if err != nil {
			rbErr = errors.Join(rbErr, fmt.Errorf("clear publication guard after rollback: %w", err))
			if unlinked {
				guardPresent = false
				if reErr := writeDurablePublicationMarker(pubMarkerPath, req.Paths.StateDir, syncDirOp); reErr != nil {
					rbErr = errors.Join(rbErr, fmt.Errorf("re-establish publication guard: %w", reErr))
				} else {
					guardPresent = true
				}
			}
		}
	}

	if rbErr == nil && !inheritedPubGuard && hadPriorEnrollment {
		if timerDisabledForPublish && wasEnabled {
			if err := req.Timer.EnableTimer(rbCtx); err != nil {
				rbErr = errors.Join(rbErr, fmt.Errorf("restore prior enabled timer: %w", err))
			}
		}
		if rbErr == nil && wasActive {
			if err := req.Timer.StartTimer(rbCtx); err != nil {
				rbErr = errors.Join(rbErr, fmt.Errorf("restore prior active timer: %w", err))
			}
		}
	}

	if rbErr != nil || inheritedPubGuard {
		// Fail closed across reboot when rollback is incomplete or an inherited guard remains active.
		disableErr := req.Timer.DisableAndStopTimer(rbCtx)
		timerDetail := "verified 3x-ui-pg-maintenance.timer is stopped and disabled to fail closed across reboot"
		if disableErr != nil {
			timerDetail = "failed to verify that 3x-ui-pg-maintenance.timer is stopped and disabled; run 'systemctl disable --now 3x-ui-pg-maintenance.timer' immediately"
		}
		guardDetail := "Publication guard (" + pubMarkerPath + "), state, cooldown, and recovery evidence were preserved."
		if !guardPresent {
			guardDetail = "WARNING: publication guard (" + pubMarkerPath + ") could not be durably preserved on disk; do not enable or start the runner until setup completes cleanly."
		}
		backupDetail := ""
		if len(retainedBackups) > 0 {
			backupDetail = " Retained backup file(s): " + strings.Join(retainedBackups, ", ") + "."
		}
		prefix := "setup publication failed and rollback was incomplete; "
		if rbErr == nil && inheritedPubGuard {
			prefix = "retry publication failed over an already-incomplete installation; keeping inherited publication guard active and "
		}
		return ApplySetupResult{}, &SetupError{
			Reason:   "bundle_publication_failed_closed",
			Guidance: prefix + timerDetail + ". " + guardDetail + backupDetail + " Re-run setup or run --uninstall explicitly to repair",
			Cause:    errors.Join(pubErr, rbErr, disableErr),
		}
	}

	return ApplySetupResult{}, &SetupError{
		Reason:   "bundle_publication_rolled_back",
		Guidance: "setup publication failed and the prior coherent maintenance bundle was restored; retry setup after resolving the error",
		Cause:    pubErr,
	}
}

type bundleFileSpec struct {
	step         string
	livePath     string
	stagedPath   string
	backupPath   string
	existed      bool
	touchesUnits bool
}

func revalidateSessionUnderLease(ctx context.Context, session *PreflightSession, coord *database.PostgresCoordination, expectedTarget string) error {
	if err := coord.Check(ctx); err != nil {
		return &SetupError{Reason: "coordination_lost", Guidance: "PostgreSQL coordination lease was lost during setup", Cause: err}
	}
	if err := checkStateAndMarkersForSetup(); err != nil {
		return err
	}
	if pending, err := postgresRestorePending(ctx, session.conn); err != nil || pending {
		return &SetupError{Reason: "restore_pending", Guidance: "a PostgreSQL restore is pending; finish recovery before running maintenance setup", Cause: err}
	}
	if active, err := activeMaintenanceSessions(ctx, session.conn); err != nil || active > 0 {
		return &SetupError{Reason: "maintenance_active", Guidance: "a pg_repack session is currently active on this database; wait for it to finish", Cause: err}
	}
	if expectedTarget != "" {
		var relOID uint32
		var dbOID uint32
		var systemID string
		if err := session.conn.QueryRowContext(ctx, `SELECT
			(SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database()),
			(SELECT c.oid::bigint FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relname = 'clients'),
			COALESCE((SELECT system_identifier::text FROM pg_catalog.pg_control_system()), '')`).Scan(&dbOID, &relOID, &systemID); err == nil && systemID != "" {
			if expectedTarget != SetupTargetKey(systemID, dbOID, relOID) {
				return &SetupError{Reason: "target_identity_mismatch", Guidance: "PostgreSQL target changed since setup preflight"}
			}
		} else if err := session.conn.QueryRowContext(ctx, `SELECT
			(SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database()),
			(SELECT c.oid::bigint FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relname = 'clients')`).Scan(&dbOID, &relOID); err != nil ||
			dbOID != session.DatabaseOID || relOID != session.RelationOID || !strings.HasSuffix(expectedTarget, fmt.Sprintf(":%d:%d", dbOID, relOID)) {
			return &SetupError{Reason: "target_identity_mismatch", Guidance: "public.clients changed since setup preflight", Cause: err}
		}
	}
	return nil
}

func formatRunnerEnvFile(dsn, pgRepackPath, dataDir string) []byte {
	escape := func(v string) string {
		v = strings.ReplaceAll(v, `\`, `\\`)
		v = strings.ReplaceAll(v, `"`, `\"`)
		return v
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s=\"%s\"\n", DSNEnv, escape(dsn))
	fmt.Fprintf(&b, "%s=\"%s\"\n", PGRepackEnv, escape(pgRepackPath))
	fmt.Fprintf(&b, "%s=\"%s\"\n", DataDirEnv, escape(dataDir))
	return []byte(b.String())
}

func stageBytes(dir, prefix string, data []byte, mode os.FileMode, uid, gid int) (string, error) {
	suffix, err := randomSuffix()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, prefix+suffix)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return "", err
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(path)
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return "", err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return "", err
	}
	if uid >= 0 && gid >= 0 {
		if err := f.Chown(uid, gid); err != nil {
			cleanup()
			return "", err
		}
	}
	if err := f.Chmod(mode); err != nil {
		cleanup()
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

func stageJSON(dir, prefix string, value any, mode os.FileMode, uid, gid int) (string, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	return stageBytes(dir, prefix, data, mode, uid, gid)
}

func stageFileCopy(srcPath, destDir, prefix string, mode os.FileMode, uid, gid int) (string, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer src.Close()
	suffix, err := randomSuffix()
	if err != nil {
		return "", err
	}
	destPath := filepath.Join(destDir, prefix+suffix)
	dst, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return "", err
	}
	cleanup := func() {
		_ = dst.Close()
		_ = os.Remove(destPath)
	}
	if _, err := io.Copy(dst, src); err != nil {
		cleanup()
		return "", err
	}
	if err := dst.Sync(); err != nil {
		cleanup()
		return "", err
	}
	if uid >= 0 && gid >= 0 {
		if err := dst.Chown(uid, gid); err != nil {
			cleanup()
			return "", err
		}
	}
	if err := dst.Chmod(mode); err != nil {
		cleanup()
		return "", err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(destPath)
		return "", err
	}
	return destPath, nil
}

func backupExistingFile(livePath, prefix string) (string, bool, error) {
	info, err := os.Lstat(livePath)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("%s is not a regular file", livePath)
	}
	uid, gid := fileOwnerUIDGID(info)
	bakPath, err := stageFileCopy(livePath, filepath.Dir(livePath), prefix, info.Mode().Perm(), uid, gid)
	if err != nil {
		return "", false, err
	}
	return bakPath, true, nil
}

func writeDurablePublicationMarker(markerPath, stateDir string, syncFn func(string) error) error {
	if err := checkRegularTarget(markerPath); err != nil {
		return err
	}
	staged, err := stageBytes(stateDir, "."+SetupPublicationMarker+".", []byte("in_progress\n"), 0o644, -1, -1)
	if err != nil {
		return err
	}
	if err := os.Rename(staged, markerPath); err != nil {
		_ = os.Remove(staged)
		return err
	}
	return syncFn(stateDir)
}

func removeDurablePublicationMarker(markerPath, stateDir string, syncFn func(string) error) (unlinked bool, err error) {
	if err := os.Remove(markerPath); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		return false, syncFn(stateDir)
	}
	return true, syncFn(stateDir)
}

func syncDir(dir string) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	return errors.Join(syncErr, closeErr)
}
