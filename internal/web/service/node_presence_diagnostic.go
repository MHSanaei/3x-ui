package service

import (
	"context"
	"errors"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var (
	ErrNodePresenceReportTooLarge    = errors.New("node online report exceeds the size limit")
	ErrNodePresenceReportMalformed   = errors.New("node online report is malformed")
	ErrNodePresenceReportUnavailable = errors.New("node online report unavailable")
)

// NodePresenceAttempt records one poll without carrying report identities.
type NodePresenceAttempt struct {
	Phase                                              string
	Outcome                                            xray.NodePresenceOutcome
	Scope, HTTP, Prepare, WriterWait, Recheck, Publish time.Duration
	SampleAt                                           time.Time
	ReportBytes, Hosts, Matched                        int
}

// ClassifyContextError preserves the phase at which admission or work stopped.
func (a *NodePresenceAttempt) ClassifyContextError(err error) {
	if a.Outcome == xray.PresenceExpired {
		return
	}
	switch {
	case errors.Is(err, ErrDatabaseRestoring):
		a.Outcome = "restoring"
	case presenceScopeChanged(err):
		// ErrIneligibleNodeSnapshot wraps context.Canceled.
		a.Outcome = "scope_changed"
	case errors.Is(err, context.DeadlineExceeded):
		a.Outcome = "deadline"
	case errors.Is(err, context.Canceled):
		a.Outcome = "canceled"
	}
}
