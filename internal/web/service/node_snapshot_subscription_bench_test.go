package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type subscriptionProbeResult struct {
	offered, admitted, persisted, coalesced, dropped, producerDropped, errors uint64
	maxBacklog                                                                int
	maxAge                                                                    time.Duration
	admission, persistence                                                    []time.Duration
	last                                                                      map[string]int64
}

// Offer four concurrent requests every 50 ms for 20 seconds, independent of the writer.
func sampleOpenLoopSubscriptionFetches(t *testing.T, db *gorm.DB, targets []model.ClientRecord) func() subscriptionProbeResult {
	t.Helper()
	var subIDs []string
	groups := make(map[string]int)
	for _, row := range targets {
		if groups[row.SubID] == 0 {
			subIDs = append(subIDs, row.SubID)
		}
		groups[row.SubID]++
	}
	var latencyMu sync.Mutex
	result := subscriptionProbeResult{last: make(map[string]int64)}
	touch, finish := subscriptionProbeAdapter(t, db, subIDs, func(email string, stamp int64, latency time.Duration) {
		latencyMu.Lock()
		defer latencyMu.Unlock()
		result.last[email] = max(result.last[email], stamp)
		result.persistence = append(result.persistence, latency)
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		var workers sync.WaitGroup
		defer workers.Wait()
		slots := make(chan struct{}, 16)
		for burst := range 400 {
			select {
			case <-t.Context().Done():
				return
			case <-tick.C:
			}
			for i := range 4 {
				subID := subIDs[(burst+i)%len(subIDs)]
				members := uint64(groups[subID])
				result.offered += members
				select {
				case slots <- struct{}{}:
					workers.Go(func() {
						defer func() { <-slots }()
						start := time.Now()
						touch(t.Context(), subID, start.UnixMilli())
						latencyMu.Lock()
						result.admission = append(result.admission, time.Since(start))
						latencyMu.Unlock()
					})
				default:
					result.producerDropped += members
				}
			}
		}
	}()
	return func() subscriptionProbeResult {
		<-done
		finish(&result)
		return result
	}
}

func subscriptionProbeAdapter(t *testing.T, db *gorm.DB, subIDs []string, sampled func(string, int64, time.Duration)) (func(context.Context, string, int64), func(*subscriptionProbeResult)) {
	t.Helper()
	groups := make(map[string][]SubscriptionFetchIdentity, len(subIDs))
	for _, subID := range subIDs {
		groups[subID] = fetchTestIdentities(t, db, subID)
	}
	generation := database.ConnectionGeneration()
	twMu.Lock()
	queue := twAdmission.fetches
	queue.sample = func(row persistedSubscriptionFetch, elapsed time.Duration) {
		sampled(row.Email, row.LastSubFetch, elapsed)
	}
	twMu.Unlock()
	return func(ctx context.Context, subID string, stamp int64) {
			QueueSubscriptionFetch(ctx, generation, groups[subID], stamp, 0)
		}, func(result *subscriptionProbeResult) {
			StopTrafficWriter()
			stats := queue.stats
			result.admitted, result.persisted, result.coalesced, result.dropped, result.errors = stats.admitted, stats.persisted, stats.coalesced, stats.dropped, stats.errors
			result.maxBacklog, result.maxAge = stats.maxBacklog, stats.maxAge
			StartTrafficWriter()
		}
}
