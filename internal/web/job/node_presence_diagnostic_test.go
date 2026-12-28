package job

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestNodePresenceDiagnosticSampling(t *testing.T) {
	now := time.Unix(1234, 0)
	original := now.Add(-time.Second)
	state := presenceLogState{}
	fresh := service.NodePresenceAttempt{Phase: "publish", Outcome: xray.PresenceComplete, SampleAt: original}
	failure := service.NodePresenceAttempt{Phase: "writer_wait", Outcome: "deadline", SampleAt: now}
	if level, status := state.observe(now, fresh); level != presenceLogDebug || status != "healthy" {
		t.Fatalf("initial sample = (%v, %q), want (debug, healthy)", level, status)
	}
	for i := range 10 {
		if level, _ := state.observe(now.Add(time.Duration(i)*time.Second), failure); level != presenceLogNone {
			t.Fatalf("repeated omission logged before sustained/summary threshold at %ds: %v", i, level)
		}
	}
	if !state.lastComplete.Equal(original) {
		t.Fatalf("queue deadline renewed last complete time: %v", state.lastComplete)
	}
	if level, status := state.observe(now.Add(time.Minute), failure); level != presenceLogWarning || status != "degraded" || state.counts["writer_wait/deadline"] != 11 {
		t.Fatalf("sustained omission did not emit warning summary: level=%v status=%q counts=%v", level, status, state.counts)
	}
}

func TestNodePresenceDiagnosticRetainsFailureThroughRecovery(t *testing.T) {
	now := time.Unix(2000, 0)
	state := presenceLogState{}
	fresh := service.NodePresenceAttempt{Phase: "publish", Outcome: xray.PresenceComplete, SampleAt: now}
	failure := service.NodePresenceAttempt{Phase: "legacy_writer_wait", Outcome: "deadline", WriterWait: 1499 * time.Millisecond}
	state.observe(now, fresh)
	failedAt := now.Add(time.Second)
	recoveredAt := now.Add(2 * time.Second)
	if level, _ := state.observe(failedAt, failure); level != presenceLogNone {
		t.Fatalf("emitted before summary interval: %v", level)
	}
	if level, _ := state.observe(recoveredAt, fresh); level != presenceLogNone {
		t.Fatalf("brief unwarned recovery emitted early: %v", level)
	}
	if level, status := state.observe(now.Add(time.Minute), fresh); level != presenceLogDebug || status != "healthy" {
		t.Fatalf("did not summarize a failure followed by recovery: level=%v status=%q", level, status)
	}
	got := state.lastFailure
	if got.attempt != failure || !got.at.Equal(failedAt) || !got.recoveredAt.Equal(recoveredAt) ||
		state.counts["legacy_writer_wait/deadline"] != 1 {
		t.Fatalf("failed attempt timing or recovery lost: %+v", got)
	}
}

