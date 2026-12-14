package web

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// All centralized background-job cadences must remain valid cron specs. This is
// the guard for the "single tuning surface" refactor: editing a cadence to an
// invalid spec fails here instead of silently dropping a job at startup.
//
// NOTE: package web embeds the built frontend (//go:embed all:dist), so this
// test compiles only after `npm run build` has populated web/dist — the normal
// repo build flow.
func TestJobCadencesAreValidCronSpecs(t *testing.T) {
	cadences := map[string]string{
		"cadenceXrayRunning":   cadenceXrayRunning,
		"cadenceXrayRestart":   cadenceXrayRestart,
		"cadenceXrayTraffic":   cadenceXrayTraffic,
		"cadenceMtproto":       cadenceMtproto,
		"cadenceClientIPScan":  cadenceClientIPScan,
		"cadenceNodeHeartbeat": cadenceNodeHeartbeat,
		"cadenceNodeTraffic":   cadenceNodeTraffic,
		"cadenceOutboundSub":   cadenceOutboundSub,
		"cadenceRemoteRouting": cadenceRemoteRouting,
		"cadenceCheckHash":     cadenceCheckHash,
		"cadenceCPUAlarm":      cadenceCPUAlarm,
	}
	for name, spec := range cadences {
		if _, err := cron.ParseStandard(spec); err != nil {
			t.Errorf("%s = %q is not a valid cron spec: %v", name, spec, err)
		}
	}
}

func TestStartXrayTrafficSchedulesImmediatelyAndDrainsOnStop(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "startup.db"))
	// A non-running process must still register the cron job immediately without firing an initial poll.
	stoppedProc := xray.NewTestProcess(nil, "")
	t.Cleanup(service.SetXrayProcessForTest(stoppedProc))

	ctx1, cancel1 := context.WithCancel(context.Background())
	s1 := &Server{cron: cron.New(cron.WithSeconds()), ctx: ctx1, cancel: cancel1}
	firedStopped := make(chan struct{}, 1)
	s1.startXrayTraffic(cron.FuncJob(func() {
		select {
		case firedStopped <- struct{}{}:
		default:
		}
	}))
	if got := len(s1.cron.Entries()); got != 1 {
		t.Fatalf("cron entries immediately after startXrayTraffic = %d, want 1", got)
	}
	if err := s1.stop(context.Background(), false, false); err != nil {
		t.Fatalf("stop(stopped): %v", err)
	}
	select {
	case <-firedStopped:
		t.Fatal("initial poll ran even though Xray was not running")
	default:
	}

	if runtime.GOOS == "windows" {
		return
	}
	// A running core triggers the initial poll immediately and stop waits until it finishes.
	binDir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binDir)
	t.Setenv("XUI_LOG_FOLDER", binDir)
	t.Setenv("TESTXRAY_NO_API", "1")
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript("26.11.9", false)), 0o755); err != nil {
		t.Fatal(err)
	}
	running := xray.NewTestProcess(&xray.Config{
		OutboundConfigs: json_util.RawMessage(`[{"tag":"direct","protocol":"freedom"}]`),
	}, filepath.Join(binDir, "running.json"))
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = running.Stop() })
	t.Cleanup(service.SetXrayProcessForTest(running))

	ctx2, cancel2 := context.WithCancel(context.Background())
	s2 := &Server{cron: cron.New(cron.WithSeconds()), ctx: ctx2, cancel: cancel2}
	entered := make(chan struct{})
	release := make(chan struct{})
	s2.startXrayTraffic(cron.FuncJob(func() {
		close(entered)
		<-release
	}))
	if got := len(s2.cron.Entries()); got != 1 {
		t.Fatalf("cron entries immediately after startXrayTraffic(running) = %d, want 1", got)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("initial traffic poll did not start immediately for a running core")
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- s2.stop(context.Background(), false, false) }()
	select {
	case err := <-stopDone:
		t.Fatalf("stop returned before in-flight initial traffic poll drained: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("stop failed after initial poll drained: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stop did not finish after initial poll drained")
	}
}
