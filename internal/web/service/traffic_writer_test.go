package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestTrafficWriterStartStopStartAcceptsWrites(t *testing.T) {
	resetTrafficWriterForTest(t)

	StartTrafficWriter()
	var writes atomic.Int32
	if err := submitTrafficWrite(func() error {
		writes.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("first submitTrafficWrite: %v", err)
	}

	StopTrafficWriter()
	StartTrafficWriter()
	if err := submitTrafficWrite(func() error {
		writes.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("second submitTrafficWrite: %v", err)
	}

	if got := writes.Load(); got != 2 {
		t.Fatalf("writes = %d, want 2", got)
	}
}

func TestTrafficWriterSubmitAfterStopRunsInline(t *testing.T) {
	resetTrafficWriterForTest(t)

	StartTrafficWriter()
	StopTrafficWriter()

	ran := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- submitTrafficWrite(func() error {
			close(ran)
			return nil
		})
	}()

	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("submitTrafficWrite did not run after traffic writer stopped")
	}
	if err := waitTrafficWriterErr(t, errCh); err != nil {
		t.Fatalf("submitTrafficWrite after stop: %v", err)
	}
}

// The inline fallback ran beside other writes, so two resets of one client
// raced and the second one switched the client back off.
func TestTrafficWriterInlineFallbackNeverOverlapsAnotherWrite(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(t *testing.T, first func())
	}{
		{"writer never started", func(t *testing.T, first func()) {
			go func() { _ = submitTrafficWrite(func() error { first(); return nil }) }()
		}},
		{"submitted while shutdown drains", func(t *testing.T, first func()) {
			StartTrafficWriter()
			go func() { _ = submitTrafficWrite(func() error { first(); return nil }) }()
			twMu.Lock()
			ctx := twCtx
			twMu.Unlock()
			go StopTrafficWriter()
			<-ctx.Done()
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetTrafficWriterForTest(t)
			entered, secondStarted := make(chan struct{}), make(chan struct{})
			var inFirst, overlapped atomic.Bool
			tt.setup(t, func() {
				inFirst.Store(true)
				close(entered)
				select {
				case <-secondStarted:
				case <-time.After(300 * time.Millisecond):
				}
				inFirst.Store(false)
			})
			<-entered
			err := submitTrafficWrite(func() error {
				overlapped.Store(inFirst.Load())
				close(secondStarted)
				return nil
			})
			if err != nil {
				t.Fatalf("second submitTrafficWrite: %v", err)
			}
			if overlapped.Load() {
				t.Fatal("inline write ran while another write was still applying")
			}
		})
	}
}

func TestTrafficWriterStopDrainsQueuedWrite(t *testing.T) {
	resetTrafficWriterForTest(t)

	StartTrafficWriter()
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstErr := make(chan error, 1)
	go func() {
		firstErr <- submitTrafficWrite(func() error {
			close(firstStarted)
			<-releaseFirst
			return nil
		})
	}()
	waitTrafficWriterSignal(t, firstStarted, "first write did not start")

	secondRan := make(chan struct{})
	secondErr := make(chan error, 1)
	go func() {
		secondErr <- submitTrafficWrite(func() error {
			close(secondRan)
			return nil
		})
	}()
	waitTrafficWriterQueued(t)

	stopDone := make(chan struct{})
	go func() {
		StopTrafficWriter()
		close(stopDone)
	}()

	select {
	case <-stopDone:
		t.Fatal("StopTrafficWriter returned before in-flight write was released")
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseFirst)
	waitTrafficWriterSignal(t, stopDone, "StopTrafficWriter did not return")
	waitTrafficWriterSignal(t, secondRan, "queued write was not drained")

	if err := waitTrafficWriterErr(t, firstErr); err != nil {
		t.Fatalf("first submitTrafficWrite: %v", err)
	}
	if err := waitTrafficWriterErr(t, secondErr); err != nil {
		t.Fatalf("second submitTrafficWrite: %v", err)
	}
}

