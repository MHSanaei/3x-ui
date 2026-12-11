package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"gorm.io/gorm"
)

const (
	trafficWriterQueueSize           = 256
	trafficWriterSubmitTimeout       = 5 * time.Second
	trafficWriterPresenceAdminBudget = 2
)

const (
	writerBgPresence uint8 = iota
	writerBgAccounting
	writerBgFetches
	writerBgLaneCount
)

var errPresenceWriteSuperseded = errors.New("presence write superseded")

type trafficWriteRequest struct {
	apply func() error
	done  chan error
}

type presenceWriteSlot struct {
	generation uint64
	req        *trafficWriteRequest
}

// presenceWriteQueue coalesces at most one pending presence publication per node.
type presenceWriteQueue struct {
	mu      sync.Mutex
	pending map[int]presenceWriteSlot
	order   []int
	wake    chan struct{}
}

func newPresenceWriteQueue() *presenceWriteQueue {
	return &presenceWriteQueue{
		pending: make(map[int]presenceWriteSlot),
		wake:    make(chan struct{}, 1),
	}
}

func (q *presenceWriteQueue) enqueue(nodeID int, generation uint64, req *trafficWriteRequest) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if prev, exists := q.pending[nodeID]; exists {
		if generation > 0 && prev.generation > generation {
			return errPresenceWriteSuperseded
		}
		q.pending[nodeID] = presenceWriteSlot{generation: generation, req: req}
		select {
		case prev.req.done <- errPresenceWriteSuperseded:
		default:
		}
	} else {
		q.pending[nodeID] = presenceWriteSlot{generation: generation, req: req}
		q.order = append(q.order, nodeID)
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return nil
}

func (q *presenceWriteQueue) pop() *trafficWriteRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.order) > 0 {
		id := q.order[0]
		q.order = q.order[1:]
		if slot, ok := q.pending[id]; ok {
			delete(q.pending, id)
			if len(q.pending) > 0 {
				select {
				case q.wake <- struct{}{}:
				default:
				}
			}
			return slot.req
		}
	}
	return nil
}

func (q *presenceWriteQueue) cancel(nodeID int, req *trafficWriteRequest) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	slot, ok := q.pending[nodeID]
	if !ok || slot.req != req {
		return false
	}
	delete(q.pending, nodeID)
	q.order = slices.DeleteFunc(q.order, func(id int) bool { return id == nodeID })
	return true
}

func (q *presenceWriteQueue) len() int {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending)
}

func (q *presenceWriteQueue) hasPending() bool {
	return q.len() > 0
}

type trafficWriterAdmission struct {
	closing chan struct{}
	pending sync.WaitGroup
	fetches *subscriptionFetchQueue
}

type serializedTxContextKey struct{}

var (
	twMu            sync.Mutex
	twAdminQueue    chan *trafficWriteRequest
	twBgQueue       chan *trafficWriteRequest
	twPresenceQueue *presenceWriteQueue
	twCtx           context.Context
	twCancel        context.CancelFunc
	twDone          chan struct{}
	twApplyMu       sync.Mutex
	twAdmission     *trafficWriterAdmission
)

// StartTrafficWriter spins up the serial writer goroutine. Safe to call again
// after StopTrafficWriter — each Start/Stop cycle gets fresh channels. The
// previous sync.Once-based implementation deadlocked after a SIGHUP-driven
// panel restart: Stop killed the consumer goroutine but Once prevented Start
// from spawning a new one, so every later submitTrafficWrite blocked forever
// on <-req.done with no consumer (including the AddTraffic call inside
// XrayService.GetXrayConfig that runs from startTask).
func StartTrafficWriter() {
	twMu.Lock()
	defer twMu.Unlock()

	if twCancel != nil && twDone != nil {
		select {
		case <-twDone:
			clearTrafficWriterState()
		default:
			return
		}
	}

	adminQueue := make(chan *trafficWriteRequest, trafficWriterQueueSize)
	bgQueue := make(chan *trafficWriteRequest, trafficWriterQueueSize)
	presenceQueue := newPresenceWriteQueue()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	twAdminQueue = adminQueue
	twBgQueue = bgQueue
	twPresenceQueue = presenceQueue
	twCtx = ctx
	twCancel = cancel
	twDone = done
	fetches := &subscriptionFetchQueue{wake: make(chan struct{}, 1)}
	twAdmission = &trafficWriterAdmission{closing: make(chan struct{}), fetches: fetches}

	go runTrafficWriter(ctx, adminQueue, bgQueue, presenceQueue, fetches, done)
}

