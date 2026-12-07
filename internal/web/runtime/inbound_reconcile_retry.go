package runtime

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const maxInboundReconcileRetries = 128

// ErrInboundReconcileCoolingDown keeps the desired revision dirty without
// logging the same rejection on ticks that did not make an attempt.
var ErrInboundReconcileCoolingDown = errors.New("inbound config retry is cooling down")

type inboundReconcileRetry struct {
	fingerprint string
	inboundID   int
	attempt     int
	next        time.Time
}

func (r *Remote) reconcileInboundAt(ctx context.Context, ib *model.Inbound, existsOnNode bool, now func() time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	fp := wireFingerprint(wireInbound(ib, r.node.Id))
	r.mu.RLock()
	previous, pushed := r.pushedFP[ib.Tag]
	retry := r.inboundRetries[ib.Tag]
	r.mu.RUnlock()
	if retry.fingerprint != fp || retry.inboundID != ib.Id {
		retry = inboundReconcileRetry{fingerprint: fp, inboundID: ib.Id}
	}
	if existsOnNode && pushed && previous.fingerprint == fp {
		r.clearInboundReconcileRetry(ib.Tag)
		return false, nil
	}
	if now().Before(retry.next) {
		return false, ErrInboundReconcileCoolingDown
	}
	var err error
	if existsOnNode {
		err = r.UpdateInbound(ctx, ib, ib)
	} else {
		r.ForgetInbound(ib.Tag)
		err = r.AddInbound(ctx, ib)
	}
	if err == nil {
		r.clearInboundReconcileRetry(ib.Tag)
		return true, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	base := 5 * time.Second
	var statusErr *remoteHTTPError
	if errors.As(err, &statusErr) {
		switch statusErr.code {
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
			base = 15 * time.Second
		}
	}
	retry.attempt = min(retry.attempt+1, 30)
	at := now()
	retry.next = at.Add(min(base<<min(retry.attempt-1, 4), time.Minute) + rand.N(2*time.Second))
	r.storeInboundReconcileRetry(ib.Tag, retry, at)

	var apiErr *remoteAPIError
	if errors.As(err, &apiErr) {
		// Legacy success=false messages may contain request input.
		err = errors.New("receiver reported an inbound validation or apply failure")
	}
	return false, fmt.Errorf("revision %.12s attempt %d, next retry %s: %w", fp, retry.attempt, retry.next.UTC().Format(time.RFC3339), err)
}

func (r *Remote) clearInboundReconcileRetry(tag string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.inboundRetries, tag)
}

func (r *Remote) storeInboundReconcileRetry(tag string, retry inboundReconcileRetry, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inboundRetries == nil {
		r.inboundRetries = make(map[string]inboundReconcileRetry)
	}
	if _, exists := r.inboundRetries[tag]; !exists && len(r.inboundRetries) >= maxInboundReconcileRetries {
		// Prefer retaining active delays. The least recent record is evicted.
		var oldestTag string
		var oldest time.Time
		for key, existing := range r.inboundRetries {
			if oldest.IsZero() || existing.next.Before(oldest) {
				oldestTag, oldest = key, existing.next
			}
		}
		if now.Before(oldest) {
			return
		}
		delete(r.inboundRetries, oldestTag)
	}
	r.inboundRetries[tag] = retry
}
