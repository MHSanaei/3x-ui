package pgmaintenance

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

// ScheduleDecision is the pure daily window and one-attempt-per-day decision.
type ScheduleDecision struct {
	Due     bool
	Date    string
	Outcome string
	Reason  string
}

// EvaluateSchedule applies fixed daily windows in local time and skips DST gaps/duplicates.
func EvaluateSchedule(now time.Time, settings Settings, state State) ScheduleDecision {
	loc := now.Location()
	now = now.In(loc)
	decision := ScheduleDecision{Date: now.Format("2006-01-02")}
	if !settings.Enabled {
		decision.Outcome = OutcomeDisabled
		decision.Reason = "disabled"
		return decision
	}
	if state.LastAttemptLocalDate == decision.Date {
		decision.Outcome = OutcomeNotDue
		decision.Reason = "daily_attempt_complete"
		return decision
	}
	var hour, minute int
	if _, err := fmt.Sscanf(settings.Time, "%d:%d", &hour, &minute); err != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		decision.Outcome = OutcomeUnsupported
		decision.Reason = "invalid_schedule_time"
		return decision
	}
	start := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, loc)
	if start.Hour() != hour || start.Minute() != minute {
		decision.Outcome = OutcomeNotDue
		decision.Reason = "dst_nonexistent_local_time"
		return decision
	}
	end := start.Add(ScheduleGraceDuration)
	if now.Before(start) || !now.Before(end) {
		decision.Outcome = OutcomeNotDue
		decision.Reason = "outside_schedule_window"
		return decision
	}
	if !state.LastSuccessUTC.IsZero() && now.UTC().Sub(state.LastSuccessUTC) < SuccessCooldownDuration {
		decision.Outcome = OutcomeCooldownActive
		decision.Reason = "successful_compaction_cooldown"
		return decision
	}
	decision.Due = true
	decision.Outcome = OutcomeRunning
	decision.Reason = "scheduled_window"
	return decision
}

type Runner struct {
	Now        func() time.Time
	LoadConfig func() (*RunnerConfig, error)
}

func NewRunner() *Runner {
	return &Runner{Now: time.Now, LoadConfig: LoadRunnerConfig}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) loadConfig() (*RunnerConfig, error) {
	if r.LoadConfig != nil {
		return r.LoadConfig()
	}
	return LoadRunnerConfig()
}

func writeRunnerState(path string, state State, outcome, reason string, now time.Time) (State, error) {
	state.Version = StateVersion
	state.Outcome = outcome
	state.Reason = reason
	state.RecoveryRequired = outcome == OutcomeRecoveryRequired
	state.UpdatedUTC = now.UTC()
	state.LastObservedUTC = state.UpdatedUTC
	if err := WriteState(path, state); err != nil {
		return state, err
	}
	return state, nil
}

func (r *Runner) markRecovery(statePath string, state State, reason string, now time.Time, cause error) (State, error) {
	state.RecoveryRequired = true
	state, err := writeRunnerState(statePath, state, OutcomeRecoveryRequired, reason, now)
	log.Printf("postgres maintenance: outcome=%s reason=%s%s", OutcomeRecoveryRequired, reason, sanitizedCause(cause))
	return state, errors.Join(ErrRecoveryRequired, err, cause)
}

func sanitizedCause(err error) string {
	if err == nil {
		return ""
	}
	return " detail=" + sanitizeSubprocessOutput(err.Error())
}

