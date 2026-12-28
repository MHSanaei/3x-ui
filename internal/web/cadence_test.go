package web

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
		"cadenceInboundHealth": cadenceInboundHealth,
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

	newTestCron := func() *cron.Cron {
		c := cron.New(
			cron.WithSeconds(),
			cron.WithChain(
				cron.SkipIfStillRunning(cron.DiscardLogger),
				gateDatabaseJob,
			),
		)
		c.Start()
		return c
	}

	t.Run("registers immediately at normal cadence and skips overlapping trigger", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		c := newTestCron()
		s := &Server{cron: c, ctx: ctx, cancel: cancel}

		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
		firstDone := make(chan struct{})
		secondDone := make(chan struct{})
		firstStarted := false
		secondStarted := false
		t.Cleanup(func() {
			releaseJob()
			cancel()
			<-c.Stop().Done()
			if firstStarted {
				<-firstDone
			}
			if secondStarted {
				<-secondDone
			}
		})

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
		// Stop scheduler ticks so only the two controlled overlap invocations run.
		<-c.Stop().Done()

		firstStarted = true
		go func() {
			defer close(firstDone)
			entries[0].WrappedJob.Run()
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("registered traffic job did not enter through cron chain")
		}

		// Bound the overlapping call so a SkipIfStillRunning regression fails instead of hanging.
		secondStarted = true
		go func() {
			defer close(secondDone)
			entries[0].WrappedJob.Run()
		}()
		select {
		case <-secondDone:
		case <-time.After(2 * time.Second):
			t.Fatal("overlapping WrappedJob.Run blocked instead of skipping")
		}
		select {
		case <-firstDone:
			t.Fatal("first job returned before release")
		default:
		}
		if got := runs.Load(); got != 1 {
			t.Fatalf("runs while first invocation blocked = %d, want 1", got)
		}

		releaseJob()
		select {
		case <-firstDone:
		case <-time.After(2 * time.Second):
			t.Fatal("first job did not exit after release")
		}
		if got := runs.Load(); got != 1 {
			t.Fatalf("runs after release = %d, want 1", got)
		}
		if err := s.stop(context.Background(), false, false); err != nil {
			t.Fatalf("stop: %v", err)
		}
	})

	t.Run("stop waits for a cron-invoked traffic job to drain", func(t *testing.T) {
		// A fake clock reaches the first 5s tick without spending 5s on it.
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			c := newTestCron()
			s := &Server{cron: c, ctx: ctx, cancel: cancel}

			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
			stopDone := make(chan error, 1)
			stopStarted := false
			t.Cleanup(func() {
				releaseJob()
				cancel()
				if stopStarted {
					select {
					case <-stopDone:
					case <-time.After(2 * time.Second):
					}
				}
				<-c.Stop().Done()
			})

			var runs atomic.Int32
			s.startXrayTraffic(cron.FuncJob(func() {
				runs.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
			}))

			select {
			case <-entered:
			case <-time.After(8 * time.Second):
				t.Fatal("scheduled traffic job was not invoked by cron within cadence")
			}

			stopStarted = true
			go func() {
				stopDone <- s.stop(context.Background(), false, false)
			}()
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("stop did not start shutdown")
			}
			select {
			case err := <-stopDone:
				t.Fatalf("stop completed while scheduled job was still blocked: %v", err)
			case <-time.After(100 * time.Millisecond):
			}

			releaseJob()
			select {
			case err := <-stopDone:
				if err != nil {
					t.Fatalf("stop failed after releasing scheduled job: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("stop did not complete after releasing scheduled job")
			}
			if got := runs.Load(); got != 1 {
				t.Fatalf("scheduled runs = %d, want 1", got)
			}
		})
	})
}
