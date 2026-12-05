package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

const (
	SubscriptionFetchLimit       = 256
	subscriptionFetchMaxAge      = 2 * time.Second
	subscriptionFetchWriteBudget = 500 * time.Millisecond
)

// SubscriptionFetchIdentity is captured from the same row that supplied the response.
type SubscriptionFetchIdentity struct {
	ClientID, InboundID    int
	Email, SubID, Revision string
}

type pendingSubscriptionFetch struct {
	at       int64
	admitted time.Time
}

type subscriptionFetchStats struct {
	admitted, coalesced, persisted, dropped, errors uint64
	maxBacklog                                      int
	maxAge                                          time.Duration
}

// The queue, timer and counters are protected by twMu.
type subscriptionFetchQueue struct {
	wake       chan struct{}
	pending    map[SubscriptionFetchIdentity]pendingSubscriptionFetch
	timer      *time.Timer
	timerEpoch uint64
	end        func()
	stats      subscriptionFetchStats
	nextLog    time.Time
	sample     func(persistedSubscriptionFetch, time.Duration)
}

// QueueSubscriptionFetch records served observations on a best-effort basis.
// It returns the last client admitted before any capacity rejection.
func QueueSubscriptionFetch(ctx context.Context, generation uint64, identities []SubscriptionFetchIdentity, observedAt int64, omitted int) int {
	if len(identities) == 0 && omitted == 0 {
		return 0
	}
	twMu.Lock()
	defer twMu.Unlock()
	if twAdmission == nil {
		return 0
	}
	q := twAdmission.fetches
	q.stats.dropped += uint64(omitted)
	select {
	case <-twAdmission.closing:
		q.stats.dropped += uint64(len(identities))
		return 0
	default:
	}
	if ctx.Err() != nil {
		q.stats.dropped += uint64(len(identities))
		return 0
	}
	end, allowed := beginDatabaseWork(true)
	if !allowed {
		q.stats.dropped += uint64(len(identities))
		return 0
	}
	if generation != database.ConnectionGeneration() {
		end()
		q.stats.dropped += uint64(len(identities))
		return 0
	}
	now := time.Now()
	var last int
	full := false
	for _, identity := range identities {
		old, exists := q.pending[identity]
		if identity.ClientID <= 0 || identity.Revision == "" || identity.SubID == "" {
			q.stats.dropped++
			continue
		}
		if !exists && len(q.pending) >= SubscriptionFetchLimit {
			q.stats.dropped++
			full = true
			continue
		}
		if !full {
			last = identity.ClientID
		}
		q.stats.admitted++
		if exists {
			q.stats.coalesced++
			if observedAt <= old.at {
				continue
			}
		}
		if q.pending == nil {
			q.pending = make(map[SubscriptionFetchIdentity]pendingSubscriptionFetch)
		}
		q.pending[identity] = pendingSubscriptionFetch{at: observedAt, admitted: now}
	}
	q.stats.maxBacklog = max(q.stats.maxBacklog, len(q.pending))
	if q.end != nil || len(q.pending) == 0 {
		end()
		return last
	}
	q.end = end
	q.scheduleExpiry(subscriptionFetchMaxAge)
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return last
}

func (q *subscriptionFetchQueue) scheduleExpiry(delay time.Duration) {
	q.timerEpoch++
	epoch := q.timerEpoch
	q.timer = time.AfterFunc(delay, func() {
		twMu.Lock()
		defer twMu.Unlock()
		if q.timerEpoch != epoch {
			return
		}
		now := time.Now()
		q.expirePending(now)
		if len(q.pending) == 0 {
			q.end()
			q.end = nil
			q.timer = nil
			return
		}
		next := subscriptionFetchMaxAge
		for _, item := range q.pending {
			next = min(next, subscriptionFetchMaxAge-now.Sub(item.admitted))
		}
		q.scheduleExpiry(next)
	})
}

func (q *subscriptionFetchQueue) expirePending(now time.Time) {
	for key, item := range q.pending {
		age := now.Sub(item.admitted)
		if age >= subscriptionFetchMaxAge {
			q.stats.maxAge = max(q.stats.maxAge, age)
			q.stats.dropped++
			delete(q.pending, key)
		}
	}
}

