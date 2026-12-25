package pgmaintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

// HostStatus is the secret-free host maintenance summary for the root SSH menu.
type HostStatus struct {
	HostSupported        bool   `json:"host_supported"`
	Backend              string `json:"backend"`
	Enrolled             bool   `json:"enrolled"`
	EnrolledMatchesDB    bool   `json:"enrolled_matches_db"`
	EnrolledMatchesPanel bool   `json:"enrolled_matches_panel"`
	EnrollmentHealthy    bool   `json:"enrollment_healthy"`
	EnrolledDatabase     string `json:"enrolled_database,omitempty"`
	EnrolledPort         int    `json:"enrolled_port,omitempty"`
	EnrolledDataDir      string `json:"enrolled_data_dir,omitempty"`
	PgRepackVersion      string `json:"pg_repack_version,omitempty"`
	PgstattupleVersion   string `json:"pgstattuple_version,omitempty"`
	SettingEnabled       bool   `json:"setting_enabled"`
	ScheduleTime         string `json:"schedule_time"`
	ScheduleDueNow       bool   `json:"schedule_due_now"`
	PanelStatus          string `json:"panel_status"`
	RunnerObservedFresh  bool   `json:"runner_observed_fresh"`
	LastObservedUTC      string `json:"last_observed_utc,omitempty"`
	LastSuccessUTC       string `json:"last_success_utc,omitempty"`
	LastOutcome          string `json:"last_outcome,omitempty"`
	LastReason           string `json:"last_reason,omitempty"`
	MarkerState          string `json:"marker_state"`
	RecoveryRequired     bool   `json:"recovery_required"`
	PreflightOK          bool   `json:"preflight_ok"`
	PreflightReason      string `json:"preflight_reason,omitempty"`
	PreflightGuidance    string `json:"preflight_guidance,omitempty"`
}

// InspectHostStatus reports safe host setup, enrollment, and readiness facts
// without exposing credentials or mutating state.
func InspectHostStatus(ctx context.Context, envPath string) HostStatus {
	dbType, dsn, err := ReadPanelDBEnv(envPath)
	return InspectHostStatusWithConfig(ctx, dbType, dsn, err)
}

