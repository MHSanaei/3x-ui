package job

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestXrayWatchdogBackoffSurvivesShortLivedChildren(t *testing.T) {
	j := NewCheckXrayRunningJob()
	ts := time.Unix(123, 0)
	now := func() time.Time { return ts }
	restarts := 0
	restart := func() error { restarts++; return nil }
	j.check(now, true, restart)
	if restarts != 0 {
		t.Fatal("restarted before a second failed health check")
	}
	j.check(now, true, restart)
	j.check(now, false, restart)
	j.check(now, true, restart)
	j.check(now, true, restart)
	if restarts != 1 || j.failedAttempts != 1 {
		t.Fatalf("short-lived child cleared backoff: calls=%d attempts=%d", restarts, j.failedAttempts)
	}
	ts = j.nextAttempt
	j.check(now, true, restart)
	if restarts != 2 || j.nextAttempt.Sub(ts) < 4*time.Second {
		t.Fatalf("second restart did not grow delay: calls=%d delay=%v", restarts, j.nextAttempt.Sub(ts))
	}
	for range 10 {
		ts = j.nextAttempt
		j.check(now, true, restart)
		j.check(now, true, restart)
	}
	if delay := j.nextAttempt.Sub(ts); delay != xrayWatchdogMaxDelay {
		t.Fatalf("sustained failures did not cap the delay: %v", delay)
	}
	j.check(now, false, restart)
	ts = ts.Add(xrayWatchdogHealthyFor)
	j.check(now, false, restart)
	if j.failedAttempts != 0 || !j.nextAttempt.IsZero() {
		t.Fatal("sustained health did not reset backoff")
	}
}

func TestXrayWatchdogPreBuildVsPostBuildDeferral(t *testing.T) {
	t.Run("pre-build deferral follows shared deadline without stacking watchdog backoff", func(t *testing.T) {
		svc := &service.XrayService{}
		// Clear any manual-stop state left by an earlier test before opening a fresh DB.
		if !svc.DidXrayCrash() && !svc.IsXrayRunning() {
			t.Setenv("XUI_BIN_FOLDER", t.TempDir())
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "reset.db"))
			_ = svc.RestartXray(true)
		}
		dbDir := t.TempDir()
		t.Setenv("XUI_DB_FOLDER", dbDir)
		dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
		db := database.GetDB()
		if err := db.Create(&model.Setting{Key: "xrayTemplateConfig", Value: "{ invalid json"}).Error; err != nil {
			t.Fatal(err)
		}
		var dbQueries atomic.Int32
		const cb = "test:watchdog_prebuild_queries"
		if err := db.Callback().Query().Before("gorm:query").Register(cb, func(*gorm.DB) {
			dbQueries.Add(1)
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(cb) })

		// Seed shared pre-build cooldown via another entrypoint (ApplyPendingRestart).
		svc.SetToNeedReconcile()
		svc.ApplyPendingRestart()
		t.Cleanup(func() { _ = svc.IsNeedRestartAndSetFalse() })
		if dbQueries.Load() == 0 {
			t.Fatal("seed ApplyPendingRestart did not run config build")
		}

		// Watchdog now gets XrayPreBuildDeferral and follows retryAt without advancing failedAttempts.
		dbQueries.Store(0)
		j := NewCheckXrayRunningJob()
		now := time.Now()
		var deferredAt time.Time
		restart := func() error {
			err := svc.RestartXrayFrom(false, service.XrayOriginWatchdog)
			if retryAt, ok := service.XrayPreBuildDeferral(err); ok {
				deferredAt = retryAt
			}
			return err
		}
		j.check(func() time.Time { return now }, true, restart)
		j.check(func() time.Time { return now }, true, restart)
		if deferredAt.IsZero() {
			t.Fatal("watchdog did not observe shared pre-build deferral")
		}
		if j.failedAttempts != 0 || !j.nextAttempt.Equal(deferredAt) {
			t.Fatalf("failedAttempts=%d nextAttempt=%v, want 0 and %v", j.failedAttempts, j.nextAttempt, deferredAt)
		}
		if dbQueries.Load() != 0 {
			t.Fatalf("watchdog ran %d DB queries during pre-build cooldown, want 0", dbQueries.Load())
		}
	})

	t.Run("post-build candidate deferral keeps bounded watchdog backoff", func(t *testing.T) {
		j := NewCheckXrayRunningJob()
		ts := time.Unix(500, 0)
		now := func() time.Time { return ts }
		calls := 0
		restart := func() error {
			calls++
			return service.ErrXrayCandidateDeferred
		}
		j.check(now, true, restart)
		j.check(now, true, restart)
		if calls != 1 || j.failedAttempts != 1 || j.nextAttempt.Sub(ts) < 2*time.Second {
			t.Fatalf("first post-build deferral: calls=%d attempts=%d delay=%v", calls, j.failedAttempts, j.nextAttempt.Sub(ts))
		}
		for range 10 {
			ts = j.nextAttempt
			j.check(now, true, restart)
			j.check(now, true, restart)
		}
		if delay := j.nextAttempt.Sub(ts); delay != xrayWatchdogMaxDelay {
			t.Fatalf("post-build candidate deferral did not cap delay: %v", delay)
		}
		j.check(now, false, restart)
		ts = ts.Add(xrayWatchdogHealthyFor)
		j.check(now, false, restart)
		if j.failedAttempts != 0 || !j.nextAttempt.IsZero() {
			t.Fatal("sustained health did not reset post-build backoff")
		}
	})
}