func (r *Runner) Run(ctx context.Context) (State, error) {
	startedWall := time.Now()
	now := r.now()
	if runtime.GOOS != "linux" || isContainerHost() {
		return State{Version: StateVersion, Outcome: OutcomeUnsupported, Reason: "unsupported_host"}, nil
	}
	if SetupPublicationIncomplete() {
		return State{Version: StateVersion, Outcome: OutcomePreflightFailed, Reason: "setup_publication_incomplete"},
			errors.New("PostgreSQL maintenance setup publication was interrupted; re-run host setup or uninstall first")
	}
	enrollmentPath := EnrollmentPath()
	enrollment, err := ReadEnrollment(enrollmentPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return State{Version: StateVersion, Outcome: OutcomeNotConfigured, Reason: "runner_not_enrolled"}, nil
		}
		return State{Version: StateVersion, Outcome: OutcomeNotConfigured, Reason: "enrollment_invalid"}, nil
	}
	statePath := StatePath()
	state, err := ReadState(statePath)
	if err != nil {
		state = newState()
		state.EnrolledTarget = TargetKey(enrollment)
		return r.markRecovery(statePath, state, "state_missing_or_corrupt", now, err)
	}
	targetKey := TargetKey(enrollment)
	if state.EnrolledTarget == "" {
		state.EnrolledTarget = targetKey
	} else if state.EnrolledTarget != targetKey {
		return r.markRecovery(statePath, state, "state_target_mismatch", now, nil)
	}
	if state.RecoveryRequired || state.Outcome == OutcomeRecoveryRequired {
		return state, ErrRecoveryRequired
	}
	if state.Outcome == OutcomeRunning {
		if active, _, _ := MarkerContention(); active {
			return state, ErrRecoveryRequired
		}
		return r.markRecovery(statePath, state, "previous_run_interrupted", now, nil)
	}

	cfg, err := r.loadConfig()
	if err != nil {
		reason := "runner_config_invalid"
		if strings.Contains(err.Error(), "pg_repack") {
			reason = "pg_repack_tool_unavailable"
		}
		state = recordIdlePreflightFailure(ctx, statePath, enrollment, state, reason, now)
		return state, err
	}
	if !cfg.SameEndpoint(enrollment) || cfg.DataDir == "" || cfg.DataDir != enrollment.DataDir {
		state = recordIdlePreflightFailure(ctx, statePath, enrollment, state, "endpoint_or_datadir_mismatch", now)
		return state, errors.New("PostgreSQL maintenance endpoint or data directory does not match enrollment")
	}
	db, err := openInspectionDB(cfg)
	if err != nil {
		if strings.Contains(err.Error(), "restricted PostgreSQL table owner") {
			state = recordIdlePreflightFailure(ctx, statePath, enrollment, state, "privileged_role_rejected", now)
		}
		return state, fmt.Errorf("database unavailable: %w", err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return state, fmt.Errorf("database unavailable: %w", err)
	}
	defer conn.Close()

	if reason, err := verifyConnectionIdentity(ctx, conn, enrollment); err != nil {
		return state, err
	} else if reason != "" {
		state, writeErr := writeRunnerState(statePath, state, OutcomePreflightFailed, reason, now)
		return state, errors.Join(errors.New("maintenance target verification failed: "+reason), writeErr)
	}
	settings, err := readPanelSettings(ctx, conn)
	if err != nil {
		return state, err
	}
	decision := EvaluateSchedule(now, settings, state)
	if !decision.Due {
		// Verify full sandbox readiness once per enrollment (or while recovering from a failed check).
		needsSandboxCheck := state.LastObservedUTC.IsZero() ||
			state.LastObservedUTC.Before(enrollment.EnrolledUTC) ||
			state.Outcome == OutcomePreflightFailed
		sandboxReason := ""
		var sandboxErr error
		if needsSandboxCheck {
			sandboxReason, sandboxErr = verifySandboxReadiness(ctx, conn, cfg, enrollment)
		} else {
			var relOID sql.NullInt64
			err := conn.QueryRowContext(ctx, `SELECT c.oid::bigint
				FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'public' AND c.relname = 'clients'`).Scan(&relOID)
			if err != nil {
				sandboxReason, sandboxErr = "target_table_query_failed", err
			} else if !relOID.Valid || uint32(relOID.Int64) != enrollment.RelationOID {
				sandboxReason = "target_identity_mismatch"
			}
		}

		// Don't overwrite an active run or explicit recovery. A short-lived
		// shared lock lets backups coexist with an idle timer observation.
		idleCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		lock, lockErr := acquireHostLock(idleCtx, hostLockPath(enrollment.Host, enrollment.Port, enrollment.Database), false)
		if lockErr != nil {
			return state, nil
		}
		defer lock.Close()
		if SetupPublicationIncomplete() {
			return State{Version: StateVersion, Outcome: OutcomePreflightFailed, Reason: "setup_publication_incomplete"},
				errors.New("PostgreSQL maintenance setup publication was interrupted; re-run host setup or uninstall first")
		}
		if current, err := ReadState(statePath); err == nil && current.UpdatedUTC.Equal(state.UpdatedUTC) && CheckNoActiveMarkers() == nil {
			if sandboxReason != "" || sandboxErr != nil {
				if sandboxReason == "" {
					sandboxReason = "sandbox_readiness_failed"
				}
				if sandboxErr != nil {
					log.Printf("postgres maintenance: outcome=%s reason=%s detail=%s", OutcomePreflightFailed, sandboxReason, SanitizeError(sandboxErr))
				}
				updated, writeErr := writeRunnerState(statePath, current, OutcomePreflightFailed, sandboxReason, now)
				return updated, writeErr
			}
			current.LastObservedUTC = now.UTC()
			if needsSandboxCheck && current.Outcome == OutcomePreflightFailed {
				current.Outcome = OutcomeReady
				current.Reason = "sandbox_readiness_verified"
				current.UpdatedUTC = now.UTC()
			}
			err := WriteState(statePath, current)
			current.Outcome, current.Reason = decision.Outcome, decision.Reason
			return current, err
		}
		return state, nil
	}

	active, recovery, markerErr := MarkerContention()
	if recovery {
		return r.markRecovery(statePath, state, "maintenance_marker_unresolved", now, markerErr)
	}
	if active {
		state.Outcome, state.Reason = OutcomeCleanSkip, "maintenance_operation_active"
		return state, nil
	}

	lockCtx, cancelLock := context.WithTimeout(ctx, time.Duration(RepackLockWaitSeconds)*time.Second)
	hostLock, err := acquireHostLock(lockCtx, hostLockPath(enrollment.Host, enrollment.Port, enrollment.Database), true)
	if err != nil {
		cancelLock()
		if errors.Is(err, ErrMaintenanceActive) {
			state.Outcome, state.Reason = OutcomeCleanSkip, "lock_contention"
			return state, nil
		}
		return state, err
	}
	defer hostLock.Close()
	if SetupPublicationIncomplete() {
		cancelLock()
		return State{Version: StateVersion, Outcome: OutcomePreflightFailed, Reason: "setup_publication_incomplete"},
			errors.New("PostgreSQL maintenance setup publication was interrupted; re-run host setup or uninstall first")
	}
	currentState, err := ReadState(statePath)
	if err != nil || currentState != state {
		cancelLock()
		if err != nil {
			return state, err
		}
		return currentState, nil
	}

	// A substantive attempt starts once exclusive host admission is held.
	state.LastAttemptLocalDate = decision.Date
	state.LastAttemptUTC = now.UTC()
	coord, err := database.AcquirePostgresCoordination(lockCtx, cfg.DSN, true)
	cancelLock()
	if err != nil {
		if errors.Is(err, database.ErrPostgresRestorePending) {
			state, writeErr := writeRunnerState(statePath, state, OutcomePreflightFailed, "restore_pending", now)
			return state, writeErr
		}
		reason := "lock_contention"
		if !errors.Is(err, database.ErrBackupCompactionBusy) && !errors.Is(err, database.ErrMaintenanceBusy) {
			reason = "coordination_unavailable"
		}
		state, writeErr := writeRunnerState(statePath, state, OutcomeCleanSkip, reason, now)
		return state, writeErr
	}
	defer coord.Close()

	if err := coord.Check(ctx); err != nil {
		return r.markRecovery(statePath, state, "coordination_unavailable", now, err)
	}

	pre, preErr := inspectPreflight(ctx, cfg, enrollment, conn)
	state.RelationBytesBefore = pre.stats.RelationBytes
	state.ApproxFreeBytesBefore = pre.approx.FreeBytes
	state.ApproxFreePercentBefore = pre.approx.FreePercent
	state.DeadTuplesBefore = pre.stats.DeadTuples
	state.UpdatedTuplesBefore = pre.stats.UpdatedTuples
	state.HotUpdatedTuplesBefore = pre.stats.HotUpdatedTuples
	state.RelationBytesAfter = 0
	state.ApproxFreeBytesAfter = 0
	state.ApproxFreePercentAfter = 0
	if pre.outcome != "" {
		if preErr != nil {
			log.Printf("postgres maintenance: outcome=%s reason=%s detail=%s", pre.outcome, pre.reason, SanitizeError(preErr))
		}
		state, writeErr := writeRunnerState(statePath, state, pre.outcome, pre.reason, now)
		return state, writeErr
	}
	if preErr != nil {
		return state, preErr
	}

	// Settings are untrusted panel data: recheck activation immediately before launch.
	recheckCtx, cancelRecheck := context.WithTimeout(ctx, 5*time.Second)
	currentSettings, err := readPanelSettings(recheckCtx, conn)
	cancelRecheck()
	if err != nil {
		state, writeErr := writeRunnerState(statePath, state, OutcomePreflightFailed, "settings_reload_failed", now)
		return state, writeErr
	}
	if !currentSettings.Enabled {
		state, writeErr := writeRunnerState(statePath, state, OutcomeDisabled, "disabled_before_execution", now)
		return state, writeErr
	}
	if currentSettings.Time != settings.Time {
		state, writeErr := writeRunnerState(statePath, state, OutcomeCleanSkip, "schedule_changed", now)
		return state, writeErr
	}
	active, recovery, markerErr = MarkerContention()
	if recovery {
		return r.markRecovery(statePath, state, "maintenance_marker_unresolved", now, markerErr)
	}
	if active {
		state, writeErr := writeRunnerState(statePath, state, OutcomeCleanSkip, "maintenance_operation_active", now)
		return state, writeErr
	}

	opID, err := newOperationID()
	if err != nil {
		return state, err
	}
	marker, err := BeginMarker(CompactionMarkerPath(), "compaction", opID, targetKey)
	if err != nil {
		if errors.Is(err, ErrMarkerExists) {
			return r.markRecovery(statePath, state, "maintenance_marker_exists", now, err)
		}
		return state, err
	}
	defer func() { _ = marker.Abandon() }()
	state.OperationID = opID
	state.Outcome = OutcomeRunning
	state.Reason = "compaction_running"
	state.RecoveryRequired = false
	state.UpdatedUTC = now.UTC()
	if err := WriteState(statePath, state); err != nil {
		_ = marker.Complete()
		return state, err
	}
	checkCtx, cancelCheck := context.WithTimeout(context.Background(), 5*time.Second)
	coordErr := coord.Check(checkCtx)
	cancelCheck()
	if coordErr != nil {
		return r.markRecovery(statePath, state, "coordination_lost", now, coordErr)
	}

	execRes := runPgRepack(ctx, cfg, marker, hostLock)
	verifyCtx, cancelVerify := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	afterStats, afterApprox, afterFilenode, verifyReason, verifyErr := verifyAfterExecution(verifyCtx, cfg, enrollment, pre.schema, pre.catalog)
	cancelVerify()
	checkCtx, cancelCheck = context.WithTimeout(context.Background(), 5*time.Second)
	coordErr = coord.Check(checkCtx)
	cancelCheck()

	if verifyErr != nil || verifyReason != "" {
		if verifyReason == "" {
			verifyReason = "cleanup_verification_failed"
		}
		log.Printf("postgres maintenance: outcome=%s reason=%s exec_reason=%s", OutcomeRecoveryRequired, verifyReason, execRes.Reason)
		return r.markRecovery(statePath, state, verifyReason, now, verifyErr)
	}
	if coordErr != nil {
		log.Printf("postgres maintenance: coordination lost during execution: %v", coordErr)
		return r.markRecovery(statePath, state, "coordination_lost", now, coordErr)
	}
	state.RelationBytesAfter = afterStats.RelationBytes
	state.ApproxFreeBytesAfter = afterApprox.FreeBytes
	state.ApproxFreePercentAfter = afterApprox.FreePercent
	outcome, reason := OutcomeCompletedVerified, ""
	if execRes.Ok {
		rewrote := afterFilenode != 0 && afterFilenode != pre.filenode
		reclaimed := afterStats.RelationBytes < pre.stats.RelationBytes || afterApprox.FreeBytes < pre.approx.FreeBytes
		if !rewrote || !reclaimed {
			execRes.Ok = false
			if !rewrote {
				execRes.Reason = "pg_repack_no_rewrite"
			} else {
				execRes.Reason = "pg_repack_no_verified_reclaim"
			}
		}
	}
	if !execRes.Ok {
		outcome, reason = OutcomeFailedCleanupVerified, execRes.Reason
	}
	if err := marker.Complete(); err != nil {
		return r.markRecovery(statePath, state, "marker_cleanup_failed", now, err)
	}
	completedAt := r.now()
	if execRes.Ok {
		state.LastSuccessUTC = completedAt.UTC()
	}
	state, err = writeRunnerState(statePath, state, outcome, reason, completedAt)
	log.Printf("postgres maintenance: outcome=%s reason=%s exec_reason=%s relation_bytes_before=%d relation_bytes_after=%d duration_ms=%d",
		state.Outcome, state.Reason, execRes.Reason, pre.stats.RelationBytes, afterStats.RelationBytes, time.Since(startedWall).Milliseconds())
	if execRes.Output != "" && !execRes.Ok {
		log.Printf("postgres maintenance: pg_repack output: %s", execRes.Output)
	}
	return state, err
}