// StopTrafficWriter cancels the writer context and waits for the goroutine to
// drain any pending requests before returning. Resets the package state so a
// subsequent StartTrafficWriter can spawn a fresh consumer.
func StopTrafficWriter() {
	twMu.Lock()
	cancel := twCancel
	done := twDone
	if cancel == nil || done == nil {
		twMu.Unlock()
		return
	}
	admission := twAdmission
	select {
	case <-admission.closing:
	default:
		close(admission.closing)
	}
	twMu.Unlock()

	admission.pending.Wait()
	cancel()
	<-done

	twMu.Lock()
	if twDone == done {
		clearTrafficWriterState()
	}
	twMu.Unlock()
}

func clearTrafficWriterState() {
	twAdminQueue = nil
	twBgQueue = nil
	twPresenceQueue = nil
	twCtx = nil
	twCancel = nil
	twDone = nil
	twAdmission = nil
}

// trafficWriterQueueLen is the test's view of all lanes' pending requests.
func trafficWriterQueueLen() int {
	twMu.Lock()
	defer twMu.Unlock()
	return len(twAdminQueue) + len(twBgQueue) + twPresenceQueue.len()
}

// One goroutine serves all lanes so no two serialized writes overlap (#6035, #7446).
// Presence, accounting, and fetch flushes share non-admin turns round-robin.
func runTrafficWriter(ctx context.Context, adminQueue, bgQueue chan *trafficWriteRequest, presence *presenceWriteQueue, fetches *subscriptionFetchQueue, done chan struct{}) {
	defer close(done)
	defer func() {
		drainTrafficWriter(adminQueue, bgQueue, presence)
		_ = safeApply(fetches.flush)
	}()
	bgTurn := writerBgPresence
	adminStreak := 0
	for {
		if ctx.Err() != nil {
			return
		}
		if adminStreak >= trafficWriterPresenceAdminBudget {
			if req := presence.pop(); req != nil {
				req.done <- safeApply(req.apply)
				adminStreak = 0
				bgTurn = writerBgFetches
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case req := <-adminQueue:
			req.done <- safeApply(req.apply)
			if presence.hasPending() {
				adminStreak++
			} else {
				adminStreak = 0
			}
			continue
		default:
		}
		adminStreak = 0
		if runNextTrafficWriterBackgroundTurn(&bgTurn, bgQueue, presence, fetches) {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case req := <-adminQueue:
			req.done <- safeApply(req.apply)
			if presence.hasPending() {
				adminStreak++
			}
		case <-presence.wake:
			if req := presence.pop(); req != nil {
				req.done <- safeApply(req.apply)
				bgTurn = writerBgAccounting
			}
		case req := <-bgQueue:
			req.done <- safeApply(req.apply)
			bgTurn = writerBgFetches
		case <-fetches.wake:
			_ = safeApply(fetches.flush)
			bgTurn = writerBgPresence
		}
	}
}

func runNextTrafficWriterBackgroundTurn(bgTurn *uint8, bgQueue chan *trafficWriteRequest, presence *presenceWriteQueue, fetches *subscriptionFetchQueue) bool {
	for offset := range writerBgLaneCount {
		switch (*bgTurn + offset) % writerBgLaneCount {
		case writerBgPresence:
			if req := presence.pop(); req != nil {
				req.done <- safeApply(req.apply)
				*bgTurn = writerBgAccounting
				return true
			}
		case writerBgAccounting:
			select {
			case req := <-bgQueue:
				req.done <- safeApply(req.apply)
				*bgTurn = writerBgFetches
				return true
			default:
			}
		case writerBgFetches:
			select {
			case <-fetches.wake:
				_ = safeApply(fetches.flush)
				*bgTurn = writerBgPresence
				return true
			default:
			}
		}
	}
	return false
}

// drainTrafficWriter finishes every request already queued on shutdown so no
// admitted write or presence transition is dropped.
func drainTrafficWriter(adminQueue, bgQueue chan *trafficWriteRequest, presence *presenceWriteQueue) {
	for {
		drained := false
		select {
		case req := <-adminQueue:
			req.done <- safeApply(req.apply)
			drained = true
		default:
		}
		if req := presence.pop(); req != nil {
			req.done <- safeApply(req.apply)
			drained = true
		}
		select {
		case req := <-bgQueue:
			req.done <- safeApply(req.apply)
			drained = true
		default:
		}
		if !drained {
			return
		}
	}
}

// runSerializedTx runs fn inside one DB transaction on the shared serial
// traffic-writer goroutine, so it can never execute concurrently with the
// @every 5s traffic poll (AddTraffic). Both touch the hot client_traffics and
// inbounds rows, and they acquire them in opposite order (the poll locks
// inbounds then client_traffics; an admin client/inbound mutation does the
// reverse), which Postgres aborts as a deadlock (SQLSTATE 40P01). Routing every
// such mutation through this single writer removes that contention entirely.
//
// Keep network I/O (node pushes) OUT of fn: holding the single writer across a
// remote node call would stall all traffic accounting for up to the remote
// timeout. Apply runtime changes after this returns.
func runSerializedTx(fn func(tx *gorm.DB) error) error {
	return runSerializedTxThen(fn, nil)
}

// afterCommit runs on the writer in commit order and must not wait or perform I/O.
func runSerializedTxThen(fn func(tx *gorm.DB) error, afterCommit func()) error {
	return runSerializedTxContextThen(context.Background(), fn, afterCommit)
}

func runSerializedTxContextThen(ctx context.Context, fn func(tx *gorm.DB) error, afterCommit func()) error {
	return submitTrafficWriteContext(ctx, func() error {
		db := database.GetDB()
		state := &serializedTx{}
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := database.LockPostgresWriter(tx); err != nil {
				return err
			}
			ctx := context.WithValue(tx.Statement.Context, serializedTxContextKey{}, state)
			return fn(tx.WithContext(ctx))
		})
		if err == nil {
			// Still on the writer, so no node merge runs between the commit and the lift.
			withdrawClientTombstones(state.createdClientEmails...)
			applySerializedTxSettingsCacheOps(db, state.settingsCacheOps)
			if afterCommit != nil {
				afterCommit()
			}
		}
		return err
	}, false)
}

