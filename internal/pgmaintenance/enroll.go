package pgmaintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

// PrepareEnrollmentWithCoordination validates prerequisites under an already-held
// exclusive PostgreSQL coordination lease without writing live state files.
func PrepareEnrollmentWithCoordination(ctx context.Context, cfg *RunnerConfig, coordOwner database.PostgresCoordinationOwner) (Enrollment, State, error) {
	if cfg == nil {
		return Enrollment{}, State{}, errors.New("runner configuration is required")
	}
	if runtime.GOOS != "linux" || isContainerHost() {
		return Enrollment{}, State{}, errors.New("PostgreSQL maintenance is unsupported on this host")
	}
	if panelDSN := os.Getenv("XUI_PG_MAINTENANCE_PANEL_DSN"); panelDSN != "" {
		panel, err := pgx.ParseConfig(panelDSN)
		if err != nil || panel.Database != cfg.Database || panel.User != cfg.User || !sameHost(panel.Host, cfg.Host) || int(panel.Port) != cfg.Port {
			return Enrollment{}, State{}, errors.New("runner DSN must match the panel's configured endpoint and owner role")
		}
	}
	if err := checkDirectory(StateDir()); err != nil {
		return Enrollment{}, State{}, fmt.Errorf("state directory: %w", err)
	}
	if err := CheckNoActiveMarkers(); err != nil {
		return Enrollment{}, State{}, err
	}
	db, err := openInspectionDB(cfg)
	if err != nil {
		return Enrollment{}, State{}, fmt.Errorf("connect PostgreSQL: %w", err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return Enrollment{}, State{}, fmt.Errorf("connect PostgreSQL: %w", err)
	}
	defer conn.Close()
	if err := database.VerifyExclusivePostgresCoordination(ctx, conn, coordOwner); err != nil {
		return Enrollment{}, State{}, fmt.Errorf("coordinate PostgreSQL maintenance: %w", err)
	}
	identity, reason, err := readTargetIdentity(ctx, conn, cfg)
	if err != nil {
		return Enrollment{}, State{}, err
	}
	if reason != "" {
		return Enrollment{}, State{}, fmt.Errorf("target verification failed: %s", reason)
	}
	if expected := os.Getenv("XUI_PG_MAINTENANCE_SYSTEM_IDENTIFIER"); expected != "" && expected != identity.SystemIdentifier {
		return Enrollment{}, State{}, errors.New("configured data directory is not the enrolled PostgreSQL cluster")
	}
	if expected := os.Getenv("XUI_PG_MAINTENANCE_EXPECTED_TARGET"); expected != "" &&
		expected != SetupTargetKey(identity.SystemIdentifier, identity.DatabaseOID, identity.RelationOID) {
		return Enrollment{}, State{}, errors.New("PostgreSQL enrollment target changed since setup preflight")
	}
	if reason, err := verifyDataDirectory(ctx, conn, cfg.DataDir); err != nil {
		return Enrollment{}, State{}, fmt.Errorf("verify active PostgreSQL data directory (%s): %w", reason, err)
	}
	if reason, err := verifyTargetExecutionSafety(ctx, conn, identity.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "target_safety_query_failed"
		}
		return Enrollment{}, State{}, fmt.Errorf("target safety verification failed: %s", reason)
	}
	repackSchema, err := readRepackSchema(ctx, conn)
	if err != nil {
		return Enrollment{}, State{}, errors.New("pg_repack extension is not installed")
	}
	toolVersion, err := readPgToolVersion(ctx, cfg)
	if err != nil {
		return Enrollment{}, State{}, err
	}
	repackVersion, _, reason, err := readPgRepackExtension(ctx, conn)
	if err != nil || reason != "" {
		if reason == "" {
			reason = "pg_repack_extension_unavailable"
		}
		return Enrollment{}, State{}, fmt.Errorf("pg_repack extension: %s", reason)
	}
	if repackVersion != toolVersion {
		return Enrollment{}, State{}, errors.New("pg_repack client and extension versions differ")
	}
	if compareVersions(repackVersion, MinPgRepackVersion) < 0 {
		return Enrollment{}, State{}, errors.New("pg_repack version is below the supported minimum")
	}
	pgstattupleVersion, reason, err := readPgstattupleVersion(ctx, conn)
	if err != nil || reason != "" {
		if reason == "" {
			reason = "pgstattuple_unavailable"
		}
		return Enrollment{}, State{}, fmt.Errorf("pgstattuple extension: %s", reason)
	}
	if _, reason, err := inspectPgstattupleFunction(ctx, conn); err != nil || reason != "" {
		if reason == "" {
			reason = "pgstattuple_approx_unavailable"
		}
		return Enrollment{}, State{}, fmt.Errorf("pgstattuple extension: %s", reason)
	}
	if reason, err := verifyRepackKey(ctx, conn, identity.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "key_verification_failed"
		}
		return Enrollment{}, State{}, fmt.Errorf("target primary key: %s", reason)
	}
	if reason, err := detectRepackResidue(ctx, conn, repackSchema, identity.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "residue_verification_failed"
		}
		return Enrollment{}, State{}, fmt.Errorf("target maintenance residue: %s", reason)
	}
	restorePending, err := postgresRestorePending(ctx, conn)
	if err != nil {
		return Enrollment{}, State{}, fmt.Errorf("verify restore state: %w", err)
	}
	if restorePending {
		return Enrollment{}, State{}, errors.New("a PostgreSQL restore is pending")
	}
	if active, err := activeMaintenanceSessions(ctx, conn); err != nil || active > 0 {
		if err == nil {
			return Enrollment{}, State{}, errors.New("a PostgreSQL maintenance session is active")
		}
		return Enrollment{}, State{}, err
	}
	if err := CheckNoActiveMarkers(); err != nil {
		return Enrollment{}, State{}, err
	}

	enrollment := Enrollment{
		Version:            EnrollmentVersion,
		Database:           identity.Database,
		Host:               cfg.Host,
		Port:               cfg.Port,
		SystemIdentifier:   identity.SystemIdentifier,
		DatabaseOID:        identity.DatabaseOID,
		RelationOID:        identity.RelationOID,
		PgRepackVersion:    repackVersion,
		PgstattupleVersion: pgstattupleVersion,
		DataDir:            cfg.DataDir,
		EnrolledUTC:        time.Now().UTC(),
	}
	targetKey := TargetKey(enrollment)
	state := newState()
	state.EnrolledTarget = targetKey
	existing, readErr := ReadState(StatePath())
	if readErr == nil {
		if existing.RecoveryRequired || existing.Outcome == OutcomeRecoveryRequired || existing.Outcome == OutcomeRunning {
			return Enrollment{}, State{}, ErrRecoveryRequired
		}
		if existing.EnrolledTarget == targetKey {
			state.LastAttemptLocalDate = existing.LastAttemptLocalDate
			state.LastAttemptUTC = existing.LastAttemptUTC
			state.LastSuccessUTC = existing.LastSuccessUTC
			state.RelationBytesBefore = existing.RelationBytesBefore
			state.RelationBytesAfter = existing.RelationBytesAfter
			state.ApproxFreeBytesBefore = existing.ApproxFreeBytesBefore
			state.ApproxFreePercentBefore = existing.ApproxFreePercentBefore
			state.ApproxFreeBytesAfter = existing.ApproxFreeBytesAfter
			state.ApproxFreePercentAfter = existing.ApproxFreePercentAfter
			state.DeadTuplesBefore = existing.DeadTuplesBefore
			state.UpdatedTuplesBefore = existing.UpdatedTuplesBefore
			state.HotUpdatedTuplesBefore = existing.HotUpdatedTuplesBefore
			switch existing.Outcome {
			case OutcomeCompletedVerified, OutcomeCooldownActive, OutcomeHealthy, OutcomeNotDue, OutcomeReady:
				state.Outcome = existing.Outcome
				state.Reason = existing.Reason
				state.LastObservedUTC = existing.LastObservedUTC
				// Require a fresh post-enrollment sandbox observation on the next tick.
				if !state.LastObservedUTC.IsZero() && !state.LastObservedUTC.Before(enrollment.EnrolledUTC) {
					enrollment.EnrolledUTC = state.LastObservedUTC.Add(time.Nanosecond)
				}
			case OutcomePreflightFailed:
				// Retain failed status until a real sandbox observation succeeds.
				state.Outcome = existing.Outcome
				state.Reason = existing.Reason
			}
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return Enrollment{}, State{}, errors.New("existing maintenance state is corrupt; explicit recovery is required")
	}
	if err := database.VerifyExclusivePostgresCoordination(ctx, conn, coordOwner); err != nil {
		return Enrollment{}, State{}, fmt.Errorf("coordinate PostgreSQL maintenance: %w", err)
	}
	return enrollment, state, nil
}

