package pgmaintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

// HostStatus is the secret-free host maintenance summary for the root SSH menu.
type HostStatus struct {
	HostSupported        bool   `json:"host_supported"`
	Backend              string `json:"backend"`
	Enrolled             bool   `json:"enrolled"`
	EnrolledMatchesPanel bool   `json:"enrolled_matches_panel"`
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
	dbType, dsn, err := ReadPanelDBEnv(envPath)
	if err != nil {
		out.Backend = "unknown"
		out.PanelStatus = StatusNotConfigured
		fillStatusFailure(&out, err)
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
		out.EnrolledMatchesPanel = true
		out.RunnerObservedFresh = stateLoaded && healthyEnrollmentObservation(e, state, time.Now())
	}
	if marker.State != MarkerAbsent {
		out.MarkerState = markerStateLabel(marker.State)
	}

	session, preErr := OpenPreflightSession(ctx, dsn)
	if preErr != nil {
		fillStatusFailure(&out, preErr)
	} else {
		out.PreflightOK = true
		if session.HasSettings {
			out.SettingEnabled = session.Settings.Enabled
			out.ScheduleTime = session.Settings.Time
			decision := EvaluateSchedule(time.Now(), session.Settings, state)
			out.ScheduleDueNow = decision.Due
		}
		session.Close()
	}
	out.PanelStatus = PanelStatus(out.SettingEnabled, true, dsn)
	return out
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
