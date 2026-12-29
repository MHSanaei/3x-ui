package runtime

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

type inboundReconcileAttemptKey struct{}

// ErrInboundPushUnanswered marks a push that was sent and got no answer: the node may have taken it.
var ErrInboundPushUnanswered = errors.New("no answer from the node")

// AnsweredByNode reports that err is the node's own answer, and not one of a proxy before it or none at all.
func AnsweredByNode(err error) bool {
	var refused *remoteAPIError
	var rejection wirecodec.InboundConfigRejection
	var tooLarge *InboundConfigTooLargeError
	var status *remoteHTTPError
	return errors.As(err, &refused) || errors.As(err, &rejection) || errors.As(err, &tooLarge) ||
		errors.As(err, &status) && status.code < http.StatusInternalServerError
}

// ErrInboundReconcileCoolingDown keeps the desired revision dirty without
// logging the same rejection on ticks that did not make an attempt.
var ErrInboundReconcileCoolingDown = errors.New("inbound config retry is cooling down")

type inboundReconcileRetry struct {
	fingerprint string
	inboundID   int
	attempt     int
	next        time.Time
	// overFallback is the refusal of a fallback rule: the inbound is worth a push without it meanwhile.
	overFallback error
}

func (r inboundReconcileRetry) samePayload(other inboundReconcileRetry) bool {
	return r.fingerprint == other.fingerprint && r.inboundID == other.inboundID
}

// dropInboundRetries runs with mu held.
func (r *Remote) dropInboundRetries(drop func(tag string, retry inboundReconcileRetry) bool) {
	for tag, retries := range r.inboundRetries {
		kept := slices.DeleteFunc(retries, func(retry inboundReconcileRetry) bool { return drop(tag, retry) })
		if r.inboundRetries[tag] = kept; len(kept) == 0 {
			delete(r.inboundRetries, tag)
		}
	}
}

func (r inboundReconcileRetry) coolingDown() error {
	if r.overFallback != nil {
		return fmt.Errorf("%w: %w", ErrInboundReconcileCoolingDown, r.overFallback)
	}
	return ErrInboundReconcileCoolingDown
}

func (r *Remote) reconcileInboundAt(ctx context.Context, ib *model.Inbound, held *RemoteInboundOption, now func() time.Time) (bool, error) {
	return r.reconcileInboundFrom(ctx, ib, ib, held, false, now)
}

// ReconcileAlias pushes ib over held, the node's copy of it under a name of its own. Its tag on the node can
// be that of another inbound meanwhile, so it is not looked up by it.
func (r *Remote) ReconcileAlias(ctx context.Context, ib *model.Inbound, held RemoteInboundOption) (bool, error) {
	r.AdoptInboundAlias(ib, held)
	return r.reconcileInboundFrom(ctx, ib, ib, &held, true, time.Now)
}

// PlaceInbound pushes placed, ib with another tag or listener than its own, over the node's copy of ib. It
// is one step on ib's way to its own place, so a refusal delays ib's next push like one of ib itself.
func (r *Remote) PlaceInbound(ctx context.Context, ib, placed *model.Inbound, held RemoteInboundOption) error {
	_, err := r.reconcileInboundFrom(ctx, ib, placed, &held, false, time.Now)
	return err
}

// reconcileInboundFrom sends ib as sent over held, or makes it when the node has none. An alias keeps its other tag.
func (r *Remote) reconcileInboundFrom(ctx context.Context, ib, sent *model.Inbound, held *RemoteInboundOption, alias bool, now func() time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	generation := database.ConnectionGeneration()
	fp := wireFingerprint(wireInbound(ib, r.node.Id))
	r.mu.Lock()
	r.resetInboundRetriesForGeneration(generation)
	identity := r.snapshotEpochs.identity
	previous, pushed := r.pushedFP[sent.Tag]
	retry := inboundReconcileRetry{fingerprint: fp, inboundID: ib.Id}
	if i := slices.IndexFunc(r.inboundRetries[ib.Tag], retry.samePayload); i >= 0 {
		retry = r.inboundRetries[ib.Tag][i]
	}
	r.mu.Unlock()
	sentFp := fp
	if sent != ib {
		sentFp = wireFingerprint(wireInbound(sent, r.node.Id))
	}
	keepsTag := held != nil && (alias || r.node.TagThere(held.Tag) == r.node.TagThere(sent.Tag))
	// The stored baseline follows what the node changed itself, this memory of the last push may not have.
	stillThere := ib.NodeDeliveredFp == "" || ib.NodeDeliveredFp == sentFp
	if keepsTag && pushed && stillThere && previous.fingerprint == sentFp && previous.inboundID == ib.Id {
		return false, nil
	}
	if now().Before(retry.next) {
		return false, retry.coolingDown()
	}
	var attempted bool
	requestCtx := context.WithValue(ctx, inboundReconcileAttemptKey{}, &attempted)
	var err error
	if held != nil {
		err = r.updateInboundAt(requestCtx, held.Id, held.Tag, sent)
	} else {
		r.forgetInbound(ib.Tag, false)
		err = r.AddInbound(requestCtx, ib)
	}
	if err == nil {
		return true, nil
	}
	unanswered := attempted && !AnsweredByNode(err)
	if ctxErr := ctx.Err(); ctxErr != nil && (!attempted || !errors.Is(ctxErr, context.DeadlineExceeded)) {
		if unanswered {
			return false, fmt.Errorf("%w: %w", ErrInboundPushUnanswered, ctxErr)
		}
		return false, ctxErr
	}
	if unanswered {
		err = fmt.Errorf("%w: %w", ErrInboundPushUnanswered, err)
	}
	if generation != database.ConnectionGeneration() {
		return false, context.Canceled
	}

	if errors.Is(err, wirecodec.InboundValidationFailed) && strings.Contains(sent.Settings, `"fallbacks"`) {
		// v3.13.0 refuses a fallback like any other setting.
		err = fmt.Errorf("%w: %w", wirecodec.InboundFallbackInvalid, err)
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
	retry.next = now().Add(min(base<<min(retry.attempt-1, 4), time.Minute) + rand.N(2*time.Second))
	r.mu.Lock()
	if r.inboundRetryGeneration != generation || r.snapshotEpochs.identity != identity {
		r.mu.Unlock()
		return false, context.Canceled
	}
	if retry.overFallback = nil; errors.Is(err, wirecodec.InboundFallbackInvalid) {
		retry.overFallback = err
	}
	if r.inboundRetries == nil {
		r.inboundRetries = make(map[string][]inboundReconcileRetry)
	}
	refused := append(slices.DeleteFunc(r.inboundRetries[ib.Tag], retry.samePayload), retry)
	r.inboundRetries[ib.Tag] = refused[max(0, len(refused)-2):]
	r.mu.Unlock()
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
	r.dropInboundRetries(func(tag string, retry inboundReconcileRetry) bool {
		id, exists := live[tag]
		return !exists || id != retry.inboundID
	})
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