// Enroll performs read-only prerequisites validation under host and PostgreSQL
// coordination locks and writes the protected enrollment marker and initial state.
func Enroll(ctx context.Context, cfg *RunnerConfig) (Enrollment, State, error) {
	if cfg == nil {
		return Enrollment{}, State{}, errors.New("runner configuration is required")
	}
	if runtime.GOOS != "linux" || isContainerHost() {
		return Enrollment{}, State{}, errors.New("PostgreSQL maintenance is unsupported on this host")
	}
	if err := checkDirectory(StateDir()); err != nil {
		return Enrollment{}, State{}, fmt.Errorf("state directory: %w", err)
	}
	if err := CheckNoActiveMarkers(); err != nil {
		return Enrollment{}, State{}, err
	}
	lockPath := hostLockPath(cfg.Host, cfg.Port, cfg.Database)
	_, lockErr := os.Lstat(lockPath)
	hadHostLock := !errors.Is(lockErr, os.ErrNotExist)
	var hostLock *os.File
	if hadHostLock {
		if lockErr != nil {
			return Enrollment{}, State{}, lockErr
		}
		var err error
		hostLock, err = acquireHostLock(ctx, lockPath, true)
		if err != nil {
			return Enrollment{}, State{}, err
		}
		defer func() { _ = hostLock.Close() }()
	}
	// Coordinate with pre-existing backups, restores, or migrations started before enrollment.
	coordCtx, cancelCoord := context.WithTimeout(ctx, time.Duration(RepackLockWaitSeconds)*time.Second)
	coord, err := database.AcquirePostgresCoordination(coordCtx, cfg.DSN, true)
	cancelCoord()
	if err != nil {
		return Enrollment{}, State{}, fmt.Errorf("coordinate PostgreSQL maintenance: %w", err)
	}
	defer func() { _ = coord.Close() }()

	owner, err := coord.ExclusiveOwner(ctx)
	if err != nil {
		return Enrollment{}, State{}, fmt.Errorf("coordinate PostgreSQL maintenance: %w", err)
	}
	existing, existingErr := ReadState(StatePath())
	enrollment, state, err := PrepareEnrollmentWithCoordination(ctx, cfg, owner)
	if err != nil {
		return Enrollment{}, State{}, err
	}
	if err := coord.Check(ctx); err != nil {
		return Enrollment{}, State{}, fmt.Errorf("coordinate PostgreSQL maintenance: %w", err)
	}

	createdLock := false
	if !hadHostLock {
		newLock, err := createHostLockExclusive(ctx, enrollment, -1, -1)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return Enrollment{}, State{}, errors.New("PostgreSQL enrollment changed while waiting for coordination; retry setup")
			}
			return Enrollment{}, State{}, err
		}
		hostLock = newLock
		createdLock = true
		defer func() {
			if hostLock != nil {
				_ = hostLock.Close()
			}
		}()
	}
	removeNewLockIfSafe := func() {
		if !createdLock {
			return
		}
		if _, statErr := os.Lstat(EnrollmentPath()); errors.Is(statErr, os.ErrNotExist) {
			_ = os.Remove(lockPath)
		}
	}
	if err := WriteState(StatePath(), state); err != nil {
		removeNewLockIfSafe()
		return Enrollment{}, State{}, err
	}
	if err := WriteEnrollment(EnrollmentPath(), enrollment); err != nil {
		if existingErr == nil {
			err = errors.Join(err, WriteState(StatePath(), existing))
		} else if errors.Is(existingErr, os.ErrNotExist) {
			_ = os.Remove(StatePath())
		}
		removeNewLockIfSafe()
		return Enrollment{}, State{}, err
	}
	return enrollment, state, nil
}

