package pgmaintenance

import (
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

	DefaultStateDir     = "/etc/3x-ui/postgres-maintenance"
	DefaultBackupMarker = "/var/lib/3x-ui-postgres-maintenance/backup.operation"

	EnrollmentFileName = "enrollment.json"
	StateFileName      = "state.json"
	CompactionMarker   = "compaction.operation"

	StateVersion      = 1
	EnrollmentVersion = 1

	MinPostgresMajor = 16
	MaxPostgresMajor = 18

	// Supported pg_repack minimum; the extension and client must match exactly.
	MinPgRepackVersion = "1.5.0"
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
	ErrMaintenanceActive = errors.New("PostgreSQL maintenance or backup operation is active or unresolved")
	ErrRecoveryRequired  = errors.New("PostgreSQL maintenance recovery is required")
	ErrNotConfigured     = errors.New("PostgreSQL maintenance runner is not enrolled")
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

func SettingsMap(settings Settings) map[string]string {
	return map[string]string{
		EnabledSettingKey: strconv.FormatBool(settings.Enabled),
		TimeSettingKey:    settings.Time,
	}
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

func BackupMarkerPath() string {
	if path := strings.TrimSpace(os.Getenv("XUI_PG_MAINTENANCE_BACKUP_MARKER")); path != "" {
		return path
	}
	if strings.TrimSpace(os.Getenv("XUI_PG_MAINTENANCE_STATE_DIR")) != "" {
		return filepath.Join(StateDir(), "backup.operation")
	}
	return DefaultBackupMarker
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

// PanelStatus derives the read-only settings status from enrollment and state files.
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

func PanelStatus(enabled, postgres bool) string {
	if !enabled {
		return StatusDisabled
	}
	if !postgres || runtime.GOOS != "linux" || isContainerHost() {
		return StatusUnsupported
	}
	if _, err := ReadEnrollment(EnrollmentPath()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return StatusNotConfigured
		}
		return StatusNotConfigured
	}
	state, err := ReadState(StatePath())
	if err != nil || state.RecoveryRequired || state.Outcome == OutcomeRecoveryRequired {
		return StatusRecoveryRequired
	}
	switch state.Outcome {
	case OutcomeRunning:
		return StatusRunning
	case OutcomeCompletedVerified, OutcomeCooldownActive:
		return StatusLastRunSuccess
	case OutcomeHealthy, OutcomeNotDue, OutcomeReady:
		return StatusReady
	default:
		return StatusSkipped
	}
}