func TestTrafficWriterConcurrentStopDuringSubmitDoesNotHang(t *testing.T) {
	resetTrafficWriterForTest(t)

	StartTrafficWriter()
	started := make(chan struct{})
	release := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- submitTrafficWrite(func() error {
			close(started)
			<-release
			return nil
		})
	}()
	waitTrafficWriterSignal(t, started, "write did not start")

	stopDone := make(chan struct{})
	go func() {
		StopTrafficWriter()
		close(stopDone)
	}()

	close(release)
	waitTrafficWriterSignal(t, stopDone, "StopTrafficWriter hung during submit")
	if err := waitTrafficWriterErr(t, errCh); err != nil {
		t.Fatalf("submitTrafficWrite during stop: %v", err)
	}
}

func resetTrafficWriterForTest(t *testing.T) {
	t.Helper()
	StopTrafficWriter()
	twMu.Lock()
	clearTrafficWriterState()
	twMu.Unlock()
	t.Cleanup(func() {
		StopTrafficWriter()
		twMu.Lock()
		clearTrafficWriterState()
		twMu.Unlock()
	})
}

func waitTrafficWriterQueued(t *testing.T) {
	t.Helper()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if trafficWriterQueueLen() > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("write was not queued")
}

func waitTrafficWriterSignal(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal(msg)
	}
}

func waitTrafficWriterErr(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for traffic writer result")
		return nil
	}
}

// parkSerializedWriter holds the single writer inside an open transaction, so a write handed to it stays queued.
func parkSerializedWriter(t *testing.T) (release func()) {
	t.Helper()
	entered := make(chan struct{})
	releaseCh := make(chan struct{})
	go func() {
		_ = submitTrafficWrite(func() error {
			return database.GetDB().Transaction(func(tx *gorm.DB) error {
				close(entered)
				<-releaseCh
				return nil
			})
		})
	}()
	waitTrafficWriterSignal(t, entered, "serial writer did not enter its transaction")
	return func() { close(releaseCh) }
}

// waitForQueuedWrite reports whether a write reached the writer queue instead of opening its own transaction.
func waitForQueuedWrite() bool {
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if trafficWriterQueueLen() > 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// A write the operator is waiting on must not queue behind the periodic work
// that keeps arriving every 5s (#6035): with both lanes filled, admin runs first.
func TestTrafficWriterAdminLanePreemptsBackgroundQueue(t *testing.T) {
	resetTrafficWriterForTest(t)

	StartTrafficWriter()
	parkStarted := make(chan struct{})
	releasePark := make(chan struct{})
	go func() {
		_ = submitTrafficWrite(func() error {
			close(parkStarted)
			<-releasePark
			return nil
		})
	}()
	waitTrafficWriterSignal(t, parkStarted, "parking write did not start")

	order := make(chan string, 2)
	bgDone := make(chan error, 1)
	go func() {
		bgDone <- submitTrafficWriteBackground(func() error {
			order <- "background"
			return nil
		})
	}()
	adminDone := make(chan error, 1)
	go func() {
		adminDone <- submitTrafficWrite(func() error {
			order <- "admin"
			return nil
		})
	}()
	deadline := time.Now().Add(time.Second)
	for trafficWriterQueueLen() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if trafficWriterQueueLen() < 2 {
		t.Fatal("both writes did not reach the queues")
	}

	close(releasePark)
	if got := <-order; got != "admin" {
		t.Fatalf("first write served after the parked one = %q, want admin: the lane the operator waits on", got)
	}
	if got := <-order; got != "background" {
		t.Fatalf("second write served = %q, want background", got)
	}
	if err := <-adminDone; err != nil {
		t.Fatalf("admin write: %v", err)
	}
	if err := <-bgDone; err != nil {
		t.Fatalf("background write: %v", err)
	}
}

// A stop must drain every queued write on both lanes, not one per lane: a
// submitter blocked behind two queued writes must not read "stopped".
func TestTrafficWriterStopDrainsEveryQueuedWrite(t *testing.T) {
	resetTrafficWriterForTest(t)

	StartTrafficWriter()
	parkStarted := make(chan struct{})
	releasePark := make(chan struct{})
	go func() {
		_ = submitTrafficWrite(func() error {
			close(parkStarted)
			<-releasePark
			return nil
		})
	}()
	waitTrafficWriterSignal(t, parkStarted, "parking write did not start")

	results := make(chan error, 3)
	go func() { results <- submitTrafficWrite(func() error { return nil }) }()
	go func() { results <- submitTrafficWrite(func() error { return nil }) }()
	go func() { results <- submitTrafficWriteBackground(func() error { return nil }) }()
	deadline := time.Now().Add(time.Second)
	for trafficWriterQueueLen() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if trafficWriterQueueLen() < 3 {
		t.Fatal("queued writes did not all reach the lanes")
	}

	close(releasePark)
	StopTrafficWriter()
	for range 3 {
		if err := waitTrafficWriterErr(t, results); err != nil {
			t.Fatalf("a queued write was dropped on stop: %v", err)
		}
	}
}

func waitWriterResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the queued write to finish")
		return nil
	}
}

