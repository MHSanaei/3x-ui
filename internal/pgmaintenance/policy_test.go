package pgmaintenance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseSettingsDefaultsAndValidation(t *testing.T) {
	settings, err := ParseSettings(nil)
	if err != nil || settings.Enabled || settings.Time != DefaultTime {
		t.Fatalf("missing settings = %+v, %v; want disabled/03:00", settings, err)
	}
	settings, err = ParseSettings(map[string]string{
		EnabledSettingKey: "true",
		TimeSettingKey:    "23:59",
	})
	if err != nil || !settings.Enabled || settings.Time != "23:59" {
		t.Fatalf("valid settings = %+v, %v", settings, err)
	}
	for _, value := range []string{"24:00", "-1:00", "3:00", "03:60", "03:00;rm", "03:00 ", " 03:00", "", "abc"} {
		t.Run(value, func(t *testing.T) {
			if _, err := ParseSettings(map[string]string{TimeSettingKey: value}); err == nil && value != "" {
				t.Fatalf("accepted invalid time %q", value)
			}
			if value == "" {
				if _, err := ParseSettings(map[string]string{TimeSettingKey: value}); err != nil {
					t.Fatalf("empty stored time should default, got %v", err)
				}
			}
		})
	}
	if _, err := ParseSettings(map[string]string{EnabledSettingKey: "yes"}); err == nil {
		t.Fatal("accepted invalid boolean")
	}
}

func TestEvaluateScheduleDailyWindowAttemptsAndCooldown(t *testing.T) {
	loc := time.Local
	day := time.Date(2026, 12, 23, 0, 0, 0, 0, loc)
	settings := Settings{Enabled: true, Time: "03:00"}

	decision := EvaluateSchedule(day.Add(2*time.Hour+59*time.Minute), settings, State{})
	if decision.Due || decision.Reason != "outside_schedule_window" {
		t.Fatalf("before window = %+v", decision)
	}
	decision = EvaluateSchedule(day.Add(3*time.Hour+2*time.Minute), settings, State{})
	if !decision.Due || decision.Date != "2026-12-23" {
		t.Fatalf("inside window = %+v", decision)
	}
	decision = EvaluateSchedule(day.Add(3*time.Hour+5*time.Minute), settings, State{})
	if decision.Due || decision.Reason != "outside_schedule_window" {
		t.Fatalf("grace end = %+v", decision)
	}
	attempted := State{LastAttemptLocalDate: "2026-12-23"}
	decision = EvaluateSchedule(day.Add(3*time.Hour+1*time.Minute), settings, attempted)
	if decision.Due || decision.Reason != "daily_attempt_complete" {
		t.Fatalf("second attempt = %+v", decision)
	}
	decision = EvaluateSchedule(day.Add(24*time.Hour+3*time.Hour), settings, attempted)
	if !decision.Due {
		t.Fatalf("next day = %+v, want due", decision)
	}
	// A changed time later today takes effect without catching up a missed window.
	changed := Settings{Enabled: true, Time: "10:00"}
	decision = EvaluateSchedule(day.Add(10*time.Hour+1*time.Minute), changed, State{})
	if !decision.Due {
		t.Fatalf("changed time = %+v, want due", decision)
	}
	decision = EvaluateSchedule(day.Add(3*time.Hour+6*time.Minute), changed, State{})
	if decision.Due || decision.Reason != "outside_schedule_window" {
		t.Fatalf("no daytime catch-up = %+v", decision)
	}
	disabled := Settings{Enabled: false, Time: "03:00"}
	if decision := EvaluateSchedule(day.Add(3*time.Hour), disabled, State{}); decision.Due || decision.Outcome != OutcomeDisabled {
		t.Fatalf("disabled = %+v", decision)
	}

	success := day.Add(3 * time.Hour).UTC()
	decision = EvaluateSchedule(day.Add(6*24*time.Hour+3*time.Hour), settings, State{LastSuccessUTC: success})
	if decision.Due || decision.Outcome != OutcomeCooldownActive {
		t.Fatalf("inside cooldown = %+v", decision)
	}
	decision = EvaluateSchedule(day.Add(7*24*time.Hour+3*time.Hour), settings, State{LastSuccessUTC: success})
	if !decision.Due {
		t.Fatalf("cooldown elapsed = %+v, want due", decision)
	}
}

