package snapshotdiag

import (
	"context"
	"encoding/hex"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const Header = "traceparent"

type contextKey struct{}

// Attempt belongs to one poll. The HTTP trace callbacks only write atomic fields.
type Attempt struct {
	ID                                      string
	Stage                                   string
	Mode                                    string
	Worker, MoveStamp, Gate, Budget         time.Duration
	Connection, FirstByte                   atomic.Int64
	Headers, Body, Envelope, Decode, Expand time.Duration
	Legacy, WriterWait, Merge               time.Duration
	Bytes                                   int
}

func New(ctx context.Context) (context.Context, *Attempt) {
	id := uuid.New()
	a := &Attempt{ID: hex.EncodeToString(id[:])}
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
	ID                           string
	Acquire, Query, Hash, Finish time.Duration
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
