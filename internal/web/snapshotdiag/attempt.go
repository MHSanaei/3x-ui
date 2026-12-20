package snapshotdiag

import (
	"context"
	"encoding/hex"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const Header = "traceparent"

type contextKey struct{}

// Duration encodes an optional measurement. A measured zero is distinct from
// a phase that was never reached.
type Duration int64

func Measure(d time.Duration) Duration { return Duration(max(d, 0) + 1) }

// AddDuration accumulates d onto a measured Duration without losing measured-zero state.
func AddDuration(dst *Duration, d time.Duration) {
	if *dst == 0 {
		*dst = Measure(d)
		return
	}
	*dst = Measure(dst.Elapsed() + max(d, 0))
}

func (d Duration) Elapsed() time.Duration {
	return time.Duration(max(d-1, 0))
}

func (d Duration) String() string {
	if d == 0 {
		return "missing"
	}
	return strconv.FormatInt(d.Elapsed().Milliseconds(), 10)
}

func Count(n int, measured bool) string {
	if !measured {
		return "missing"
	}
	return strconv.Itoa(n)
}

// Sampling is local to one node's worker. Failure milestones are independent
// of success sampling, including a first failure immediately after success.
type Sampling struct {
	nextSuccess time.Time
	failures    uint64
}

func Milestone(n uint64) bool { return n != 0 && n&(n-1) == 0 }

func (s *Sampling) Select(now time.Time) bool {
	if !now.Before(s.nextSuccess) {
		s.nextSuccess = now.Add(time.Minute)
		return true
	}
	return s.failures != 0 && Milestone(s.failures+1)
}

func (s *Sampling) Finish(success, actionable bool) (milestone bool) {
	if success {
		s.failures = 0
	} else if actionable {
		s.failures++
		return Milestone(s.failures)
	}
	return false
}

func (s *Sampling) Failures() uint64 { return s.failures }

// Attempt belongs to one poll. The HTTP trace callbacks only write atomic fields.
type Attempt struct {
	ID, Stage, Mode, Response, BodyRead             string
	Selected, Requested, Acknowledged               bool
	Worker, MoveStamp, Gate, Budget, Fetch, Prepare Duration
	Connection, FirstByte                           atomic.Int64
	Headers, Body, Envelope, Decode, Expand         Duration
	Legacy, WriterWait, Merge                       Duration
	AccountingConflicts, AccountingRetries          int
	AccountingVerified, AccountingDeferred          int
	AccountingFenced                                bool
	Bytes                                           int
	Parts, PartOrdinal                              int
	DecodedLimit                                    int64
	NextRetry                                       time.Time
}

func (a *Attempt) ServerSample() string {
	switch {
	case a.Acknowledged:
		return "admitted"
	case a.Requested:
		// Old peers, rate-limited peers, and replies cut off before headers
		// cannot acknowledge admission. The same trace may still be logged.
		return "unconfirmed"
	default:
		return "unrequested"
	}
}

func New(ctx context.Context) (context.Context, *Attempt) {
	id := uuid.New()
	a := &Attempt{ID: hex.EncodeToString(id[:]), Response: "unknown", BodyRead: "unknown"}
	return context.WithValue(ctx, contextKey{}, a), a
}

func From(ctx context.Context) *Attempt {
	a, _ := ctx.Value(contextKey{}).(*Attempt)
	return a
}

func (a *Attempt) Traceparent() string {
	return "00-" + a.ID + "-" + a.ID[:16] + "-01"
}

type ServerAttempt struct {
	ID                                   string
	Acquire, Query, Hash, Finish, Online Duration
}

type serverKey struct{}

var (
	started = time.Now()
	last    serverLimiter
)

// Bound diagnostics from authenticated callers without keeping per-peer state.
type serverLimiter struct{ next atomic.Int64 }

func (l *serverLimiter) allow(now int64) bool {
	next := l.next.Load()
	return now >= next && l.next.CompareAndSwap(next, now+int64(time.Second))
}

func BeginServer(ctx context.Context, header string) (context.Context, *ServerAttempt) {
	// Only log fixed-width lowercase hex that can be matched across panels.
	if len(header) != 55 || !strings.HasPrefix(header, "00-") || header[35] != '-' || !strings.HasSuffix(header, "-01") {
		return ctx, nil
	}
	id := header[3:35]
	for _, part := range []string{id, header[36:52]} {
		if strings.Trim(part, "0") == "" {
			return ctx, nil
		}
		for _, c := range part {
			digit := c >= '0' && c <= '9'
			lowerHex := c >= 'a' && c <= 'f'
			if !digit && !lowerHex {
				return ctx, nil
			}
		}
	}
	if !last.allow(time.Since(started).Nanoseconds()) {
		return ctx, nil
	}
	attempt := &ServerAttempt{ID: id}
	return context.WithValue(ctx, serverKey{}, attempt), attempt
}

func ServerFrom(ctx context.Context) *ServerAttempt {
	a, _ := ctx.Value(serverKey{}).(*ServerAttempt)
	return a
}
