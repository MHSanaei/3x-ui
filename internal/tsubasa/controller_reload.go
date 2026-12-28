package tsubasa

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"
)

// reloadCountersMonotonic requires unchanged per-peer counter age and nondecreasing bytes.
// Session/flow counts may fall after credential or address changes.
func reloadCountersMonotonic(before, after UserObservation) bool {
	if before.Generation == "" || before.Generation != after.Generation ||
		before.Identity != after.Identity || !before.StartedAt.Equal(after.StartedAt) ||
		after.CapturedAt.Before(before.CapturedAt) || len(before.Users) != len(after.Users) {
		return false
	}
	old := make(map[string]ControlUser, len(before.Users))
	for _, user := range before.Users {
		if _, exists := old[user.Name]; exists {
			return false
		}
		old[user.Name] = user
	}
	for _, next := range after.Users {
		prior, ok := old[next.Name]
		if !ok || !next.Since.Equal(prior.Since) ||
			next.BytesFromClient < prior.BytesFromClient || next.BytesToClient < prior.BytesToClient {
			return false
		}
		delete(old, next.Name)
	}
	return len(old) == 0
}

// ReloadRoster permits only same-process, same-name roster edits after service binding checks.
// Other changes require reconciliation; attempted failures stop the owned process and invalidate both samples.
func (c *Controller) ReloadRoster(ctx context.Context, d InboundDraft, now time.Time) (before, after UserObservation, attempted bool, err error) {
	if ctx == nil {
		return before, after, false, errors.New("Tsubasa reload requires context")
	}
	if err := ctx.Err(); err != nil {
		return before, after, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg, on, err := ConfigForInbound(d, now)
	if err != nil || !on {
		return before, after, false, err
	}
	cfg.Binary, err = c.resolveBinary(cfg.Binary)
	if err != nil {
		return before, after, false, err
	}
	if c.prepared == nil || c.generation == "" || c.ReadyGeneration() != c.generation ||
		!c.manager.Running() || !rosterOnlyChange(c.prepared.Config, cfg) {
		return before, after, false, nil
	}
	diff := expectedRosterChange(c.prepared.Config.Clients, cfg.Clients)
	if len(diff.added)+len(diff.removed) != 0 || len(diff.changed) == 0 {
		return before, after, false, nil
	}
	body, err := json.Marshal(cfg)
	if err != nil {
		return before, after, false, errors.New("could not encode Tsubasa configuration")
	}
	fp := sha256.Sum256(body)
	fail := func(cause error) (UserObservation, UserObservation, bool, error) {
		// Authentication may already have changed; never retry an uncertain POST.
		// Stop independently of caller cancellation rather than leave stale credentials serving.
		stopErr := c.stopLocked(context.Background())
		return UserObservation{}, UserObservation{}, true, errors.Join(cause, stopErr)
	}
	if err := c.transportReady(c.prepared.Config, c.manager.pid()); err != nil {
		return fail(err)
	}
	before, err = c.observeUsersLocked(ctx)
	if err != nil {
		return fail(err)
	}
	// reloadRoster checks the exact ACK and names; Prepared.Config stays private.
	// Publish the fingerprint only after counter and identity checks succeed.
	ack, err := c.prepared.reloadRoster(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	if len(ack.Added)+len(ack.Removed)+len(ack.Final) != 0 || !diff.matches(ack) {
		return fail(errors.New("unexpected Tsubasa same-binding reload acknowledgement"))
	}
	after, err = c.observeUsersLocked(ctx)
	if err != nil {
		return fail(err)
	}
	if !reloadCountersMonotonic(before, after) {
		return fail(errors.New("Tsubasa roster reload counter identity regressed"))
	}
	if err := c.transportReady(cfg, c.manager.pid()); err != nil {
		return fail(err)
	}
	c.fingerprint = fp
	return before, after, true, nil
}