// The poll and an admin mutation lock inbounds and client_traffics in opposite order, so a delete in its
// own transaction can deadlock the poll on Postgres (40P01) and resurrect an inbound an edit just saved.
func TestDelInboundRunsOnTheSerialWriter(t *testing.T) {
	startSerializedWriter(t)
	db := initTrafficTestDB(t)
	svc := &InboundService{}
	ib := mkInbound(t, 54101, model.VLESS, `{"clients": []}`)

	release := parkSerializedWriter(t)
	done := make(chan error, 1)
	go func() {
		_, _, err := svc.delInbound(ib.Id)
		done <- err
	}()

	queued := waitForQueuedWrite()
	release()
	if err := waitWriterResult(t, done); err != nil {
		t.Fatalf("delInbound: %v", err)
	}
	if !queued {
		t.Fatal("the inbound delete bypassed the serial traffic writer and opened its own transaction")
	}
	var remaining int64
	if err := db.Model(&model.Inbound{}).Where("id = ?", ib.Id).Count(&remaining).Error; err != nil {
		t.Fatalf("count inbounds: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("inbound %d still present after the delete", ib.Id)
	}
}

// The purge writes inbounds and client_traffics in the opposite order to the poll, so off the writer it
// can deadlock the poll on Postgres (40P01).
func TestDelDepletedClientsRunsOnTheSerialWriter(t *testing.T) {
	startSerializedWriter(t)
	db := initTrafficTestDB(t)
	svc := &InboundService{}
	clients := []model.Client{{Email: "depleted@x", ID: "aaaaaaaa-0000-0000-0000-000000000301", Enable: true}}
	ib := mkInbound(t, 54102, model.VLESS, clientsSettings(t, clients))
	if err := (&ClientService{}).SyncInbound(nil, ib.Id, clients); err != nil {
		t.Fatalf("seed linkage: %v", err)
	}
	mkTraffic(t, ib.Id, "depleted@x", 60, 60, 100, 0, true)

	release := parkSerializedWriter(t)
	done := make(chan error, 1)
	go func() { done <- svc.DelDepletedClients(-1) }()

	queued := waitForQueuedWrite()
	release()
	if err := waitWriterResult(t, done); err != nil {
		t.Fatalf("DelDepletedClients: %v", err)
	}
	if !queued {
		t.Fatal("the depleted-client purge bypassed the serial traffic writer and opened its own transaction")
	}
	var inbounds int64
	if err := db.Model(&model.Inbound{}).Where("id = ?", ib.Id).Count(&inbounds).Error; err != nil {
		t.Fatalf("count inbounds: %v", err)
	}
	if inbounds != 0 {
		t.Fatalf("depleted inbound %d still present after the purge", ib.Id)
	}
	var traffics int64
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", "depleted@x").Count(&traffics).Error; err != nil {
		t.Fatalf("count traffic rows: %v", err)
	}
	if traffics != 0 {
		t.Fatalf("traffic rows for the depleted client = %d, want 0", traffics)
	}
}