// InspectHostStatusWithConfig evaluates host status against an already-verified effective panel DB config.
func InspectHostStatusWithConfig(ctx context.Context, dbType, dsn string, cfgErr error) HostStatus {
	out := HostStatus{
		HostSupported: runtime.GOOS == "linux" && !isContainerHost(),
		ScheduleTime:  DefaultTime,
		PanelStatus:   StatusDisabled,
		MarkerState:   markerStateLabel(InspectMarker(CompactionMarkerPath()).State),
	}
	if !out.HostSupported {
		out.PanelStatus = StatusUnsupported
		out.PreflightReason = "unsupported_host"
		out.PreflightGuidance = "automatic PostgreSQL maintenance is supported only on non-container Linux Debian/Ubuntu hosts with systemd"
		return out
	}
	if cfgErr != nil {
		out.Backend = "unknown"
		out.PanelStatus = StatusNotConfigured
		fillStatusFailure(&out, cfgErr)
		return out
	}
	out.Backend = dbType
	if dbType != "postgres" {
		out.PanelStatus = StatusUnsupported
		out.PreflightReason = "panel_not_postgres"
		out.PreflightGuidance = "panel is configured for " + dbType + "; automatic PostgreSQL maintenance applies only to local PostgreSQL backends"
		return out
	}
	if enrollment, err := ReadEnrollment(EnrollmentPath()); err == nil {
		out.Enrolled = true
		out.EnrolledDatabase = enrollment.Database
		out.EnrolledPort = enrollment.Port
		out.EnrolledDataDir = enrollment.DataDir
		out.PgRepackVersion = enrollment.PgRepackVersion
		out.PgstattupleVersion = enrollment.PgstattupleVersion
	}
	var state State
	stateLoaded := false
	if s, err := ReadState(StatePath()); err == nil {
		state = s
		stateLoaded = true
		out.LastOutcome = s.Outcome
		out.LastReason = s.Reason
		out.RecoveryRequired = s.RecoveryRequired || s.Outcome == OutcomeRecoveryRequired
		if !s.LastObservedUTC.IsZero() {
			out.LastObservedUTC = s.LastObservedUTC.UTC().Format(time.RFC3339)
		}
		if !s.LastSuccessUTC.IsZero() {
			out.LastSuccessUTC = s.LastSuccessUTC.UTC().Format(time.RFC3339)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		out.RecoveryRequired = true
	}

	e, marker, targetErr := resolvePanelTarget(ctx, dsn)
	if targetErr != nil {
		out.RecoveryRequired = true
	} else if e.Database != "" {
		out.EnrolledMatchesDB = true
	}
	if marker.State != MarkerAbsent {
		out.MarkerState = markerStateLabel(marker.State)
	}

	var currentRelOID uint32
	session, preErr := OpenPreflightSession(ctx, dsn)
	if preErr != nil {
		fillStatusFailure(&out, preErr)
		// Report stored switch and current clients relation independently of preflight failures.
		if fbSettings, hasSettings, fbRelOID := readStatusFallbackSettingsAndRelOID(ctx, dsn); hasSettings || fbRelOID != 0 {
			if hasSettings {
				out.SettingEnabled = fbSettings.Enabled
				out.ScheduleTime = fbSettings.Time
				out.ScheduleDueNow = EvaluateSchedule(time.Now(), fbSettings, state).Due
			}
			currentRelOID = fbRelOID
		}
	} else {
		out.PreflightOK = true
		currentRelOID = session.RelationOID
		if session.HasSettings {
			out.SettingEnabled = session.Settings.Enabled
			out.ScheduleTime = session.Settings.Time
			decision := EvaluateSchedule(time.Now(), session.Settings, state)
			out.ScheduleDueNow = decision.Due
		}
		session.Close()
	}

	if SetupPublicationIncomplete() {
		out.PreflightOK = false
		out.PreflightReason = "setup_publication_incomplete"
		out.PreflightGuidance = "a previous maintenance setup publication was interrupted or rolled back incompletely; inspect backups in " + StateDir() + " and re-run setup or uninstall explicitly"
		out.RunnerObservedFresh = false
		out.EnrollmentHealthy = false
		out.PanelStatus = StatusNotConfigured
		if !out.SettingEnabled {
			out.PanelStatus = StatusDisabled
		}
		return out
	}
	if out.EnrolledMatchesDB && !out.RecoveryRequired && currentRelOID != 0 && currentRelOID == e.RelationOID {
		out.EnrolledMatchesPanel = true
		out.RunnerObservedFresh = stateLoaded && healthyEnrollmentObservation(e, state, time.Now())
		out.EnrollmentHealthy = out.RunnerObservedFresh && out.PreflightOK
	}
	out.PanelStatus = PanelStatus(out.SettingEnabled, true, dsn)
	if out.SettingEnabled && out.EnrolledMatchesDB && !out.EnrolledMatchesPanel && out.PanelStatus == StatusReady {
		out.PanelStatus = StatusSkipped
	}
	return out
}

func readStatusFallbackSettingsAndRelOID(ctx context.Context, dsn string) (Settings, bool, uint32) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return Settings{}, false, 0
	}
	cfg.RuntimeParams["application_name"] = "3x-ui-pg-maint-status"
	cfg.RuntimeParams["search_path"] = "pg_catalog, pg_temp"
	cfg.ConnectTimeout = 3 * time.Second
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(readCtx)
	if err != nil {
		return Settings{}, false, 0
	}
	defer func() { _ = conn.Close() }()
	var settings Settings
	hasSettings := false
	if s, err := readPanelSettings(readCtx, conn); err == nil {
		settings = s
		hasSettings = true
	}
	var relOID sql.NullInt64
	if err := conn.QueryRowContext(readCtx, `SELECT c.oid::bigint
		FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'clients'`).Scan(&relOID); err == nil && relOID.Valid && relOID.Int64 > 0 {
		return settings, hasSettings, uint32(relOID.Int64)
	}
	return settings, hasSettings, 0
}

func SetupTargetKey(systemID string, databaseOID, relationOID uint32) string {
	return fmt.Sprintf("%s:%d:%d", systemID, databaseOID, relationOID)
}

func healthyEnrollmentObservation(e Enrollment, state State, now time.Time) bool {
	if state.RecoveryRequired || state.EnrolledTarget != TargetKey(e) || state.LastObservedUTC.IsZero() ||
		state.LastObservedUTC.Before(e.EnrolledUTC) || state.LastObservedUTC.After(now) || now.Sub(state.LastObservedUTC) > 3*time.Minute {
		return false
	}
	switch state.Outcome {
	case OutcomeReady, OutcomeNotDue, OutcomeHealthy, OutcomeCooldownActive, OutcomeCompletedVerified:
		return true
	}
	return false
}