func newOperationID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func recordIdlePreflightFailure(ctx context.Context, statePath string, enrollment Enrollment, state State, reason string, now time.Time) State {
	idleCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	lock, err := acquireHostLock(idleCtx, hostLockPath(enrollment.Host, enrollment.Port, enrollment.Database), false)
	if err != nil {
		return state
	}
	defer lock.Close()
	if SetupPublicationIncomplete() {
		return state
	}
	current, err := ReadState(statePath)
	if err != nil || !current.UpdatedUTC.Equal(state.UpdatedUTC) || current.RecoveryRequired || CheckNoActiveMarkers() != nil {
		return state
	}
	updated, writeErr := writeRunnerState(statePath, current, OutcomePreflightFailed, reason, now)
	if writeErr != nil {
		return state
	}
	return updated
}

// verifySandboxReadiness runs bounded, non-compacting checks once per enrollment
// without scanning table bloat, altering attempt dates, or invoking pg_repack compaction.
func verifySandboxReadiness(ctx context.Context, q *sql.Conn, cfg *RunnerConfig, enrollment Enrollment) (string, error) {
	identity, reason, err := readTargetIdentity(ctx, q, cfg)
	if err != nil || reason != "" {
		if reason == "" {
			reason = "target_verification_failed"
		}
		return reason, err
	}
	if !identity.MatchesEnrollment(enrollment) {
		return "target_identity_mismatch", nil
	}
	if reason, err := verifyTargetExecutionSafety(ctx, q, enrollment.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "target_safety_query_failed"
		}
		return reason, err
	}
	if pending, err := postgresRestorePending(ctx, q); err != nil {
		return "restore_state_unverified", err
	} else if pending {
		return "restore_pending", nil
	}
	if reason, err := verifyDataDirectory(ctx, q, enrollment.DataDir); err != nil || reason != "" {
		if reason == "" {
			reason = "disk_location_unverified"
		}
		return reason, err
	}
	if reason, err := verifySandboxFilesystemAccess(ctx, q, cfg.DataDir, enrollment.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "disk_location_unverified"
		}
		return reason, err
	}
	if reason, err := checkToolAndExtensions(ctx, q, cfg, enrollment); err != nil || reason != "" {
		if reason == "" {
			reason = "tool_compatibility_unverified"
		}
		return reason, err
	}
	repackSchema, err := readRepackSchema(ctx, q)
	if err != nil {
		return "pg_repack_extension_unverified", err
	}
	if _, reason, err := inspectPgstattupleFunction(ctx, q); err != nil || reason != "" {
		if reason == "" {
			reason = "pgstattuple_approx_unavailable"
		}
		return reason, err
	}
	if reason, err := verifyRepackKey(ctx, q, enrollment.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "target_key_query_failed"
		}
		return reason, err
	}
	if reason, err := detectRepackResidue(ctx, q, repackSchema, enrollment.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "residue_query_failed"
		}
		return reason, err
	}
	return "", nil
}