// Recover runs the explicit host-administrator recovery verification. Stale
// markers are removed only after target residue and active repack sessions are absent.
func Recover(ctx context.Context, cfg *RunnerConfig) (State, error) {
	if cfg == nil {
		return State{}, errors.New("runner configuration is required")
	}
	if runtime.GOOS != "linux" || isContainerHost() {
		return State{}, errors.New("PostgreSQL maintenance recovery is unsupported on this host")
	}
	enrollment, err := ReadEnrollment(EnrollmentPath())
	if err != nil {
		return State{}, err
	}
	if !cfg.SameEndpoint(enrollment) {
		return State{}, errors.New("runner DSN does not match enrollment")
	}
	state, err := ReadState(StatePath())
	if err != nil {
		state = newState()
		state.EnrolledTarget = TargetKey(enrollment)
	}
	if state.EnrolledTarget != "" && state.EnrolledTarget != TargetKey(enrollment) {
		return State{}, errors.New("maintenance state target does not match enrollment")
	}
	hostLock, err := acquireHostLock(ctx, hostLockPath(enrollment.Host, enrollment.Port, enrollment.Database), true)
	if err != nil {
		return State{}, err
	}
	defer hostLock.Close()
	status := InspectMarker(CompactionMarkerPath())
	switch status.State {
	case MarkerAbsent, MarkerStale:
	case MarkerActive:
		return State{}, ErrMaintenanceActive
	case MarkerCorrupt:
		return State{}, errors.Join(ErrRecoveryRequired, status.Err)
	}
	db, err := openInspectionDB(cfg)
	if err != nil {
		return State{}, fmt.Errorf("connect PostgreSQL: %w", err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return State{}, err
	}
	defer conn.Close()
	if reason, err := verifyConnectionIdentity(ctx, conn, enrollment); err != nil || reason != "" {
		if reason == "" {
			reason = "identity_verification_failed"
		}
		return State{}, fmt.Errorf("verify target: %s", reason)
	}
	identity, reason, err := readTargetIdentity(ctx, conn, cfg)
	if err != nil {
		return State{}, err
	}
	if reason != "" || !identity.MatchesEnrollment(enrollment) {
		if reason == "" {
			reason = "target_identity_mismatch"
		}
		return State{}, fmt.Errorf("verify target: %s", reason)
	}
	schema, err := readRepackSchema(ctx, conn)
	if err != nil {
		return State{}, err
	}
	if reason, err := detectRepackResidue(ctx, conn, schema, enrollment.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "residue_verification_failed"
		}
		return State{}, fmt.Errorf("pg_repack residue present: %s", reason)
	}
	active, err := activeMaintenanceSessions(ctx, conn)
	if err != nil {
		return State{}, err
	}
	if active > 0 {
		return State{}, ErrMaintenanceActive
	}
	if err := ClearStaleMarker(CompactionMarkerPath()); err != nil {
		return State{}, err
	}
	state.Version = StateVersion
	state.EnrolledTarget = TargetKey(enrollment)
	state.Outcome = OutcomeReady
	state.Reason = "explicit_recovery_verified"
	state.RecoveryRequired = false
	state.UpdatedUTC = time.Now().UTC()
	if err := WriteState(StatePath(), state); err != nil {
		return State{}, err
	}
	return state, nil
}