func TestTrafficWriterCanceledAdmissionLeavesForegroundAvailable(t *testing.T) {
	startSerializedWriter(t)
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	background := make(chan error, 1)
	go func() {
		background <- submitTrafficWriteBackground(func() error {
			close(started)
			<-release
			return nil
		})
	}()
	waitTrafficWriterSignal(t, started, "background writer did not start")

	twMu.Lock()
	for len(twBgQueue) < cap(twBgQueue) {
		twBgQueue <- &trafficWriteRequest{apply: func() error { return nil }, done: make(chan error, 1)}
	}
	twMu.Unlock()
	requestCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	admitting := &writerAdmissionTestContext{Context: requestCtx, entered: make(chan struct{})}
	errCh := make(chan error, 1)
	go func() {
		errCh <- submitTrafficWriteContext(admitting, func() error {
			return errors.New("canceled request executed")
		}, true)
	}()
	waitTrafficWriterSignal(t, admitting.entered, "background request did not reach queue admission")
	foregroundQueued := make(chan struct{})
	go func() {
		req := &trafficWriteRequest{apply: func() error { return nil }, done: make(chan error, 1)}
		queued, err := enqueueTrafficWrite(t.Context(), req, writerAdmin)
		if !queued || err != nil {
			t.Errorf("foreground admission: queued=%t err=%v", queued, err)
		}
		close(foregroundQueued)
	}()
	waitTrafficWriterSignal(t, foregroundQueued, "full background queue blocked foreground admission")
	cancel()
	if err := waitTrafficWriterErr(t, errCh); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	releaseOnce.Do(func() { close(release) })
	if err := waitTrafficWriterErr(t, background); err != nil {
		t.Fatal(err)
	}
}

type writerAdmissionTestContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (ctx *writerAdmissionTestContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.entered) })
	return ctx.Context.Done()
}

func TestTrafficWriterCanceledBacklogLeavesRefillForNextTurn(t *testing.T) {
	queue := make(chan *trafficWriteRequest, 2)
	live := &trafficWriteRequest{apply: func() error { return nil }, done: make(chan error, 1)}
	head := &trafficWriteRequest{skipped: true, done: make(chan error, 1)}
	head.apply = func() error {
		queue <- live
		return context.Canceled
	}
	tail := &trafficWriteRequest{skipped: true, apply: func() error { return context.Canceled }, done: make(chan error, 1)}
	queue <- head
	queue <- tail

	if servePresenceTurn(queue, nil) {
		t.Fatal("canceled backlog or its refill consumed the current turn")
	}
	for _, canceled := range []*trafficWriteRequest{head, tail} {
		if err := waitTrafficWriterErr(t, canceled.done); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled completion: %v", err)
		}
	}
	if !servePresenceTurn(queue, nil) {
		t.Fatal("live refill lost its next turn")
	}
	if err := waitTrafficWriterErr(t, live.done); err != nil {
		t.Fatal(err)
	}
}

func TestTrafficWriterCanceledPresenceWhileWaitingForApply(t *testing.T) {
	startSerializedWriter(t)
	var workers sync.WaitGroup
	defer workers.Wait()
	twApplyMu.Lock()
	unlock := sync.OnceFunc(twApplyMu.Unlock)
	defer unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	admitting := &writerAdmissionTestContext{Context: ctx, entered: make(chan struct{})}
	var late atomic.Bool
	result := make(chan error, 1)
	workers.Go(func() {
		result <- submitTrafficWriteOnLane(admitting, func() error {
			late.Store(true)
			return nil
		}, writerPresence)
	})
	waitTrafficWriterSignal(t, admitting.entered, "presence did not enter admission")
	twAdmission.pending.Wait()
	deadline := time.Now().Add(3 * time.Second)
	for trafficWriterQueueLen() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("idle writer did not dequeue presence")
		}
		runtime.Gosched()
	}
	cancel()
	if err := waitTrafficWriterErr(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation before apply: %v", err)
	}
	var completed []chan error
	var calls atomic.Int32
	for _, lane := range []trafficWriteLane{writerPresence, writerAdmin, writerAccounting} {
		done := make(chan error, 1)
		completed = append(completed, done)
		workers.Go(func() {
			done <- submitTrafficWriteOnLane(t.Context(), func() error {
				calls.Add(1)
				return nil
			}, lane)
		})
	}
	awaitOrphanQueue(t, len(completed))
	unlock()
	for _, done := range completed {
		if err := waitTrafficWriterErr(t, done); err != nil {
			t.Fatal(err)
		}
	}
	if late.Load() || calls.Load() != 3 {
		t.Fatalf("late canceled write=%v, live calls=%d", late.Load(), calls.Load())
	}
}

