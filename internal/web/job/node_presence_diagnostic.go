package job

import (
	"maps"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type presenceLogState struct {
	counts          map[string]uint64
	lastLog         time.Time
	lastComplete    time.Time
	omittedSinceLog bool
}

// observe counts only fixed code paths. Its state lives with the enrollment
// and is removed with it. A failure or recovery gets an earlier summary.
func (s *presenceLogState) observe(now time.Time, a service.NodePresenceAttempt) bool {
	if s.counts == nil {
		s.counts = make(map[string]uint64)
	}
	s.counts[a.Phase+"/"+string(a.Outcome)]++
	if a.Outcome == xray.PresenceComplete {
		s.lastComplete = a.SampleAt
	} else {
		s.omittedSinceLog = true
	}
	interval := 5 * time.Minute
	if s.omittedSinceLog {
		interval = time.Minute
	}
	if now.Sub(s.lastLog) < interval {
		return false
	}
	s.lastLog = now
	s.omittedSinceLog = false
	return true
}

func (j *NodeHeartbeatJob) recordPresenceAttempt(n *model.Node, generation uint64, a service.NodePresenceAttempt) {
	now := time.Now()
	j.dispatch.Lock()
	h := j.health[n.Id]
	if j.closed || h == nil || h.ctx.Err() != nil || generation != j.generation || generation != database.ConnectionGeneration() ||
		!runtime.SameNodeEnrollment(n, h.enrollment) || !h.presence.observe(now, a) {
		j.dispatch.Unlock()
		return
	}
	counts, lastComplete := maps.Clone(h.presence.counts), h.presence.lastComplete
	j.dispatch.Unlock()

	sampleAge, lastAge := int64(-1), int64(-1)
	if !a.SampleAt.IsZero() {
		sampleAge = now.Sub(a.SampleAt).Milliseconds()
	}
	if !lastComplete.IsZero() {
		lastAge = now.Sub(lastComplete).Milliseconds()
	}
	logger.Debugf("node presence node=%d phase=%s outcome=%s scope_ms=%d http_ms=%d prepare_ms=%d writer_wait_ms=%d recheck_ms=%d publish_ms=%d sample_age_ms=%d last_complete_age_ms=%d report_bytes=%d hosts=%d matched=%d totals=%v",
		n.Id, a.Phase, a.Outcome, a.Scope.Milliseconds(), a.HTTP.Milliseconds(), a.Prepare.Milliseconds(), a.WriterWait.Milliseconds(), a.Recheck.Milliseconds(), a.Publish.Milliseconds(), sampleAge, lastAge, a.ReportBytes, a.Hosts, a.Matched, counts)
}