func TestEvaluateScheduleDSTGapAndRepeatedHour(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	spring := time.Date(2026, 3, 8, 0, 0, 0, 0, loc)
	gap := Settings{Enabled: true, Time: "02:30"}
	for _, now := range []time.Time{
		spring.Add(1*time.Hour + 30*time.Minute),
		spring.Add(2*time.Hour + 30*time.Minute),
		spring.Add(3*time.Hour + 30*time.Minute),
	} {
		if decision := EvaluateSchedule(now, gap, State{}); decision.Due || decision.Reason != "dst_nonexistent_local_time" {
			t.Fatalf("DST gap at %v = %+v, want skipped", now, decision)
		}
	}
	fallFirst := time.Date(2026, 11, 1, 1, 30, 0, 0, loc)
	fallSecond := fallFirst.Add(time.Hour)
	ambiguous := Settings{Enabled: true, Time: "01:30"}
	firstDecision := EvaluateSchedule(fallFirst, ambiguous, State{})
	secondDecision := EvaluateSchedule(fallSecond, ambiguous, State{})
	dueCount := 0
	if firstDecision.Due {
		dueCount++
	}
	if secondDecision.Due {
		dueCount++
	}
	if dueCount != 1 {
		t.Fatalf("ambiguous hour decided due %d times: first=%+v second=%+v", dueCount, firstDecision, secondDecision)
	}
}

