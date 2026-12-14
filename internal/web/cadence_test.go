package web

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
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

	// Registration must happen immediately at normal cadence under cron skip and DB admission.
	ctx, cancel := context.WithCancel(context.Background())
	c := cron.New(
		cron.WithSeconds(),
		cron.WithChain(
			cron.SkipIfStillRunning(cron.DiscardLogger),
			gateDatabaseJob,
		),
	)
	c.Start()
	s := &Server{cron: c, ctx: ctx, cancel: cancel}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var runs atomic.Int32
	before := time.Now()
	s.startXrayTraffic(cron.FuncJob(func() {
		runs.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}))

	entries := c.Entries()
	if len(entries) != 1 {
		t.Fatalf("cron entries immediately after startXrayTraffic = %d, want 1", len(entries))
	}
	if delay := entries[0].Next.Sub(before); delay <= 0 || delay > 6*time.Second {
		t.Fatalf("first scheduled traffic tick delay = %s, want within normal 5s cadence", delay)
	}

	// Overlapping trigger on the registered cron wrapper skips instead of queuing behind a busy run.
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		entries[0].WrappedJob.Run()
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("registered traffic job did not enter through cron chain")
	}
	entries[0].WrappedJob.Run()
	close(release)
	<-firstDone
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs under SkipIfStillRunning = %d, want 1", got)
	}

	if err := s.stop(context.Background(), false, false); err != nil {
		t.Fatalf("stop: %v", err)
	}
}