func TestTrafficWriterPresenceTurnRequiresCallbackEntry(t *testing.T) {
	for _, scenario := range []string{"canceled", "live", "error", "panic", "cancel_after_entry"} {
		t.Run(scenario, func(t *testing.T) {
			startSerializedWriter(t)
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			var workers sync.WaitGroup
			defer workers.Wait()
			defer unblock()
			holder := make(chan error, 1)
			workers.Go(func() {
				holder <- submitTrafficWriteBackground(func() error {
					close(entered)
					<-release
					return nil
				})
			})
			waitTrafficWriterSignal(t, entered, "accounting did not start")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var order []string
			first := make(chan error, 1)
			workers.Go(func() {
				first <- submitTrafficWriteOnLane(ctx, func() error {
					order = append(order, "first")
					switch scenario {
					case "error":
						return context.Canceled
					case "panic":
						panic("presence failed")
					case "cancel_after_entry":
						cancel()
						return ctx.Err()
					}
					return nil
				}, writerPresence)
			})
			awaitOrphanQueue(t, 1)
			if scenario == "canceled" {
				cancel()
				if err := waitTrafficWriterErr(t, first); !errors.Is(err, context.Canceled) {
					t.Fatalf("queued cancellation: %v", err)
				}
			}
			second, accounting := make(chan error, 1), make(chan error, 1)
			workers.Go(func() {
				second <- submitTrafficWriteOnLane(t.Context(), func() error {
					order = append(order, "second")
					return nil
				}, writerPresence)
			})
			workers.Go(func() {
				accounting <- submitTrafficWriteBackground(func() error {
					order = append(order, "accounting")
					return nil
				})
			})
			awaitOrphanQueue(t, 3)
			unblock()
			for _, done := range []chan error{holder, second, accounting} {
				if err := waitTrafficWriterErr(t, done); err != nil {
					t.Fatal(err)
				}
			}
			want := []string{"second", "accounting"}
			if scenario != "canceled" {
				if err := waitTrafficWriterErr(t, first); (err == nil) != (scenario == "live") {
					t.Fatalf("first result: %v", err)
				}
				want = []string{"first", "accounting", "second"}
			}
			if !slices.Equal(order, want) {
				t.Fatalf("order = %v, want %v", order, want)
			}
		})
	}
}