// WithVerifiedEnrollment holds the runner and database guards across activation.
func WithVerifiedEnrollment(ctx context.Context, dsn, expectedTarget string, activate func() error) error {
	if runtime.GOOS != "linux" || isContainerHost() {
		return errors.New("automatic PostgreSQL maintenance is unsupported on this host")
	}
	if SetupPublicationIncomplete() {
		return errors.New("PostgreSQL maintenance setup publication is incomplete; re-run host setup or uninstall before enabling")
	}
	e, _, err := resolvePanelTarget(ctx, dsn)
	if err != nil {
		return err
	}
	if e.Database == "" {
		return errors.New("PostgreSQL maintenance is not enrolled for this database target")
	}
	if expectedTarget != "" && expectedTarget != SetupTargetKey(e.SystemIdentifier, e.DatabaseOID, e.RelationOID) {
		return errors.New("enrollment no longer matches setup preflight")
	}
	host, err := acquireHostLock(ctx, hostLockPath(e.Host, e.Port, e.Database), true)
	if err != nil {
		return err
	}
	defer host.Close()
	coord, err := database.AcquirePostgresCoordination(ctx, dsn, true)
	if err != nil {
		return err
	}
	defer coord.Close()
	current, err := ReadEnrollment(EnrollmentPath())
	if err != nil || current != e {
		return errors.New("PostgreSQL maintenance enrollment changed before activation")
	}
	if SetupPublicationIncomplete() {
		return errors.New("PostgreSQL maintenance setup publication is incomplete; re-run host setup or uninstall before enabling")
	}
	if err := checkStateAndMarkersForSetup(); err != nil {
		return err
	}
	state, err := ReadState(StatePath())
	if err != nil || !healthyEnrollmentObservation(e, state, time.Now()) {
		return errors.New("PostgreSQL maintenance requires a fresh healthy observation for this enrollment")
	}
	session, err := OpenPreflightSession(ctx, dsn)
	if err != nil {
		return err
	}
	defer session.Close()
	identity, reason, err := readTargetIdentity(ctx, session.conn, session.Config)
	if err != nil || reason != "" || !identity.MatchesEnrollment(e) {
		return errors.New("PostgreSQL clients relation or server no longer matches enrollment")
	}
	if pending, err := postgresRestorePending(ctx, session.conn); err != nil || pending {
		return errors.New("PostgreSQL restore is pending or its state could not be verified")
	}
	if reason, err := verifyDataDirectory(ctx, session.conn, e.DataDir); err != nil || reason != "" {
		return errors.New("PostgreSQL data directory no longer matches enrollment")
	}
	repack, _, reason, err := readPgRepackExtension(ctx, session.conn)
	if err != nil || reason != "" || repack != e.PgRepackVersion {
		return errors.New("pg_repack extension no longer matches enrollment")
	}
	tuple, reason, err := readPgstattupleVersion(ctx, session.conn)
	if err != nil || reason != "" || tuple != e.PgstattupleVersion {
		return errors.New("pgstattuple extension no longer matches enrollment")
	}
	if _, reason, err := inspectPgstattupleFunction(ctx, session.conn); err != nil || reason != "" {
		return errors.New("pgstattuple privileges could not be verified")
	}
	if err := coord.Check(ctx); err != nil {
		return err
	}
	if SetupPublicationIncomplete() {
		return errors.New("PostgreSQL maintenance setup publication is incomplete; re-run host setup or uninstall before enabling")
	}
	return activate()
}

func fillStatusFailure(out *HostStatus, err error) {
	var se *SetupError
	if errors.As(err, &se) {
		out.PreflightReason = se.Reason
		out.PreflightGuidance = se.Guidance
		return
	}
	out.PreflightReason = "preflight_failed"
	out.PreflightGuidance = SanitizeError(err)
}

func markerStateLabel(state MarkerState) string {
	switch state {
	case MarkerAbsent:
		return "absent"
	case MarkerActive:
		return "active"
	case MarkerStale:
		return "stale"
	case MarkerCorrupt:
		return "corrupt"
	default:
		return "unknown"
	}
}
