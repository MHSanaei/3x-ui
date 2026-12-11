package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"gorm.io/gorm"
)

const (
	trafficWriterQueueSize     = 256
	trafficWriterSubmitTimeout = 5 * time.Second
)

type trafficWriteRequest struct {
	apply func() error
	done  chan error
}

type trafficWriterAdmission struct {
	closing chan struct{}
	pending sync.WaitGroup
	fetches *subscriptionFetchQueue
}

type serializedTxContextKey struct{}

var (
	twMu         sync.Mutex
	twAdminQueue chan *trafficWriteRequest
	twBgQueue    chan *trafficWriteRequest
	twCtx        context.Context
	twCancel     context.CancelFunc
	twDone       chan struct{}
	twApplyMu    sync.Mutex
	twAdmission  *trafficWriterAdmission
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
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	twAdminQueue = adminQueue
	twBgQueue = bgQueue
	twCtx = ctx
	twCancel = cancel
	twDone = done
	fetches := &subscriptionFetchQueue{wake: make(chan struct{}, 1)}
	twAdmission = &trafficWriterAdmission{closing: make(chan struct{}), fetches: fetches}

	go runTrafficWriter(ctx, adminQueue, bgQueue, fetches, done)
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
	twCtx = nil
	twCancel = nil
	twDone = nil
	twAdmission = nil
}

// trafficWriterQueueLen is the test's view of both lanes' pending requests.
func trafficWriterQueueLen() int {
	twMu.Lock()
	defer twMu.Unlock()
	return len(twAdminQueue) + len(twBgQueue)
}

// One goroutine serves both lanes (no two writes side by side — the Postgres
// deadlock guard c5d31de4e; the admin lane is preferred over the 5s poll and node merges, #6035).
func runTrafficWriter(ctx context.Context, adminQueue, bgQueue chan *trafficWriteRequest, fetches *subscriptionFetchQueue, done chan struct{}) {
	defer close(done)
	defer func() {
		drainTrafficWriter(adminQueue, bgQueue)
		_ = safeApply(fetches.flush)
	}()
	preferAccounting := false
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-adminQueue:
			req.done <- safeApply(req.apply)
			continue
		default:
		}
		if preferAccounting {
			select {
			case req := <-bgQueue:
				req.done <- safeApply(req.apply)
				preferAccounting = false
				continue
			default:
			}
		}
		select {
		case <-fetches.wake:
			_ = safeApply(fetches.flush)
			preferAccounting = true
			continue
		default:
		}
		select {
		case <-ctx.Done():
			return
		case req := <-adminQueue:
			req.done <- safeApply(req.apply)
		case req := <-bgQueue:
			req.done <- safeApply(req.apply)
			preferAccounting = false
		case <-fetches.wake:
			_ = safeApply(fetches.flush)
			preferAccounting = true
		}
	}
}

// drainTrafficWriter finishes every request already queued on shutdown, as the
// single-queue writer used to: both lanes drain until empty, so no write is dropped.
func drainTrafficWriter(adminQueue, bgQueue chan *trafficWriteRequest) {
	for {
		drained := false
		select {
		case req := <-adminQueue:
			req.done <- safeApply(req.apply)
			drained = true
		default:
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
