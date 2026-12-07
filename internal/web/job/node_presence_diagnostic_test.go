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
	if !state.observe(now, fresh) {
		t.Fatal("initial sample omitted")
	}
	for i := range 10 {
		if state.observe(now.Add(time.Duration(i)*time.Second), failure) {
			t.Fatal("repeated omission logged before the summary interval")
		}
	}
	if !state.lastComplete.Equal(original) {
		t.Fatalf("queue deadline renewed last complete time: %v", state.lastComplete)
	}
	if !state.observe(now.Add(time.Minute), failure) || state.counts["writer_wait/deadline"] != 11 {
		t.Fatalf("omissions were not included in the next sampled summary: %v", state.counts)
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
	if state.observe(failedAt, failure) || state.observe(recoveredAt, fresh) {
		t.Fatal("emitted before the summary interval")
	}
	if !state.observe(now.Add(time.Minute), fresh) {
		t.Fatal("did not summarize a failure followed by recovery")
	}
	got := state.lastFailure
	if got.attempt != failure || !got.at.Equal(failedAt) || !got.recoveredAt.Equal(recoveredAt) ||
		state.counts["legacy_writer_wait/deadline"] != 1 {
		t.Fatalf("failed attempt timing or recovery lost: %+v", got)
	}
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
