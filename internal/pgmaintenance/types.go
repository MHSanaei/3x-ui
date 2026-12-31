package pgmaintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	EnabledSettingKey = "postgresAutoMaintenanceEnabled"
	TimeSettingKey    = "postgresAutoMaintenanceTime"
	DefaultTime       = "03:00"

	DefaultStateDir = "/etc/3x-ui/postgres-maintenance"

	EnrollmentFileName     = "enrollment.json"
	StateFileName          = "state.json"
	CompactionMarker       = "compaction.operation"
	SetupPublicationMarker = "publication.in_progress"

	StateVersion      = 1
	EnrollmentVersion = 1

	MinPostgresMajor = 16
	MaxPostgresMajor = 18

	// Supported pg_repack minimum; the extension and client must match exactly.
	MinPgRepackVersion = "1.5.3"
)

const (
	OutcomeDisabled              = "disabled"
	OutcomeNotConfigured         = "not_configured"
	OutcomeUnsupported           = "unsupported"
	OutcomeReady                 = "ready"
	OutcomeNotDue                = "not_due"
	OutcomeHealthy               = "healthy"
	OutcomeCooldownActive        = "cooldown_active"
	OutcomeRunning               = "running"
	OutcomeCompletedVerified     = "completed_verified"
	OutcomeCleanSkip             = "clean_skip"
	OutcomePreflightFailed       = "preflight_failed"
	OutcomeFailedCleanupVerified = "failed_cleanup_verified"
	OutcomeRecoveryRequired      = "recovery_required"
)

const (
	StatusDisabled         = "disabled"
	StatusReady            = "ready"
	StatusNotConfigured    = "not_configured"
	StatusUnsupported      = "unsupported"
	StatusRunning          = "running"
	StatusSkipped          = "skipped"
	StatusLastRunSuccess   = "last_run_successful"
	StatusRecoveryRequired = "recovery_required"
)

var (
	ErrMarkerExists      = errors.New("PostgreSQL maintenance marker already exists")
	ErrMaintenanceActive = errors.New("PostgreSQL maintenance is active or unresolved")
	ErrRecoveryRequired  = errors.New("PostgreSQL maintenance recovery is required")
)

var maintenanceTimePattern = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// Settings is the untrusted activation and schedule portion read from panel settings.
type Settings struct {
	Enabled bool
	Time    string
}

// ParseSettings resolves missing settings to disabled and 03:00.
func ParseSettings(values map[string]string) (Settings, error) {
	settings := Settings{Enabled: false, Time: DefaultTime}
	if raw, ok := values[EnabledSettingKey]; ok {
		if raw != "" {
			switch raw {
			case "true":
				settings.Enabled = true
			case "false":
				settings.Enabled = false
			default:
				return Settings{}, fmt.Errorf("invalid %s boolean", EnabledSettingKey)
			}
		}
	}
	if raw, ok := values[TimeSettingKey]; ok && raw != "" {
		settings.Time = raw
	}
	if err := ValidateTime(settings.Time); err != nil {
		return Settings{}, err
	}
	return settings, nil
}

func ValidateTime(value string) error {
	if !maintenanceTimePattern.MatchString(value) {
		return errors.New("PostgreSQL maintenance time must be HH:mm in 24-hour format")
	}
	return nil
}

// Enrollment records the host administrator's trusted target identity and
// expected extension/tool versions. It contains no credentials or file paths.
type Enrollment struct {
	Version            int       `json:"version"`
	Database           string    `json:"database"`
	Host               string    `json:"host"`
	Port               int       `json:"port"`
	SystemIdentifier   string    `json:"system_identifier"`
	DatabaseOID        uint32    `json:"database_oid"`
	RelationOID        uint32    `json:"relation_oid"`
	PgRepackVersion    string    `json:"pg_repack_version"`
	PgstattupleVersion string    `json:"pgstattuple_version"`
	DataDir            string    `json:"data_directory,omitempty"`
	EnrolledUTC        time.Time `json:"enrolled_utc"`
}

func (e Enrollment) Validate() error {
	if e.Version != EnrollmentVersion {
		return errors.New("unsupported enrollment version")
	}
	if strings.TrimSpace(e.Database) == "" || strings.TrimSpace(e.Host) == "" || e.Port <= 0 || e.Port > 65535 {
		return errors.New("enrollment target is incomplete")
	}
	if e.SystemIdentifier == "" || e.DatabaseOID == 0 || e.RelationOID == 0 {
		return errors.New("enrollment identity is incomplete")
	}
	if !IsSocketHost(e.Host) && !isLocalPostgresHost(e.Host) {
		return errors.New("enrollment host is not local")
	}
	if IsSocketHost(e.Host) && (path.Clean(e.Host) != e.Host || strings.ContainsAny(e.Host, "\x00\r\n")) {
		return errors.New("enrollment socket directory is not normalized")
	}
	if e.PgRepackVersion == "" || e.PgstattupleVersion == "" {
		return errors.New("enrollment extension versions are incomplete")
	}
	return nil
}

