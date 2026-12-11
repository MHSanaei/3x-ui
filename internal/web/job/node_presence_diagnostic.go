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

type presenceLogLevel uint8

const (
	presenceLogNone presenceLogLevel = iota
	presenceLogDebug
	presenceLogInfo
	presenceLogWarning
)

type presenceFailure struct {
	attempt     service.NodePresenceAttempt
	at          time.Time
	recoveredAt time.Time
}

type presenceLogState struct {
	counts          map[string]uint64
	lastLog         time.Time
	lastWarn        time.Time
	lastComplete    time.Time
	firstFailureAt  time.Time
	failureStreak   int
	lastFailure     presenceFailure
	omittedSinceLog bool
	warned          bool
}

// observe counts only fixed code paths. Its state lives with the enrollment
// and is removed with it. Sustained omissions warn at most once per minute.
func (s *presenceLogState) observe(now time.Time, a service.NodePresenceAttempt) (presenceLogLevel, string) {
	if s.counts == nil {
		s.counts = make(map[string]uint64)
	}
	s.counts[a.Phase+"/"+string(a.Outcome)]++
	switch a.Outcome {
	case xray.PresenceComplete, xray.PresenceLegacyAllowed:
		if a.Outcome == xray.PresenceComplete {
			s.lastComplete = a.SampleAt
		} else {
			s.lastComplete = time.Time{}
		}
		s.firstFailureAt = time.Time{}
		s.failureStreak = 0
		if !s.lastFailure.at.IsZero() && s.lastFailure.recoveredAt.IsZero() {
			s.lastFailure.recoveredAt = now
		}
		if s.warned {
			s.warned = false
			s.lastLog = now
			s.omittedSinceLog = false
			return presenceLogInfo, "recovered"
		}
	case xray.PresenceLegacyNoFence:
		// Ordinary legacy heartbeats have no presence work to recover.
	default:
		s.omittedSinceLog = true
		s.lastFailure = presenceFailure{attempt: a, at: now}
		s.failureStreak++
		if s.firstFailureAt.IsZero() {
			s.firstFailureAt = now
		}
		sustained := (s.failureStreak >= 2 && !s.lastComplete.IsZero() && now.Sub(s.lastComplete) >= xray.NodeOnlineMaxAge) ||
			now.Sub(s.firstFailureAt) >= xray.NodeOnlineMaxAge
		if sustained {
			state := "degraded"
			if s.lastComplete.IsZero() {
				state = "never_sampled"
			}
			if s.lastWarn.IsZero() || now.Sub(s.lastWarn) >= time.Minute {
				s.warned = true
				s.lastWarn = now
				s.lastLog = now
				s.omittedSinceLog = false
				return presenceLogWarning, state
			}
			return presenceLogNone, ""
		}
	}
	interval := 5 * time.Minute
	if s.omittedSinceLog {
		interval = time.Minute
	}
	if now.Sub(s.lastLog) < interval {
		return presenceLogNone, ""
	}
	s.lastLog = now
	s.omittedSinceLog = false
	if s.lastComplete.IsZero() && !s.firstFailureAt.IsZero() {
		return presenceLogDebug, "never_sampled"
	}
	return presenceLogDebug, "healthy"
}

func (j *NodeHeartbeatJob) recordPresenceAttempt(n *model.Node, generation uint64, a service.NodePresenceAttempt) {
	now := time.Now()
	j.dispatch.Lock()
	h := j.health[n.Id]
	if j.closed || h == nil || h.ctx.Err() != nil || generation != j.generation || generation != database.ConnectionGeneration() ||
		!runtime.SameNodeEnrollment(n, h.enrollment) {
		j.dispatch.Unlock()
		return
	}
	if a.Outcome == xray.PresenceComplete || a.Outcome == xray.PresencePartial || a.Outcome == xray.PresenceUnavailable || a.Outcome == xray.PresenceExpired {
		j.broadcast = true
	}
	level, state := h.presence.observe(now, a)
	if level == presenceLogNone {
		j.dispatch.Unlock()
		return
	}
	counts := maps.Clone(h.presence.counts)
	lastComplete, failure := h.presence.lastComplete, h.presence.lastFailure
	j.dispatch.Unlock()

	sampleAge, lastAge := int64(-1), int64(-1)
	if !a.SampleAt.IsZero() {
		sampleAge = now.Sub(a.SampleAt).Milliseconds()
	}
	if !lastComplete.IsZero() {
		lastAge = now.Sub(lastComplete).Milliseconds()
	}
	failedAt, recoveredAt := int64(0), int64(0)
	if !failure.at.IsZero() {
		failedAt = failure.at.UnixMilli()
	}
	if !failure.recoveredAt.IsZero() {
		recoveredAt = failure.recoveredAt.UnixMilli()
	}
	failed := failure.attempt
	const format = "node presence node=%d state=%s phase=%s outcome=%s scope_ms=%d http_ms=%d prepare_ms=%d writer_wait_ms=%d recheck_ms=%d publish_ms=%d sample_age_ms=%d last_complete_age_ms=%d report_bytes=%d hosts=%d matched=%d cumulative=%v last_failure_phase=%s last_failure_outcome=%s last_failure_at_ms=%d recovered_at_ms=%d last_failure_scope_ms=%d last_failure_http_ms=%d last_failure_prepare_ms=%d last_failure_writer_wait_ms=%d last_failure_recheck_ms=%d last_failure_publish_ms=%d"
	args := []any{
		n.Id, state, a.Phase, a.Outcome, a.Scope.Milliseconds(), a.HTTP.Milliseconds(), a.Prepare.Milliseconds(), a.WriterWait.Milliseconds(), a.Recheck.Milliseconds(), a.Publish.Milliseconds(), sampleAge, lastAge, a.ReportBytes, a.Hosts, a.Matched, counts,
		failed.Phase, failed.Outcome, failedAt, recoveredAt, failed.Scope.Milliseconds(), failed.HTTP.Milliseconds(), failed.Prepare.Milliseconds(), failed.WriterWait.Milliseconds(), failed.Recheck.Milliseconds(), failed.Publish.Milliseconds(),
	}
	switch level {
	case presenceLogWarning:
		logger.Warningf(format, args...)
	case presenceLogInfo:
		logger.Infof(format, args...)
	default:
		logger.Debugf(format, args...)
	}
}