// serializedTx carries what may only take effect once its transaction commits.
type serializedTx struct {
	createdClientEmails []string
	settingsCacheOps    map[int]*fastSettingsIndex
}

func (s *serializedTx) stageSettingsCache(inboundId int, idx *fastSettingsIndex) {
	if s == nil {
		return
	}
	if s.settingsCacheOps == nil {
		s.settingsCacheOps = make(map[int]*fastSettingsIndex)
	}
	s.settingsCacheOps[inboundId] = idx
}

func (s *serializedTx) markSettingsDirty(inboundId int) {
	if s == nil {
		return
	}
	if s.settingsCacheOps == nil {
		s.settingsCacheOps = make(map[int]*fastSettingsIndex)
	}
	s.settingsCacheOps[inboundId] = nil
}

func serializedTxOf(tx *gorm.DB) *serializedTx {
	if tx == nil || tx.Statement == nil || tx.Statement.Context == nil {
		return nil
	}
	state, _ := tx.Statement.Context.Value(serializedTxContextKey{}).(*serializedTx)
	return state
}

func isSerializedTx(tx *gorm.DB) bool {
	return serializedTxOf(tx) != nil
}

// safeApply holds twApplyMu so an inline fallback (no writer, or shutdown drain)
// never runs beside another write: overlapping resets switched a client back off.
func safeApply(fn func() error) (err error) {
	twApplyMu.Lock()
	defer twApplyMu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("traffic writer panic: %v", r)
			logger.Error(err.Error())
		}
	}()
	return fn()
}