// State is the bounded authoritative runner state stored on the host.
type State struct {
	Version                 int       `json:"version"`
	EnrolledTarget          string    `json:"enrolled_target,omitempty"`
	LastAttemptLocalDate    string    `json:"last_attempt_local_date,omitempty"`
	LastAttemptUTC          time.Time `json:"last_attempt_utc,omitempty"`
	LastObservedUTC         time.Time `json:"last_observed_utc,omitempty"`
	LastSuccessUTC          time.Time `json:"last_success_utc,omitempty"`
	Outcome                 string    `json:"outcome,omitempty"`
	Reason                  string    `json:"reason,omitempty"`
	RelationBytesBefore     int64     `json:"relation_bytes_before,omitempty"`
	RelationBytesAfter      int64     `json:"relation_bytes_after,omitempty"`
	ApproxFreeBytesBefore   int64     `json:"approx_free_bytes_before,omitempty"`
	ApproxFreePercentBefore float64   `json:"approx_free_percent_before,omitempty"`
	ApproxFreeBytesAfter    int64     `json:"approx_free_bytes_after,omitempty"`
	ApproxFreePercentAfter  float64   `json:"approx_free_percent_after,omitempty"`
	DeadTuplesBefore        int64     `json:"dead_tuples_before,omitempty"`
	UpdatedTuplesBefore     int64     `json:"updated_tuples_before,omitempty"`
	HotUpdatedTuplesBefore  int64     `json:"hot_updated_tuples_before,omitempty"`
	OperationID             string    `json:"operation_id,omitempty"`
	RecoveryRequired        bool      `json:"recovery_required,omitempty"`
	UpdatedUTC              time.Time `json:"updated_utc,omitempty"`
}

func newState() State {
	return State{Version: StateVersion, Outcome: OutcomeReady, UpdatedUTC: time.Now().UTC()}
}

func (s State) Validate() error {
	if s.Version != StateVersion {
		return errors.New("unsupported state version")
	}
	if s.Outcome == "" {
		return errors.New("state outcome is missing")
	}
	return nil
}

func StateDir() string {
	if dir := strings.TrimSpace(os.Getenv("XUI_PG_MAINTENANCE_STATE_DIR")); dir != "" {
		return dir
	}
	return DefaultStateDir
}

func CompactionMarkerPath() string {
	return filepath.Join(StateDir(), CompactionMarker)
}

func EnrollmentPath() string {
	return filepath.Join(StateDir(), EnrollmentFileName)
}

func StatePath() string {
	return filepath.Join(StateDir(), StateFileName)
}

func SetupPublicationMarkerPath() string {
	return filepath.Join(StateDir(), SetupPublicationMarker)
}

// SetupPublicationIncomplete reports whether a previous root setup publication
// was interrupted, failed closed, or cannot be verified absent.
func SetupPublicationIncomplete() bool {
	_, err := os.Lstat(SetupPublicationMarkerPath())
	return !errors.Is(err, os.ErrNotExist)
}

func TargetKey(e Enrollment) string {
	return e.SystemIdentifier + ":" + strconv.FormatUint(uint64(e.DatabaseOID), 10)
}

// KnownOutcomes is the fixed outcome set allowed in authoritative state.
var KnownOutcomes = []string{
	OutcomeDisabled, OutcomeNotConfigured, OutcomeUnsupported, OutcomeReady, OutcomeNotDue,
	OutcomeHealthy, OutcomeCooldownActive, OutcomeRunning, OutcomeCompletedVerified,
	OutcomeCleanSkip, OutcomePreflightFailed, OutcomeFailedCleanupVerified, OutcomeRecoveryRequired,
}

func ValidOutcome(outcome string) bool {
	return slices.Contains(KnownOutcomes, outcome)
}

func IsSocketHost(host string) bool {
	return strings.HasPrefix(host, "/")
}

func isContainerHost() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return true
	}
	data, err := os.ReadFile("/run/systemd/container")
	if err != nil {
		return false
	}
	switch strings.TrimSpace(string(data)) {
	case "docker", "podman", "lxc", "lxc-libvirt", "systemd-nspawn":
		return true
	default:
		return false
	}
}

// PanelStatus reports only observations for the configured database.
func PanelStatus(enabled, postgres bool, dsn string) string {
	if !postgres || runtime.GOOS != "linux" || isContainerHost() {
		if !enabled {
			return StatusDisabled
		}
		return StatusUnsupported
	}
	if SetupPublicationIncomplete() {
		if !enabled {
			return StatusDisabled
		}
		return StatusNotConfigured
	}
	e, marker, err := resolvePanelTarget(context.Background(), dsn)
	if err != nil {
		return StatusRecoveryRequired
	}
	if e.Database == "" {
		if !enabled {
			return StatusDisabled
		}
		return StatusNotConfigured
	}
	return enrolledPanelStatus(enabled, TargetKey(e), marker)
}

func enrolledPanelStatus(enabled bool, target string, marker MarkerStatus) string {
	state, err := ReadState(StatePath())
	if marker.State == MarkerActive {
		return StatusRunning
	}
	if marker.State != MarkerAbsent || err != nil || state.EnrolledTarget != target ||
		state.RecoveryRequired || state.Outcome == OutcomeRecoveryRequired || state.Outcome == OutcomeRunning {
		return StatusRecoveryRequired
	}
	if !enabled {
		return StatusDisabled
	}
	age := time.Since(state.LastObservedUTC)
	if state.LastObservedUTC.IsZero() || age < 0 || age > 3*time.Minute {
		return StatusNotConfigured
	}
	switch state.Outcome {
	case OutcomeCompletedVerified, OutcomeCooldownActive:
		return StatusLastRunSuccess
	case OutcomeHealthy, OutcomeNotDue, OutcomeReady:
		return StatusReady
	default:
		return StatusSkipped
	}
}
