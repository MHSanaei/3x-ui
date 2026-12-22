package runtime

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sort"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

type inboundReconcileAttemptKey struct{}

// ErrInboundReconcileCoolingDown keeps the desired revision dirty without
// logging the same rejection on ticks that did not make an attempt.
var ErrInboundReconcileCoolingDown = errors.New("inbound config retry is cooling down")

type inboundReconcileRetry struct {
	fingerprint   string
	inboundID     int
	attempt       int
	next          time.Time
	stageBlocked  bool
	stageNoticeAt time.Time
}

func (r *Remote) reconcileInboundAt(ctx context.Context, ib *model.Inbound, existsOnNode bool, now func() time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	generation := database.ConnectionGeneration()
	fp := wireFingerprint(wireInbound(ib, r.node.Id))
	r.mu.Lock()
	r.resetInboundRetriesForGeneration(generation)
	identity := r.snapshotEpochs.identity
	previous, pushed := r.pushedFP[ib.Tag]
	retry := r.inboundRetries[ib.Tag]
	r.mu.Unlock()
	if retry.fingerprint != fp || retry.inboundID != ib.Id {
		noticeAt := retry.stageNoticeAt
		if retry.inboundID != ib.Id {
			noticeAt = time.Time{}
		}
		retry = inboundReconcileRetry{fingerprint: fp, inboundID: ib.Id, stageNoticeAt: noticeAt}
	}
	if existsOnNode && pushed && previous.fingerprint == fp && previous.inboundID == ib.Id {
		return false, nil
	}
	// A changed opt-in/capability can resume a blocked revision immediately.
	if now().Before(retry.next) && !(retry.stageBlocked && r.nodeSupportsStagedConfig()) {
		return false, ErrInboundReconcileCoolingDown
	}
	var attempted bool
	requestCtx := context.WithValue(ctx, inboundReconcileAttemptKey{}, &attempted)
	var err error
	if existsOnNode {
		err = r.UpdateInbound(requestCtx, ib, ib)
	} else {
		r.forgetInbound(ib.Tag, false)
		err = r.AddInbound(requestCtx, ib)
	}
	if err == nil {
		return true, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil && (!attempted || !errors.Is(ctxErr, context.DeadlineExceeded)) {
		return false, ctxErr
	}
	if generation != database.ConnectionGeneration() {
		return false, context.Canceled
	}

	base := 5 * time.Second
	var statusErr *remoteHTTPError
	var rejection wirecodec.InboundConfigRejection
	var sizeError *InboundConfigTooLargeError
	switch {
	case errors.As(err, &sizeError):
		base = 15 * time.Second
	case errors.As(err, &rejection) && rejection != wirecodec.InboundApplyFailed:
		base = 15 * time.Second
	case errors.As(err, &statusErr):
		switch statusErr.code {
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
			base = 15 * time.Second
		}
	}
	retry.attempt = min(retry.attempt+1, 30)
	retry.stageBlocked = errors.Is(err, ErrInboundStageDisabled)
	quietStageBlock := false
	if retry.stageBlocked {
		// First refusal is actionable; repeat at most hourly per inbound, even
		// when its desired revision changes. The ordinary retry map owns this
		// state, so deletion/replacement/success naturally clears it.
		current := now()
		quietStageBlock = current.Before(retry.stageNoticeAt)
		if !quietStageBlock {
			retry.stageNoticeAt = current.Add(time.Hour)
		}
		retry.next = retry.stageNoticeAt
	} else {
		retry.next = now().Add(min(base<<min(retry.attempt-1, 4), time.Minute) + rand.N(2*time.Second))
	}
	r.mu.Lock()
	if r.inboundRetryGeneration != generation || r.snapshotEpochs.identity != identity {
		r.mu.Unlock()
		return false, context.Canceled
	}
	if r.inboundRetries == nil {
		r.inboundRetries = make(map[string]inboundReconcileRetry)
	}
	r.inboundRetries[ib.Tag] = retry
	r.mu.Unlock()
	if quietStageBlock {
		return false, ErrInboundReconcileCoolingDown
	}
	return false, fmt.Errorf("revision %.12s attempt %d, next retry %s: %w", fp, retry.attempt, retry.next.UTC().Format(time.RFC3339), err)
}

// BeginInboundReconcile prunes retries to the current desired roster, so memory
// is bounded by persisted inbounds and no rejected revision loses its delay to
// cache pressure. The ordered roster is also used to resume a budgeted sweep.
func (r *Remote) BeginInboundReconcile(inbounds []*model.Inbound) (int, func(int)) {
	live := make(map[string]int, len(inbounds))
	for _, ib := range inbounds {
		live[ib.Tag] = ib.Id
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resetInboundRetriesForGeneration(database.ConnectionGeneration())
	for tag, retry := range r.inboundRetries {
		if id, exists := live[tag]; !exists || id != retry.inboundID {
			delete(r.inboundRetries, tag)
		}
	}
	index := sort.Search(len(inbounds), func(i int) bool { return inbounds[i].Id >= r.nextInboundReconcileID })
	if index == len(inbounds) {
		index = 0
	}
	generation, identity := r.inboundRetryGeneration, r.snapshotEpochs.identity
	return index, func(id int) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if generation == database.ConnectionGeneration() && identity == r.snapshotEpochs.identity {
			r.nextInboundReconcileID = id
		}
	}
}

func (r *Remote) resetInboundRetriesForGeneration(generation uint64) {
	if r.inboundRetryGeneration != generation {
		r.inboundRetryGeneration = generation
		clear(r.inboundRetries)
		clear(r.pushedFP)
		r.nextInboundReconcileID = 0
	}
}