func TestTrafficWriterPresenceFairAdmissionAndCancellation(t *testing.T) {
	startSerializedWriter(t)
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	holder := make(chan error, 1)
	go func() {
		holder <- submitTrafficWriteBackground(func() error {
			close(started)
			<-release
			return nil
		})
	}()
	waitTrafficWriterSignal(t, started, "holder did not enter writer")

	var mu sync.Mutex
	var order []string
	record := func(label string) {
		mu.Lock()
		order = append(order, label)
		mu.Unlock()
	}

	// Queue 4 admin writes and 2 background accounting writes while writer is held.
	adminDone := make([]chan error, 4)
	for i := range adminDone {
		ch := make(chan error, 1)
		adminDone[i] = ch
		label := fmt.Sprintf("admin-%d", i+1)
		req := &trafficWriteRequest{apply: func() error { record(label); return nil }, done: ch}
		if queued, err := enqueueTrafficWrite(t.Context(), req, writerAdmin); err != nil || !queued {
			t.Fatalf("queue %s: queued=%t err=%v", label, queued, err)
		}
	}
	bgDone := make([]chan error, 2)
	for i := range bgDone {
		ch := make(chan error, 1)
		bgDone[i] = ch
		label := fmt.Sprintf("bg-%d", i+1)
		req := &trafficWriteRequest{apply: func() error { record(label); return nil }, done: ch}
		if queued, err := enqueueTrafficWrite(t.Context(), req, writerAccounting); err != nil || !queued {
			t.Fatalf("queue %s: queued=%t err=%v", label, queued, err)
		}
	}

	headCtx, cancelHead := context.WithCancel(t.Context())
	head := make(chan error, 1)
	go func() {
		head <- submitTrafficWriteOnLane(headCtx, func() error {
			record("canceled-head")
			return nil
		}, writerPresence)
	}()
	awaitOrphanQueue(t, len(adminDone)+len(bgDone)+1)
	cancelHead()
	if err := waitTrafficWriterErr(t, head); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled head: %v", err)
	}
	p1, p2 := make(chan error, 1), make(chan error, 1)
	for i, done := range []chan error{p1, p2} {
		label := fmt.Sprintf("presence-%d", i+1)
		req := &trafficWriteRequest{apply: func() error { record(label); return nil }, done: done}
		if queued, err := enqueueTrafficWrite(t.Context(), req, writerPresence); err != nil || !queued {
			t.Fatalf("queue %s: queued=%t err=%v", label, queued, err)
		}
	}

	cancelCtx, cancelNode3 := context.WithCancel(t.Context())
	p3 := make(chan error, 1)
	go func() {
		p3 <- submitTrafficWriteOnLane(cancelCtx, func() error {
			record("presence-3-canceled")
			return nil
		}, writerPresence)
	}()
	awaitOrphanQueue(t, len(adminDone)+len(bgDone)+4)
	cancelNode3()
	if err := waitTrafficWriterErr(t, p3); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled presence = %v, want context.Canceled", err)
	}

	releaseOnce.Do(func() { close(release) })
	if err := waitTrafficWriterErr(t, holder); err != nil {
		t.Fatal(err)
	}
	for _, ch := range append(append(adminDone, bgDone...), p1, p2) {
		if err := waitTrafficWriterErr(t, ch); err != nil {
			t.Fatal(err)
		}
	}
	// Expect bounded fair admission: presence-1 runs after 2 admin writes (not after all 4 + bg),
	// presence-2 runs after the next 2 admin writes, and all background writes complete without starvation.
	want := []string{"admin-1", "admin-2", "presence-1", "admin-3", "admin-4", "presence-2", "bg-1", "bg-2"}
	mu.Lock()
	got := slices.Clone(order)
	mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("fair admission order = %v, want %v", got, want)
	}
}