func verifyConnectionIdentity(ctx context.Context, q *sql.Conn, enrollment Enrollment) (string, error) {
	var databaseName, systemID string
	var databaseOID uint32
	if err := q.QueryRowContext(ctx, `SELECT current_database(),
		(SELECT oid FROM pg_database WHERE datname = current_database()),
		(SELECT system_identifier::text FROM pg_control_system())`).Scan(
		&databaseName, &databaseOID, &systemID,
	); err != nil {
		return "database_identity_query_failed", err
	}
	if databaseName != enrollment.Database || databaseOID != enrollment.DatabaseOID || systemID != enrollment.SystemIdentifier {
		return "database_identity_mismatch", nil
	}
	return "", nil
}

func readPanelSettings(ctx context.Context, q *sql.Conn) (Settings, error) {
	tx, err := q.BeginTx(ctx, nil)
	if err != nil {
		return Settings{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('lock_timeout', '1s', true), set_config('statement_timeout', '5s', true)`); err != nil {
		return Settings{}, err
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE public.settings IN ACCESS SHARE MODE`); err != nil {
		return Settings{}, err
	}
	var tableOID uint32
	var relkind string
	var hasRules, rowSecurity, isPartition bool
	if err := tx.QueryRowContext(ctx, `SELECT c.oid, c.relkind::text, c.relhasrules, c.relrowsecurity, c.relispartition
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'settings'`).Scan(
		&tableOID, &relkind, &hasRules, &rowSecurity, &isPartition); err != nil {
		return Settings{}, err
	}
	if relkind != "r" || hasRules || rowSecurity || isPartition {
		return Settings{}, errors.New("public.settings is not a plain table")
	}
	var safeColumns int
	if err := tx.QueryRowContext(ctx, `SELECT count(*)
		FROM pg_attribute a
		JOIN pg_type t ON t.oid = a.atttypid
		WHERE a.attrelid = $1::oid AND NOT a.attisdropped AND a.attnum > 0
		  AND a.attname IN ('key', 'value')
		  AND a.attndims = 0 AND a.attgenerated = '' AND a.attidentity = ''
		  AND t.typtype = 'b' AND t.typnamespace = 'pg_catalog'::regnamespace
		  AND t.typname IN ('text', 'varchar')`, tableOID).Scan(&safeColumns); err != nil {
		return Settings{}, err
	}
	if safeColumns != 2 {
		return Settings{}, errors.New("public.settings columns are not plain text")
	}
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM public.settings WHERE key IN ($1, $2)`, EnabledSettingKey, TimeSettingKey)
	if err != nil {
		return Settings{}, err
	}
	defer rows.Close()
	values := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return Settings{}, err
		}
		values[key] = value
	}
	if err := rows.Err(); err != nil {
		return Settings{}, err
	}
	return ParseSettings(values)
}

type preflightResult struct {
	outcome  string
	reason   string
	stats    BloatStats
	approx   BloatApprox
	schema   string
	filenode int64
	catalog  targetCatalog
}

func inspectPreflight(ctx context.Context, cfg *RunnerConfig, enrollment Enrollment, q *sql.Conn) (preflightResult, error) {
	result := preflightResult{}
	identity, reason, err := readTargetIdentity(ctx, q, cfg)
	if err != nil {
		result.outcome, result.reason = OutcomePreflightFailed, reason
		return result, err
	}
	if identity.RelationOID != 0 && !identity.MatchesEnrollment(enrollment) {
		result.outcome, result.reason = OutcomePreflightFailed, "target_identity_mismatch"
		return result, nil
	}
	if reason != "" {
		result.outcome, result.reason = OutcomePreflightFailed, reason
		return result, nil
	}
	if reason, err := verifyTargetExecutionSafety(ctx, q, enrollment.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "target_safety_query_failed"
		}
		result.outcome, result.reason = OutcomePreflightFailed, reason
		return result, err
	}

	measureCtx, cancel := context.WithTimeout(ctx, DetectionTimeout)
	defer cancel()
	tx, err := q.BeginTx(measureCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		result.outcome, result.reason = OutcomePreflightFailed, "measurement_start_failed"
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ApplyReadOnlyTimeouts(measureCtx, tx, DetectionLockTimeout, DetectionTimeout); err != nil {
		result.outcome, result.reason = OutcomePreflightFailed, "timeout_config_failed"
		return result, err
	}
	stats, found, err := InspectBloatStats(measureCtx, tx)
	if err != nil {
		if IsPostgresSQLState(err, "55P03") {
			result.outcome, result.reason = OutcomeCleanSkip, "lock_timeout"
			return result, nil
		}
		if IsPostgresSQLState(err, "57014") || errors.Is(measureCtx.Err(), context.DeadlineExceeded) {
			result.outcome, result.reason = OutcomePreflightFailed, "detection_timeout"
			return result, nil
		}
		result.outcome, result.reason = OutcomePreflightFailed, "table_inspection_failed"
		return result, err
	}
	if !found {
		result.outcome, result.reason = OutcomePreflightFailed, "target_table_missing"
		return result, nil
	}
	if stats.Relkind != "r" {
		result.outcome, result.reason = OutcomePreflightFailed, "target_not_ordinary_table"
		return result, nil
	}
	result.stats = stats
	if stats.RelationBytes < AutoThresholds.MinRelationBytes {
		result.outcome, result.reason = OutcomeHealthy, "below_relation_size_threshold"
		return result, nil
	}
	approx, unverified, err := InspectBloatApprox(measureCtx, tx)
	if err != nil {
		if IsPostgresSQLState(err, "42501") {
			result.outcome, result.reason = OutcomePreflightFailed, "pgstattuple_permission_denied"
		} else if IsPostgresSQLState(err, "55P03") {
			result.outcome, result.reason = OutcomeCleanSkip, "lock_timeout"
		} else if IsPostgresSQLState(err, "57014") || errors.Is(measureCtx.Err(), context.DeadlineExceeded) {
			result.outcome, result.reason = OutcomePreflightFailed, "detection_timeout"
		} else {
			result.outcome, result.reason = OutcomePreflightFailed, "pgstattuple_approx_failed"
		}
		return result, err
	}
	if unverified != "" {
		result.outcome, result.reason = OutcomePreflightFailed, unverified
		return result, nil
	}
	result.approx = approx
	outcome, reason := ClassifyBloat(stats.RelationBytes, approx, AutoThresholds)
	if outcome == BloatHealthy {
		result.outcome, result.reason = OutcomeHealthy, reason
		return result, nil
	}

	restorePending, err := postgresRestorePending(ctx, q)
	if err != nil {
		result.outcome, result.reason = OutcomePreflightFailed, "restore_state_unverified"
		return result, err
	}
	if restorePending {
		result.outcome, result.reason = OutcomePreflightFailed, "restore_pending"
		return result, nil
	}
	if active, err := activeMaintenanceSessions(ctx, q); err != nil || active > 0 {
		if err == nil {
			result.outcome, result.reason = OutcomeCleanSkip, "external_maintenance_active"
			return result, nil
		}
		result.outcome, result.reason = OutcomePreflightFailed, "external_session_check_failed"
		return result, err
	}
	if reason, err := verifyDataDirectory(ctx, q, enrollment.DataDir); err != nil {
		result.outcome, result.reason = OutcomePreflightFailed, reason
		return result, err
	}
	if reason, err := checkToolAndExtensions(ctx, q, cfg, enrollment); err != nil || reason != "" {
		if reason == "" {
			reason = "tool_compatibility_unverified"
		}
		result.outcome, result.reason = OutcomePreflightFailed, reason
		return result, err
	}
	_, schema, extReason, err := readPgRepackExtension(ctx, q)
	if err != nil || extReason != "" {
		if extReason == "" {
			extReason = "pg_repack_extension_unverified"
		}
		result.outcome, result.reason = OutcomePreflightFailed, extReason
		return result, err
	}
	result.schema = schema
	if reason, err := verifyRepackKey(ctx, q, enrollment.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "target_key_query_failed"
		}
		result.outcome, result.reason = OutcomePreflightFailed, reason
		return result, err
	}
	if reason, err := detectRepackResidue(ctx, q, schema, enrollment.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "residue_query_failed"
		}
		result.outcome, result.reason = OutcomePreflightFailed, reason
		return result, err
	}
	if reason, err := verifyPostExecutionCatalog(ctx, q, cfg, enrollment, schema); err != nil || reason != "" {
		if reason == "" {
			reason = "target_verification_failed"
		}
		result.outcome, result.reason = OutcomePreflightFailed, reason
		return result, err
	}
	if reason, err := checkDiskHeadroom(ctx, q, cfg.DataDir, enrollment.RelationOID, stats.RelationBytes); err != nil || reason != "" {
		if reason == "" {
			reason = "disk_headroom_unverified"
		}
		result.outcome, result.reason = OutcomePreflightFailed, reason
		return result, err
	}
	filenode, err := readTableFilenode(ctx, q, enrollment.RelationOID)
	if err != nil || filenode == 0 {
		result.outcome, result.reason = OutcomePreflightFailed, "target_filenode_unverified"
		return result, err
	}
	result.filenode = filenode
	catalog, err := readTargetCatalog(ctx, q, enrollment.RelationOID)
	if err != nil {
		result.outcome, result.reason = OutcomePreflightFailed, "target_catalog_unverified"
		return result, err
	}
	result.catalog = catalog
	return result, nil
}

func verifyAfterExecution(ctx context.Context, cfg *RunnerConfig, enrollment Enrollment, schema string, before targetCatalog) (BloatStats, BloatApprox, int64, string, error) {
	db, err := openInspectionDB(cfg)
	if err != nil {
		return BloatStats{}, BloatApprox{}, 0, "cleanup_verification_unavailable", err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return BloatStats{}, BloatApprox{}, 0, "cleanup_verification_unavailable", err
	}
	defer conn.Close()
	if reason, err := verifyPostExecutionCatalog(ctx, conn, cfg, enrollment, schema); err != nil || reason != "" {
		if reason == "" {
			reason = "cleanup_verification_failed"
		}
		return BloatStats{}, BloatApprox{}, 0, reason, err
	}
	for attempt := 0; attempt < 20; attempt++ {
		active, err := activeMaintenanceSessions(ctx, conn)
		if err != nil {
			return BloatStats{}, BloatApprox{}, 0, "external_session_check_failed", err
		}
		if active == 0 {
			break
		}
		if attempt == 19 {
			return BloatStats{}, BloatApprox{}, 0, "external_maintenance_still_active", nil
		}
		select {
		case <-ctx.Done():
			return BloatStats{}, BloatApprox{}, 0, "external_session_check_timeout", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	stats, found, err := InspectBloatStats(ctx, conn)
	if err != nil {
		return BloatStats{}, BloatApprox{}, 0, "post_size_measurement_failed", err
	}
	if !found || stats.Relkind != "r" {
		return BloatStats{}, BloatApprox{}, 0, "target_table_unavailable", nil
	}
	filenode, err := readTableFilenode(ctx, conn, enrollment.RelationOID)
	if err != nil || filenode == 0 {
		return stats, BloatApprox{}, 0, "target_filenode_unverified", err
	}
	afterCatalog, err := readTargetCatalog(ctx, conn, enrollment.RelationOID)
	if err != nil {
		return stats, BloatApprox{}, filenode, "target_catalog_unverified", err
	}
	if !before.Equal(afterCatalog) {
		return stats, BloatApprox{}, filenode, "target_catalog_changed", nil
	}
	approx, unverified, err := InspectBloatApprox(ctx, conn)
	if err != nil || unverified != "" {
		if unverified == "" {
			unverified = "post_approx_measurement_failed"
		}
		return stats, BloatApprox{}, filenode, unverified, err
	}
	return stats, approx, filenode, "", nil
}