func TestStateAndMarkers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(StateDirEnv, dir)
	statePath := StatePath()
	state := newState()
	state.EnrolledTarget = "sys:1"
	if err := WriteState(statePath, state); err != nil {
		t.Fatal(err)
	}
	read, err := ReadState(statePath)
	if err != nil || read.Outcome != OutcomeReady || read.EnrolledTarget != "sys:1" {
		t.Fatalf("read state = %+v, %v", read, err)
	}
	if err := os.WriteFile(statePath, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadState(statePath); err == nil {
		t.Fatal("corrupt state was accepted")
	}
	symlinkTarget := filepath.Join(dir, "target")
	if err := os.WriteFile(symlinkTarget, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(dir, "state-link.json")
	if err := os.Symlink(symlinkTarget, symlinkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := ReadState(symlinkPath); err == nil {
		t.Fatal("state symlink was accepted")
	}
	if err := WriteState(symlinkPath, state); err == nil {
		t.Fatal("state write followed a symlink")
	}

	markerPath := CompactionMarkerPath()
	marker, err := BeginMarker(markerPath, "compaction", "op-1", "sys:1")
	if err != nil {
		t.Fatal(err)
	}
	if status := InspectMarker(markerPath); status.State != MarkerActive || status.Info.OperationID != "op-1" {
		t.Fatalf("active marker = %+v", status)
	}
	if _, err := BeginMarker(markerPath, "compaction", "op-2", "sys:1"); err == nil {
		t.Fatal("second marker creation succeeded while active")
	}
	if err := CheckNoActiveMarkers(); err == nil {
		t.Fatal("active marker was not reported")
	}
	if err := marker.Complete(); err != nil {
		t.Fatal(err)
	}
	if status := InspectMarker(markerPath); status.State != MarkerAbsent {
		t.Fatalf("after complete = %+v", status)
	}
	if err := os.WriteFile(markerPath, []byte(`{"version":1,"kind":"compaction","operation_id":"op"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if status := InspectMarker(markerPath); status.State != MarkerStale {
		t.Fatalf("stale marker = %+v", status)
	}
	active, recovery, _ := MarkerContention()
	if active || !recovery {
		t.Fatalf("contention active=%t recovery=%t, want false/true", active, recovery)
	}
	if err := ClearStaleMarker(markerPath); err != nil {
		t.Fatal(err)
	}
	abandoned, err := BeginMarker(markerPath, "compaction", "op-3", "sys:1")
	if err != nil {
		t.Fatal(err)
	}
	if err := abandoned.Abandon(); err != nil {
		t.Fatal(err)
	}
	if status := InspectMarker(markerPath); status.State != MarkerStale || status.Info.OperationID != "op-3" {
		t.Fatalf("abandoned marker = %+v, want stale op-3", status)
	}
	if err := ClearStaleMarker(markerPath); err != nil {
		t.Fatal(err)
	}
}

func TestPanelStatusAndSettingsMap(t *testing.T) {
	const dsn = "postgres://panel@127.0.0.1:5432/xui"
	dir := t.TempDir()
	t.Setenv(StateDirEnv, dir)
	if got := PanelStatus(false, true, dsn); got != StatusDisabled {
		t.Fatalf("disabled = %q", got)
	}
	if runtime.GOOS != "linux" {
		if got := PanelStatus(true, true, dsn); got != StatusUnsupported {
			t.Fatalf("non-Linux enabled = %q, want unsupported", got)
		}
		return
	}
	if got := PanelStatus(true, false, dsn); got != StatusUnsupported {
		t.Fatalf("sqlite = %q", got)
	}
	if got := PanelStatus(true, true, dsn); got != StatusNotConfigured {
		t.Fatalf("not enrolled = %q", got)
	}
	enrollment := Enrollment{Version: 1, Database: "xui", Host: "127.0.0.1", Port: 5432, SystemIdentifier: "1", DatabaseOID: 1, RelationOID: 2, PgRepackVersion: "1.5.3", PgstattupleVersion: "1.5"}
	if err := WriteEnrollment(EnrollmentPath(), enrollment); err != nil {
		t.Fatal(err)
	}
	if got := enrolledPanelStatus(true, TargetKey(enrollment), MarkerStatus{}); got != StatusRecoveryRequired {
		t.Fatalf("missing state = %q, want recovery required", got)
	}
	for outcome, want := range map[string]string{
		OutcomeReady:             StatusReady,
		OutcomeRunning:           StatusRecoveryRequired,
		OutcomeCompletedVerified: StatusLastRunSuccess,
		OutcomeHealthy:           StatusReady,
		OutcomeCleanSkip:         StatusSkipped,
		OutcomePreflightFailed:   StatusSkipped,
		OutcomeRecoveryRequired:  StatusRecoveryRequired,
	} {
		state := newState()
		state.Outcome = outcome
		state.Reason = "verified_poll"
		state.LastObservedUTC = time.Now()
		state.EnrolledTarget = TargetKey(enrollment)
		state.RecoveryRequired = outcome == OutcomeRecoveryRequired
		if err := WriteState(StatePath(), state); err != nil {
			t.Fatal(err)
		}
		if got := enrolledPanelStatus(true, TargetKey(enrollment), MarkerStatus{}); got != want {
			t.Fatalf("outcome %q status = %q, want %q", outcome, got, want)
		}
	}
	if got := PanelStatus(true, true, "postgres://panel@127.0.0.1:5432/other"); got != StatusNotConfigured {
		t.Fatalf("unrelated database status = %q", got)
	}
	if err := WriteState(StatePath(), State{
		Version: StateVersion, EnrolledTarget: TargetKey(enrollment),
		Outcome: OutcomeRunning, UpdatedUTC: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if got := enrolledPanelStatus(false, TargetKey(enrollment), MarkerStatus{}); got != StatusRecoveryRequired {
		t.Fatalf("disabled switch hid recovery: %q", got)
	}
	if err := WriteState(StatePath(), State{
		Version: StateVersion, EnrolledTarget: TargetKey(enrollment), Outcome: OutcomeCompletedVerified,
		LastObservedUTC: time.Now().Add(-4 * time.Minute), LastSuccessUTC: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if got := enrolledPanelStatus(true, TargetKey(enrollment), MarkerStatus{}); got != StatusNotConfigured {
		t.Fatalf("stopped timer with historical success = %q", got)
	}
	if strings.TrimSpace(DefaultTime) != "03:00" {
		t.Fatalf("default time changed to %q", DefaultTime)
	}
}

func TestParseTrustedDSNRejectsRedirectsAndInheritedPGEnv(t *testing.T) {
	valid := "postgres://maint:secret@127.0.0.1:5432/xui?sslmode=disable"
	cfg, err := ParseTrustedDSN(valid)
	if err != nil || cfg.Database != "xui" || cfg.User != "maint" {
		t.Fatalf("valid DSN = %+v, %v", cfg, err)
	}
	if !cfg.SameEndpoint(Enrollment{Database: "xui", Host: "127.0.0.1", Port: 5432}) {
		t.Fatal("same endpoint comparison failed")
	}
	socketDSN := "postgres://maint@/xui?host=%2Fvar%2Frun%2Fpostgresql&sslmode=disable"
	socketCfg, err := ParseTrustedDSN(socketDSN)
	if err != nil || !socketCfg.IsUnixSocket() || socketCfg.Host != "/var/run/postgresql" || socketCfg.Port != 5432 {
		t.Fatalf("valid socket DSN = %+v, %v", socketCfg, err)
	}
	if !socketCfg.SameEndpoint(Enrollment{Database: "xui", Host: "/var/run/postgresql", Port: 5432}) {
		t.Fatal("socket endpoint comparison failed")
	}
	if socketCfg.SameEndpoint(Enrollment{Database: "xui", Host: "/tmp", Port: 5432}) {
		t.Fatal("socket endpoint matched a different directory")
	}
	for _, bad := range []string{
		"postgres://maint:secret@db.example.com:5432/xui",
		"postgres://maint:secret@127.0.0.1:5432/xui?host=/tmp",
		"postgres://maint:secret@127.0.0.1:5432/xui?port=5433",
		"postgres://maint:secret@127.0.0.1:5432/xui/other",
		"postgres://maint:secret@127.0.0.1:5432/",
		"host=127.0.0.1 port=5432 user=x dbname=x",
		"postgres://maint:secret@127.0.0.1:5432/xui\nPGHOST=evil",
		"postgres://maint:secret%0Aevil@127.0.0.1:5432/xui",
		"postgres://maint@/xui?host=relative",
		"postgres://maint@/xui?host=%2Fvar%2Frun%2Fpostgresql&sslmode=require",
		"postgres://maint@/xui?host=%2Fvar%2Frun%2Fpostgresql&port=70000",
		"postgres://maint@/xui?host=%2Fvar%2Frun%2Fpostgresql&options=-csearch_path%3Dbad",
	} {
		if _, err := ParseTrustedDSN(bad); err == nil {
			t.Fatalf("accepted bad DSN %q", bad)
		}
	}
	t.Setenv("PGHOST", "db.example.com")
	if _, err := ParseTrustedDSN(valid); err == nil {
		t.Fatal("inherited PGHOST was accepted")
	}
}

func TestRunnerRefusesMissingCorruptAndMismatchedState(t *testing.T) {
	if runtime.GOOS != "linux" {
		state, err := NewRunner().Run(context.Background())
		if err != nil || state.Outcome != OutcomeUnsupported {
			t.Fatalf("non-Linux runner = %+v, err=%v; want unsupported", state, err)
		}
		return
	}
	dir := t.TempDir()
	t.Setenv(StateDirEnv, dir)
	enrollment := Enrollment{Version: 1, Database: "xui", Host: "127.0.0.1", Port: 5432, SystemIdentifier: "1", DatabaseOID: 1, RelationOID: 2, PgRepackVersion: "1.5.3", PgstattupleVersion: "1.5"}
	if err := WriteEnrollment(EnrollmentPath(), enrollment); err != nil {
		t.Fatal(err)
	}
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner := &Runner{
		Now: func() time.Time { return fixedNow },
		LoadConfig: func() (*RunnerConfig, error) {
			return nil, errors.New("config must not be loaded before state validation")
		},
	}
	state, err := runner.Run(context.Background())
	if !errors.Is(err, ErrRecoveryRequired) || state.Outcome != OutcomeRecoveryRequired || state.Reason != "state_missing_or_corrupt" {
		t.Fatalf("missing state = %+v, err=%v", state, err)
	}
	for _, tc := range []struct {
		name         string
		stateContent string
		state        State
		reason       string
	}{
		{name: "corrupt", stateContent: "{broken", reason: "state_missing_or_corrupt"},
		{name: "target mismatch", state: State{Version: StateVersion, EnrolledTarget: "other:1", Outcome: OutcomeReady}, reason: "state_target_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.stateContent != "" {
				if err := os.WriteFile(StatePath(), []byte(tc.stateContent), 0o640); err != nil {
					t.Fatal(err)
				}
			} else if err := WriteState(StatePath(), tc.state); err != nil {
				t.Fatal(err)
			}
			state, err := runner.Run(context.Background())
			if !errors.Is(err, ErrRecoveryRequired) || state.Outcome != OutcomeRecoveryRequired || state.Reason != tc.reason {
				t.Fatalf("run = %+v, err=%v; want recovery_required/%s", state, err, tc.reason)
			}
		})
	}
}

func TestClassifyBloatAutoThresholdBoundaries(t *testing.T) {
	cases := []struct {
		name        string
		relation    int64
		approx      BloatApprox
		wantOutcome string
		wantReason  string
	}{
		{"below relation", AutoMinRelationBytes - 1, BloatApprox{FreePercent: 100, FreeBytes: 100 << 20}, BloatHealthy, "below_relation_size_threshold"},
		{"below percent", AutoMinRelationBytes, BloatApprox{FreePercent: 49.99, FreeBytes: 100 << 20}, BloatHealthy, "below_free_percent_threshold"},
		{"below bytes", AutoMinRelationBytes, BloatApprox{FreePercent: 50, FreeBytes: AutoMinFreeBytes - 1}, BloatHealthy, "below_free_bytes_threshold"},
		{"exact all", AutoMinRelationBytes, BloatApprox{FreePercent: 50, FreeBytes: AutoMinFreeBytes}, BloatDetected, "bloat_threshold_exceeded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, reason := ClassifyBloat(tc.relation, tc.approx, AutoThresholds)
			if outcome != tc.wantOutcome || reason != tc.wantReason {
				t.Fatalf("classify = (%q,%q), want (%q,%q)", outcome, reason, tc.wantOutcome, tc.wantReason)
			}
		})
	}
}