func TestTrafficWriterSubscriptionFetchNotStarvedByPresenceAndAccounting(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "writer-fetch-fairness.db"))
	client := model.ClientRecord{Email: "sub-fair@test", SubID: "sub-fair", Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: 1, Email: client.Email, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&client, client.Id).Error; err != nil {
		t.Fatal(err)
	}
	startSerializedWriter(t)

	var mu sync.Mutex
	var order []string
	record := func(label string) {
		mu.Lock()
		order = append(order, label)
		mu.Unlock()
	}
	flushed := make(chan int64, 4)
	twMu.Lock()
	twAdmission.fetches.sample = func(row persistedSubscriptionFetch, _ time.Duration) {
		record("fetch")
		flushed <- row.LastSubFetch
	}
	twMu.Unlock()

	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	holder := make(chan error, 1)
	go func() {
		holder <- submitTrafficWrite(func() error {
			close(started)
			<-release
			return nil
		})
	}()
	waitTrafficWriterSignal(t, started, "holder did not enter writer")

	// Queue combined accounting + presence backlog AND a subscription fetch flush.
	accountingStarted, releaseAccounting := make(chan struct{}), make(chan struct{})
	unblockAccounting := sync.OnceFunc(func() { close(releaseAccounting) })
	defer unblockAccounting()
	bgDone := make([]chan error, 3)
	for i := range bgDone {
		ch := make(chan error, 1)
		bgDone[i] = ch
		label := fmt.Sprintf("bg-%d", i+1)
		req := &trafficWriteRequest{apply: func() error {
			record(label)
			if i == 0 {
				close(accountingStarted)
				<-releaseAccounting
			}
			return nil
		}, done: ch}
		if queued, err := enqueueTrafficWrite(t.Context(), req, writerAccounting); err != nil || !queued {
			t.Fatalf("queue %s: %t %v", label, queued, err)
		}
	}
	pDone := make([]chan error, 3)
	for i := range pDone {
		ch := make(chan error, 1)
		pDone[i] = ch
		nodeID := i + 1
		label := fmt.Sprintf("presence-%d", nodeID)
		go func() {
			ch <- submitTrafficWriteOnLane(t.Context(), func() error {
				record(label)
				return nil
			}, writerPresence)
		}()
	}
	for deadline := time.Now().Add(3 * time.Second); len(twPresenceQueue) < 3 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
	}
	if len(twPresenceQueue) != 3 {
		t.Fatalf("presence queue len = %d, want 3", len(twPresenceQueue))
	}

	observedAt := time.Now().UnixMilli()
	id := SubscriptionFetchIdentity{ClientID: client.Id, Revision: client.SnapshotRevision, SubID: client.SubID, Email: client.Email}
	if admitted := QueueSubscriptionFetch(t.Context(), database.ConnectionGeneration(), []SubscriptionFetchIdentity{id}, observedAt, 0); admitted != client.Id {
		t.Fatalf("QueueSubscriptionFetch = %d, want %d", admitted, client.Id)
	}

	releaseOnce.Do(func() { close(release) })
	if err := waitTrafficWriterErr(t, holder); err != nil {
		t.Fatal(err)
	}
	waitTrafficWriterSignal(t, accountingStarted, "accounting did not enter writer")
	if got := readTraffic(t, db, client.Email).LastSubFetch; got != observedAt {
		t.Fatalf("pending fetch failed to commit before accounting: last_sub_fetch=%d, want %d", got, observedAt)
	}
	time.Sleep(subscriptionFetchMaxAge)
	unblockAccounting()
	select {
	case gotAt := <-flushed:
		if gotAt != observedAt {
			t.Fatalf("flushed LastSubFetch = %d, want %d", gotAt, observedAt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("subscription fetch flush was starved by combined presence and accounting load")
	}
	for _, ch := range append(bgDone, pDone...) {
		if err := waitTrafficWriterErr(t, ch); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	got := slices.Clone(order)
	mu.Unlock()
	fetchIdx := slices.Index(got, "fetch")
	if fetchIdx != 0 {
		t.Fatalf("fetch flush ran too late under combined load (idx=%d): %v", fetchIdx, got)
	}
	twMu.Lock()
	dropped := twAdmission.fetches.stats.dropped
	twMu.Unlock()
	if dropped != 0 {
		t.Fatalf("subscription fetch stats.dropped = %d, want 0", dropped)
	}
}

// Sustained admin bursts must grant accounting a bounded turn after every 4 admin writes
// while keeping presence ahead of accounting every 2 admin writes (#7649).
func TestTrafficWriterAccountingFairAdmissionUnderAdminBurst(t *testing.T) {
	startSerializedWriter(t)
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	holder := make(chan error, 1)
	go func() {
		holder <- submitTrafficWriteBackground(func() error {
			close(started)
			<-release
			return nil
		})
	}()
	waitTrafficWriterSignal(t, started, "holder did not enter writer")

	var mu sync.Mutex
	var order []string
	record := func(label string) {
		mu.Lock()
		order = append(order, label)
		mu.Unlock()
	}

	adminDone := make([]chan error, 6)
	for i := range adminDone {
		ch := make(chan error, 1)
		adminDone[i] = ch
		label := fmt.Sprintf("admin-%d", i+1)
		req := &trafficWriteRequest{apply: func() error { record(label); return nil }, done: ch}
		if queued, err := enqueueTrafficWrite(t.Context(), req, writerAdmin); err != nil || !queued {
			t.Fatalf("queue %s: queued=%t err=%v", label, queued, err)
		}
	}

	canceledBgCtx, cancelBg := context.WithCancel(t.Context())
	canceledBg := make(chan error, 1)
	go func() {
		canceledBg <- submitTrafficWriteOnLane(canceledBgCtx, func() error {
			record("bg-canceled")
			return nil
		}, writerAccounting)
	}()
	awaitOrphanQueue(t, len(adminDone)+1)
	cancelBg()
	if err := waitTrafficWriterErr(t, canceledBg); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled bg err = %v, want context.Canceled", err)
	}

	bgDone := make([]chan error, 2)
	for i := range bgDone {
		ch := make(chan error, 1)
		bgDone[i] = ch
		label := fmt.Sprintf("bg-%d", i+1)
		req := &trafficWriteRequest{apply: func() error { record(label); return nil }, done: ch}
		if queued, err := enqueueTrafficWrite(t.Context(), req, writerAccounting); err != nil || !queued {
			t.Fatalf("queue %s: queued=%t err=%v", label, queued, err)
		}
	}
	pDone := make([]chan error, 2)
	for i := range pDone {
		ch := make(chan error, 1)
		pDone[i] = ch
		label := fmt.Sprintf("presence-%d", i+1)
		req := &trafficWriteRequest{apply: func() error { record(label); return nil }, done: ch}
		if queued, err := enqueueTrafficWrite(t.Context(), req, writerPresence); err != nil || !queued {
			t.Fatalf("queue %s: queued=%t err=%v", label, queued, err)
		}
	}

	releaseOnce.Do(func() { close(release) })
	if err := waitTrafficWriterErr(t, holder); err != nil {
		t.Fatal(err)
	}
	for _, ch := range append(append(adminDone, bgDone...), pDone...) {
		if err := waitTrafficWriterErr(t, ch); err != nil {
			t.Fatal(err)
		}
	}

	want := []string{
		"admin-1", "admin-2", "presence-1",
		"admin-3", "admin-4", "presence-2",
		"bg-1", "admin-5", "admin-6", "bg-2",
	}
	mu.Lock()
	got := slices.Clone(order)
	mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("fair admission order = %v, want %v", got, want)
	}
}

