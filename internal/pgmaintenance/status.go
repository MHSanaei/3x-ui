package pgmaintenance

import (
	"context"
	"errors"
	"os"
	"runtime"
	"time"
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
		if stateLoaded && state.EnrolledTarget == TargetKey(e) && !state.LastObservedUTC.IsZero() {
			age := time.Since(state.LastObservedUTC)
			out.RunnerObservedFresh = age >= 0 && age <= 3*time.Minute
		}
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

// VerifyEnrolledForPanel ensures the panel's active PostgreSQL target matches
// a clean, non-recovery enrollment before enabling automatic maintenance.
func VerifyEnrolledForPanel(ctx context.Context, dsn string) error {
	if runtime.GOOS != "linux" || isContainerHost() {
		return errors.New("automatic PostgreSQL maintenance is unsupported on this host")
	}
	if err := checkStateAndMarkersForSetup(); err != nil {
		return err
	}
	e, marker, err := resolvePanelTarget(ctx, dsn)
	if err != nil {
		return err
	}
	if e.Database == "" {
		return errors.New("PostgreSQL maintenance is not enrolled for this database target")
	}
	if marker.State != MarkerAbsent {
		return ErrMaintenanceActive
	}
	state, err := ReadState(StatePath())
	if err != nil {
		return errors.New("PostgreSQL maintenance runner state is missing or unreadable")
	}
	if state.EnrolledTarget != TargetKey(e) {
		return errors.New("PostgreSQL maintenance state does not match the enrolled database target")
	}
	if state.RecoveryRequired || state.Outcome == OutcomeRecoveryRequired || state.Outcome == OutcomeRunning {
		return ErrRecoveryRequired
	}
	return nil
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
