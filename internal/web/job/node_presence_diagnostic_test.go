package job

import (
	"testing"
	"time"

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