// BumpClientsLastOnline must run on the background accounting lane inside one transaction (#7649).
func TestBumpClientsLastOnlineUsesBackgroundLaneInTransaction(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	db := database.GetDB()
	for _, email := range []string{"a@bump", "b@bump"} {
		if err := db.Create(&xray.ClientTraffic{InboundId: 1, Email: email, Enable: true}).Error; err != nil {
			t.Fatalf("seed %s: %v", email, err)
		}
	}

	startSerializedWriter(t)
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	holder := make(chan error, 1)
	go func() {
		holder <- submitTrafficWrite(func() error {
			close(started)
			<-release
			return nil
		})
	}()
	waitTrafficWriterSignal(t, started, "holder did not enter writer")

	var mu sync.Mutex
	var order []string
	var sawTx atomic.Bool
	const cbName = "test:bump_last_online_tx_and_order"
	if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "client_traffics" {
			if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); ok {
				sawTx.Store(true)
			}
			mu.Lock()
			order = append(order, "bump")
			mu.Unlock()
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName) })

	// Enqueue BumpClientsLastOnline first; a later admin write must still preempt it.
	bumpDone := make(chan error, 1)
	go func() {
		bumpDone <- (&InboundService{}).BumpClientsLastOnline([]string{"a@bump", "b@bump"})
	}()
	awaitOrphanQueue(t, 1)

	adminDone := make(chan error, 1)
	go func() {
		adminDone <- submitTrafficWrite(func() error {
			mu.Lock()
			order = append(order, "admin")
			mu.Unlock()
			return nil
		})
	}()
	awaitOrphanQueue(t, 2)

	releaseOnce.Do(func() { close(release) })
	if err := waitTrafficWriterErr(t, holder); err != nil {
		t.Fatal(err)
	}
	if err := waitTrafficWriterErr(t, adminDone); err != nil {
		t.Fatalf("admin write: %v", err)
	}
	if err := waitTrafficWriterErr(t, bumpDone); err != nil {
		t.Fatalf("BumpClientsLastOnline: %v", err)
	}
	if !sawTx.Load() {
		t.Fatal("BumpClientsLastOnline did not run inside a database transaction")
	}
	mu.Lock()
	got := slices.Clone(order)
	mu.Unlock()
	if !slices.Equal(got, []string{"admin", "bump"}) {
		t.Fatalf("execution order = %v, want [admin bump]", got)
	}

	var rows []xray.ClientTraffic
	if err := db.Where("email IN ?", []string{"a@bump", "b@bump"}).Order("email").Find(&rows).Error; err != nil {
		t.Fatalf("reload rows: %v", err)
	}
	if len(rows) != 2 || rows[0].LastOnline == 0 || rows[0].LastOnline != rows[1].LastOnline {
		t.Fatalf("unexpected last_online values: %+v", rows)
	}
}