func TestNodePresenceDiagnosticSustainedWarningAndRecovery(t *testing.T) {
	t.Run("degraded_warns_rate_limited_and_recovers_once", func(t *testing.T) {
		t0 := time.Unix(5000, 0)
		state := presenceLogState{}
		fresh := service.NodePresenceAttempt{Phase: "publish", Outcome: xray.PresenceComplete, SampleAt: t0}
		fail := service.NodePresenceAttempt{Phase: "writer_wait", Outcome: "deadline", WriterWait: 4 * time.Second}
		state.observe(t0, fresh)

		// Single failure before 15s stays silent.
		if level, _ := state.observe(t0.Add(5*time.Second), fail); level != presenceLogNone {
			t.Fatalf("transient failure warned early: %v", level)
		}
		// Crossing 15s emits exactly one warning, then suppresses per-tick warnings for 1m.
		if level, status := state.observe(t0.Add(xray.NodeOnlineMaxAge), fail); level != presenceLogWarning || status != "degraded" {
			t.Fatalf("sustained omission = (%v, %q), want (warning, degraded)", level, status)
		}
		for s := 20; s < 70; s += 5 {
			if level, _ := state.observe(t0.Add(time.Duration(s)*time.Second), fail); level != presenceLogNone {
				t.Fatalf("per-tick warning storm at %ds: %v", s, level)
			}
		}
		if level, status := state.observe(t0.Add(xray.NodeOnlineMaxAge+time.Minute), fail); level != presenceLogWarning || status != "degraded" {
			t.Fatalf("1m follow-up warning = (%v, %q), want (warning, degraded)", level, status)
		}
		// Recovery emits one Info summary; subsequent healthy ticks stay quiet until 5m.
		recAt := t0.Add(xray.NodeOnlineMaxAge + time.Minute + 5*time.Second)
		if level, status := state.observe(recAt, service.NodePresenceAttempt{Phase: "publish", Outcome: xray.PresenceComplete, SampleAt: recAt}); level != presenceLogInfo || status != "recovered" {
			t.Fatalf("recovery = (%v, %q), want (info, recovered)", level, status)
		}
		if level, _ := state.observe(recAt.Add(5*time.Second), service.NodePresenceAttempt{Phase: "publish", Outcome: xray.PresenceComplete, SampleAt: recAt.Add(5 * time.Second)}); level != presenceLogNone {
			t.Fatalf("second healthy tick emitted duplicate recovery: %v", level)
		}
		// Flapping back into failure within 1m of lastWarn must not warn again immediately.
		if level, _ := state.observe(recAt.Add(25*time.Second), fail); level != presenceLogNone {
			t.Fatalf("flapping omission bypassed 1m warning rate limit: %v", level)
		}
	})

	t.Run("never_sampled_and_ordinary_legacy", func(t *testing.T) {
		t0 := time.Unix(6000, 0)
		state := presenceLogState{}
		fail := service.NodePresenceAttempt{Phase: "http", Outcome: "report_too_large"}
		if level, _ := state.observe(t0, fail); level != presenceLogDebug {
			t.Fatalf("initial never-sampled failure should be debug, not warning: %v", level)
		}
		if level, _ := state.observe(t0.Add(10*time.Second), fail); level != presenceLogNone {
			t.Fatalf("never-sampled failure before 15s warned: %v", level)
		}
		if level, status := state.observe(t0.Add(xray.NodeOnlineMaxAge), fail); level != presenceLogWarning || status != "never_sampled" {
			t.Fatalf("sustained never-sampled = (%v, %q), want (warning, never_sampled)", level, status)
		}
		legacy := presenceLogState{}
		noFence := service.NodePresenceAttempt{Phase: "legacy_scope", Outcome: xray.PresenceLegacyNoFence}
		if level, _ := legacy.observe(t0, noFence); level != presenceLogDebug {
			t.Fatalf("ordinary legacy initial = %v, want debug", level)
		}
		for s := 5; s <= 120; s += 5 {
			if level, _ := legacy.observe(t0.Add(time.Duration(s)*time.Second), noFence); level == presenceLogWarning {
				t.Fatalf("ordinary legacy_no_fence warned at %ds", s)
			}
		}
	})

	t.Run("single_failure_after_legacy_downgrade_or_probe_gap_stays_silent", func(t *testing.T) {
		t0 := time.Unix(7000, 0)
		// Downgraded peer: old lastComplete must not make one later legacy failure look sustained.
		downgraded := presenceLogState{}
		downgraded.observe(t0, service.NodePresenceAttempt{Phase: "publish", Outcome: xray.PresenceComplete, SampleAt: t0})
		downgraded.observe(t0.Add(5*time.Second), service.NodePresenceAttempt{Phase: "legacy_publish", Outcome: xray.PresenceLegacyAllowed})
		legacyFail := service.NodePresenceAttempt{Phase: "legacy_writer_wait", Outcome: "deadline"}
		if level, _ := downgraded.observe(t0.Add(2*time.Minute), legacyFail); level == presenceLogWarning {
			t.Fatalf("single failure after legacy downgrade raised sustained warning: %v", level)
		}

		// Large fleet probe gap >15s: first failure stays silent, second consecutive warns.
		gapped := presenceLogState{}
		gapped.observe(t0, service.NodePresenceAttempt{Phase: "publish", Outcome: xray.PresenceComplete, SampleAt: t0})
		fail := service.NodePresenceAttempt{Phase: "writer_wait", Outcome: "deadline"}
		if level, _ := gapped.observe(t0.Add(20*time.Second), fail); level != presenceLogNone {
			t.Fatalf("first failure after probe gap warned immediately: %v", level)
		}
		if level, status := gapped.observe(t0.Add(25*time.Second), fail); level != presenceLogWarning || status != "degraded" {
			t.Fatalf("second consecutive failure after probe gap = (%v, %q), want (warning, degraded)", level, status)
		}
	})
}

func TestNodePresenceDiagnosticResetsWithEnrollment(t *testing.T) {
	j := NewNodeHeartbeatJob()
	t.Cleanup(j.Close)
	n := &model.Node{Id: 1, Enable: true, Address: "127.0.0.1"}
	j.nodes = map[int]*model.Node{1: n}
	j.reconcileHealth(false)
	state := j.health[n.Id]
	state.presence.observe(time.Now(), service.NodePresenceAttempt{Phase: "legacy_writer_wait", Outcome: "deadline"})
	j.reconcileHealth(true)
	next := j.health[n.Id]
	if next == state || len(next.presence.counts) != 0 || !next.presence.lastFailure.at.IsZero() {
		t.Fatalf("replacement enrollment retained observations: %+v", next.presence)
	}
}