type persistedSubscriptionFetch struct {
	Email        string
	LastSubFetch int64
}

func (q *subscriptionFetchQueue) flush() error {
	twMu.Lock()
	if q.end == nil {
		twMu.Unlock()
		return nil
	}
	q.expirePending(time.Now())
	pending, end, sample := q.pending, q.end, q.sample
	q.pending, q.end = nil, nil
	q.timer.Stop()
	q.timer = nil
	q.timerEpoch++
	twMu.Unlock()
	defer end()
	if len(pending) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), subscriptionFetchWriteBudget)
	defer cancel()
	var written []persistedSubscriptionFetch
	err := database.GetDB().WithContext(ctx).Session(&gorm.Session{Logger: gormlogger.Discard}).Transaction(func(tx *gorm.DB) error {
		if err := database.LockPostgresWriter(tx); err != nil {
			return err
		}
		return writeSubscriptionFetchBatch(tx, pending, &written)
	})
	now := time.Now()
	twMu.Lock()
	for _, item := range pending {
		q.stats.maxAge = max(q.stats.maxAge, now.Sub(item.admitted))
	}
	if err != nil {
		q.stats.errors += uint64(len(pending))
		written = nil
	}
	q.stats.persisted += uint64(len(written))
	q.stats.dropped += uint64(len(pending) - len(written))
	stats := q.stats
	logSample := !now.Before(q.nextLog)
	if logSample {
		q.nextLog = now.Add(time.Minute)
	}
	twMu.Unlock()
	if logSample {
		logger.Debugf("subscription fetch timestamps: admitted=%d coalesced=%d persisted=%d dropped=%d errors=%d max_backlog=%d max_age_ms=%d",
			stats.admitted, stats.coalesced, stats.persisted, stats.dropped, stats.errors, stats.maxBacklog, stats.maxAge.Milliseconds())
	}
	if sample != nil {
		for _, row := range written {
			for key, item := range pending {
				if key.Email == row.Email && item.at == row.LastSubFetch {
					sample(row, now.Sub(item.admitted))
					break
				}
			}
		}
	}
	return err
}

func writeSubscriptionFetchBatch(tx *gorm.DB, pending map[SubscriptionFetchIdentity]pendingSubscriptionFetch, result *[]persistedSubscriptionFetch) error {
	const value = "(CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS BIGINT))"
	values := make([]string, 0, len(pending))
	args := make([]any, 0, len(pending)*6)
	for key, item := range pending {
		values = append(values, value)
		args = append(args, key.ClientID, key.InboundID, key.Email, key.SubID, key.Revision, item.at)
	}
	var clientLock, membershipLock string
	if tx.Name() == database.DialectPostgres {
		clientLock, membershipLock = "ORDER BY c.id FOR SHARE OF c", "FOR SHARE OF ci"
	}
	query := fmt.Sprintf(`
WITH observations(client_id, inbound_id, email, sub_id, revision, observed_at) AS (VALUES %s),
eligible AS (
  SELECT o.email, o.observed_at FROM observations o
  JOIN clients c ON c.id = o.client_id AND c.email = o.email AND c.sub_id = o.sub_id AND c.snapshot_revision = o.revision
  WHERE o.inbound_id = 0 OR EXISTS (
    SELECT 1 FROM client_inbounds ci WHERE ci.client_id = c.id AND ci.inbound_id = o.inbound_id %s
  )
  %s
), latest AS (
  SELECT email, MAX(observed_at) AS observed_at FROM eligible GROUP BY email
)
UPDATE client_traffics SET last_sub_fetch = latest.observed_at FROM latest
WHERE client_traffics.email = latest.email AND (client_traffics.last_sub_fetch IS NULL OR client_traffics.last_sub_fetch < latest.observed_at)
RETURNING client_traffics.email, client_traffics.last_sub_fetch`, strings.Join(values, ", "), membershipLock, clientLock)
	return tx.Raw(query, args...).Scan(result).Error
}