// submitTrafficWrite runs fn on the serial writer's admin lane, ahead of any
// queued periodic work (the traffic poll, the node sync merges).
func submitTrafficWrite(fn func() error) error {
	return submitTrafficWriteLane(fn, false)
}

// submitTrafficWriteBackground runs fn on the periodic lane (the 5s traffic poll
// and node snapshot merges), served only when no admin-lane write is queued.
func submitTrafficWriteBackground(fn func() error) error {
	return submitTrafficWriteLane(fn, true)
}

func submitTrafficWriteLane(fn func() error, background bool) error {
	return submitTrafficWriteContext(context.Background(), fn, background)
}

func submitTrafficWriteContext(requestCtx context.Context, fn func() error, background bool) error {
	if err := requestCtx.Err(); err != nil {
		return err
	}
	end, allowed := beginDatabaseWork(true)
	if !allowed {
		return ErrDatabaseRestoring
	}
	defer end()
	var started atomic.Bool
	req := &trafficWriteRequest{apply: func() error {
		if !started.CompareAndSwap(false, true) || requestCtx.Err() != nil {
			return requestCtx.Err()
		}
		return fn()
	}, done: make(chan error, 1)}

	queued, err := enqueueTrafficWrite(requestCtx, req, background)
	if err != nil {
		return err
	}
	if !queued {
		return safeApply(req.apply)
	}
	select {
	case <-requestCtx.Done():
		// A canceled queue entry cannot touch the DB after its restore admission ends.
		if started.CompareAndSwap(false, true) {
			return requestCtx.Err()
		}
	case err := <-req.done:
		return err
	}
	return <-req.done
}

// enqueueTrafficWrite transfers the request only when it returns true.
func enqueueTrafficWrite(ctx context.Context, req *trafficWriteRequest, background bool) (bool, error) {
	twMu.Lock()
	queue := twAdminQueue
	if background {
		queue = twBgQueue
	}
	admission := twAdmission
	if admission == nil {
		twMu.Unlock()
		return false, nil
	}
	select {
	case <-admission.closing:
		twMu.Unlock()
		return false, nil
	default:
	}
	// Shutdown drains after all registered senders have left queue admission.
	admission.pending.Add(1)
	twMu.Unlock()
	defer admission.pending.Done()

	timer := time.NewTimer(trafficWriterSubmitTimeout)
	defer timer.Stop()
	select {
	case queue <- req:
		return true, nil
	case <-admission.closing:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		return false, errors.New("traffic writer queue full")
	}
}

// submitTrafficWritePresenceContext runs a short presence fence on the serial
// writer with bounded per-node coalescing and fair admission (#7446).
func submitTrafficWritePresenceContext(requestCtx context.Context, nodeID int, generation uint64, fn func() error) error {
	if nodeID <= 0 {
		return submitTrafficWriteContext(requestCtx, fn, true)
	}
	if err := requestCtx.Err(); err != nil {
		return err
	}
	end, allowed := beginDatabaseWork(true)
	if !allowed {
		return ErrDatabaseRestoring
	}
	defer end()
	req := &trafficWriteRequest{apply: func() error {
		if err := requestCtx.Err(); err != nil {
			return err
		}
		return fn()
	}, done: make(chan error, 1)}

	queue, queued, err := enqueuePresenceWrite(nodeID, generation, req)
	if err != nil {
		return err
	}
	if !queued {
		return safeApply(req.apply)
	}
	select {
	case <-requestCtx.Done():
		if queue.cancel(nodeID, req) {
			return requestCtx.Err()
		}
	case err := <-req.done:
		return err
	}
	return <-req.done
}

func enqueuePresenceWrite(nodeID int, generation uint64, req *trafficWriteRequest) (*presenceWriteQueue, bool, error) {
	twMu.Lock()
	queue := twPresenceQueue
	admission := twAdmission
	if admission == nil || queue == nil {
		twMu.Unlock()
		return nil, false, nil
	}
	select {
	case <-admission.closing:
		twMu.Unlock()
		return nil, false, nil
	default:
	}
	admission.pending.Add(1)
	twMu.Unlock()
	defer admission.pending.Done()

	if err := queue.enqueue(nodeID, generation, req); err != nil {
		return nil, false, err
	}
	return queue, true, nil
}
