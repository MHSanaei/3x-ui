package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/network"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

type countingListener struct {
	net.Listener
	openConns  atomic.Int32
	peakConns  atomic.Int32
	totalConns atomic.Int32
}

type countingConn struct {
	net.Conn
	once    sync.Once
	onClose func()
}

func (c *countingConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.onClose)
	return err
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.totalConns.Add(1)
	cur := l.openConns.Add(1)
	for {
		prev := l.peakConns.Load()
		if cur <= prev || l.peakConns.CompareAndSwap(prev, cur) {
			break
		}
	}
	return &countingConn{Conn: conn, onClose: func() { l.openConns.Add(-1) }}, nil
}

// Reproduces P0 receiver connection starvation: while the Xray lock is held,
// timed-out depletion requests must fail fast without exhausting limitListener.
func TestReceiverDepletionStarvationDoesNotExhaustConnectionLimiter(t *testing.T) {
	setupConflictDB(t)

	rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	const connLimit = 4
	trackedLn := &countingListener{Listener: network.NewLimitListener(rawLn, connLimit, connLimit)}

	var inHandler, maxBlockedHandlers, busyResponses, legacyBusyResponses atomic.Int32
	var serverSvc ServerService

	mux := http.NewServeMux()
	mux.HandleFunc("/panel/api/server/dropDepletedSessions", func(w http.ResponseWriter, r *http.Request) {
		cur := inHandler.Add(1)
		for {
			prev := maxBlockedHandlers.Load()
			if cur <= prev || maxBlockedHandlers.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inHandler.Add(-1)

		var body struct {
			Emails []string `json:"emails"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		err := serverSvc.ConfirmDepletionCutoffContext(r.Context(), body.Emails)
		w.Header().Set("Content-Type", "application/json")
		if errors.Is(err, ErrDepletionReceiverBusy) {
			busyResponses.Add(1)
			fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`, err.Error(), wirecodec.DepletionReceiverBusyCode)
			return
		}
		if err != nil {
			fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null}`, err.Error())
			return
		}
		fmt.Fprint(w, `{"success":true}`)
	})
	mux.HandleFunc("/panel/api/server/restartXrayService", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("reason") != string(XrayOriginClientDepletion) {
			http.Error(w, "unexpected restart", http.StatusBadRequest)
			return
		}
		err := serverSvc.DropDepletedSessionsContext(r.Context(), []string{"legacy-depleted@test"})
		w.Header().Set("Content-Type", "application/json")
		if errors.Is(err, ErrDepletionReceiverBusy) {
			legacyBusyResponses.Add(1)
			fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`, err.Error(), wirecodec.DepletionReceiverBusyCode)
			return
		}
		if err != nil {
			fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null}`, err.Error())
			return
		}
		fmt.Fprint(w, `{"success":true}`)
	})
	// Lightweight probes modeling unrelated Snapshot, Heartbeat, and Traffic Push requests.
	for _, ep := range []string{"/panel/api/inbounds/trafficSnapshot", "/panel/api/server/status", "/panel/api/inbounds/update/1"} {
		mux.HandleFunc(ep, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"success":true}`)
		})
	}

	srv := &http.Server{Handler: mux}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(trackedLn)
	}()

	lock.Lock()
	var unlockOnce sync.Once
	releaseLock := func() { unlockOnce.Do(func() { lock.Unlock() }) }
	t.Cleanup(func() {
		releaseLock()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		<-serveDone
	})

	baseURL := "http://" + rawLn.Addr().String()
	newClient := func() *http.Client {
		return &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	}

	// Repeatedly send both strict and legacy remote depletion requests well beyond connLimit.
	const storm = connLimit * 4
	for i := range storm {
		reqCtx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		path := "/panel/api/server/dropDepletedSessions"
		if i%4 == 3 {
			path = "/panel/api/server/restartXrayService?reason=client_depletion"
		}
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, baseURL+path,
			strings.NewReader(fmt.Sprintf(`{"emails":["depleted-%d@test"]}`, i)))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		c := newClient()
		resp, err := c.Do(req)
		cancel()
		c.CloseIdleConnections()
		if err != nil {
			t.Fatalf("depletion storm request %d failed at transport/limiter: %v", i, err)
		}
		var env struct {
			Success bool   `json:"success"`
			Code    string `json:"code"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&env)
		_ = resp.Body.Close()
		if decErr != nil || env.Success || env.Code != wirecodec.DepletionReceiverBusyCode {
			t.Fatalf("storm request %d got %+v (err=%v), want busy failure", i, env, decErr)
		}
	}

	// Verify open connections and handlers return cleanly to 0 while lock is still held.
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if inHandler.Load() == 0 && trackedLn.openConns.Load() == 0 {
			break
		}
	}
	if got := inHandler.Load(); got != 0 {
		t.Fatalf("retained %d blocked depletion handlers while lock held", got)
	}
	if got := trackedLn.openConns.Load(); got != 0 {
		t.Fatalf("open connections = %d after busy responses, want 0", got)
	}
	if busyResponses.Load() != 12 || legacyBusyResponses.Load() != 4 {
		t.Fatalf("busy=%d legacy_busy=%d, want 12/4", busyResponses.Load(), legacyBusyResponses.Load())
	}

	// Unrelated Snapshot, Heartbeat, and Traffic Push remain fully available.
	for _, ep := range []string{"/panel/api/inbounds/trafficSnapshot", "/panel/api/server/status", "/panel/api/inbounds/update/1"} {
		c := newClient()
		resp, err := c.Get(baseURL + ep)
		c.CloseIdleConnections()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("unrelated endpoint %s failed while lock held: resp=%v err=%v", ep, resp, err)
		}
		_ = resp.Body.Close()
	}

	releaseLock()
	// After contention clears, a subsequent strict cutoff succeeds cleanly.
	c := newClient()
	resp, err := c.Post(baseURL+"/panel/api/server/dropDepletedSessions", "application/json",
		strings.NewReader(`{"emails":["after-contention@test"]}`))
	c.CloseIdleConnections()
	if err != nil {
		t.Fatalf("post-contention cutoff failed: %v", err)
	}
	defer resp.Body.Close()
	var okEnv struct {
		Success bool `json:"success"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&okEnv); err != nil || !okEnv.Success {
		t.Fatalf("post-contention cutoff did not succeed: %+v (%v)", okEnv, err)
	}
}

func TestReceiverDepletionAdmissionCancellationAndZeroSideWork(t *testing.T) {
	t.Run("busy_skips_add_traffic_and_get_xray_config", func(t *testing.T) {
		setupConflictDB(t)
		db := database.GetDB()
		var dbQueries atomic.Int32
		const hook = "test:count_busy_db_queries"
		if err := db.Callback().Query().Before("gorm:query").Register(hook, func(*gorm.DB) {
			dbQueries.Add(1)
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(hook) })

		svc := &XrayService{}
		// Case A: remoteDepletionInFlight held by an already-admitted request.
		if !remoteDepletionInFlight.CompareAndSwap(false, true) {
			t.Fatal("admission unexpectedly busy")
		}
		t.Cleanup(func() { remoteDepletionInFlight.Store(false) })
		if err := svc.dropDepletedSessionsContext(t.Context(), []string{"busy-a@test"}, true); !errors.Is(err, ErrDepletionReceiverBusy) {
			t.Fatalf("concurrent strict cutoff err = %v, want ErrDepletionReceiverBusy", err)
		}
		if err := svc.DropDepletedSessionsContext(t.Context(), []string{"busy-legacy@test"}); !errors.Is(err, ErrDepletionReceiverBusy) {
			t.Fatalf("concurrent legacy cutoff err = %v, want ErrDepletionReceiverBusy", err)
		}
		if dbQueries.Load() != 0 {
			t.Fatalf("busy admission rejection ran %d DB queries, want 0", dbQueries.Load())
		}
		remoteDepletionInFlight.Store(false)

		// Case B: lifecycle mutex held by another operation.
		lock.Lock()
		t.Cleanup(func() {
			if lock.TryLock() {
				lock.Unlock()
			}
		})
		if err := svc.dropDepletedSessionsContext(t.Context(), []string{"busy-b@test"}, true); !errors.Is(err, ErrDepletionReceiverBusy) {
			lock.Unlock()
			t.Fatalf("contended lock cutoff err = %v, want ErrDepletionReceiverBusy", err)
		}
		lock.Unlock()
		if dbQueries.Load() != 0 {
			t.Fatalf("contended lock rejection ran %d DB queries (AddTraffic/GetXrayConfig), want 0", dbQueries.Load())
		}
		if remoteDepletionInFlight.Load() {
			t.Fatal("admission was not released after busy rejection")
		}
	})

	t.Run("cancellation_before_and_during_traffic_writer_wait_releases_admission", func(t *testing.T) {
		setupConflictDB(t)
		StartTrafficWriter()
		t.Cleanup(StopTrafficWriter)

		svc := &XrayService{}
		// Pre-canceled context never acquires admission or touches DB.
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := svc.dropDepletedSessionsContext(canceledCtx, []string{"pre-cancel@test"}, true); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled cutoff err = %v, want context.Canceled", err)
		}
		if remoteDepletionInFlight.Load() {
			t.Fatal("pre-canceled cutoff leaked admission")
		}

		// Park the traffic writer so AddTrafficContext blocks waiting in the writer queue.
		parked := make(chan struct{})
		releaseWriter := make(chan struct{})
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			_ = submitTrafficWriteBackground(func() error {
				close(parked)
				<-releaseWriter
				return nil
			})
		}()
		t.Cleanup(func() {
			select {
			case <-releaseWriter:
			default:
				close(releaseWriter)
			}
			<-writerDone
		})
		<-parked

		reqCtx, cancelReq := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() {
			_, _, err := (&InboundService{}).AddTrafficContext(reqCtx, nil, nil)
			errCh <- err
		}()
		for deadline := time.Now().Add(2 * time.Second); trafficWriterQueueLen() == 0 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		}
		cancelReq()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled AddTrafficContext err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("AddTrafficContext stayed blocked after request context cancellation")
		}
	})

	t.Run("restore_drain_and_shutdown_cancel_admitted_op_before_replacement", func(t *testing.T) {
		setupConflictDB(t)
		db := database.GetDB()
		ib := &model.Inbound{
			UserId: 1, Tag: "cancel-cfg", Port: freeLoopbackPort(t), Enable: true, Protocol: model.VLESS,
			Settings: clientsSettings(t, []model.Client{{Email: "c@test", Enable: true, ID: "00000000-0000-4000-8000-000000000401"}}),
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}

		// Panel shutdown cancels databaseWorkContext inside getXrayConfig before replacement.
		srvCtx, cancelSrv := context.WithCancel(t.Context())
		SetServerContext(srvCtx)
		t.Cleanup(func() { ClearServerContext(srvCtx) })

		opCtx, cancelOp := databaseWorkContext(5 * time.Second)
		defer cancelOp()
		const hook = "test:cancel_inside_get_xray_config"
		if err := db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "inbounds" {
				cancelSrv()
				// context.AfterFunc cancels opCtx on its own goroutine: let it land before the query runs.
				<-opCtx.Done()
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(hook) })

		if _, err := (&XrayService{}).getXrayConfig(db.WithContext(opCtx), false); !errors.Is(err, context.Canceled) {
			t.Fatalf("getXrayConfig on panel shutdown err = %v, want context.Canceled", err)
		}

		// Restore drain also cancels databaseWorkContext immediately without waiting for timeout.
		ClearServerContext(srvCtx)
		drainCtx, cancelDrain := databaseWorkContext(5 * time.Second)
		defer cancelDrain()
		if err := pauseDatabaseWork(t.Context()); err != nil {
			t.Fatalf("pauseDatabaseWork: %v", err)
		}
		t.Cleanup(resumeDatabaseWork)
		if !errors.Is(drainCtx.Err(), context.Canceled) {
			t.Fatalf("drainCtx.Err() = %v, want context.Canceled after pauseDatabaseWork", drainCtx.Err())
		}
		resumeDatabaseWork()
	})

	t.Run("slow_admitted_op_survives_short_caller_timeout_and_subsequent_retry_settles", func(t *testing.T) {
		setupConflictDB(t)
		db := database.GetDB()
		ib := &model.Inbound{
			UserId: 1, Tag: "slow-admitted", Port: freeLoopbackPort(t), Enable: true, Protocol: model.VLESS,
			Settings: clientsSettings(t, []model.Client{{Email: "slow@test", Enable: false, ID: "00000000-0000-4000-8000-000000000405"}}),
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}

		rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		limited := &countingListener{Listener: network.NewLimitListener(rawLn, 6, 6)}

		entered := make(chan struct{})
		release := make(chan struct{})
		var enteredOnce sync.Once
		var admittedDone atomic.Int32
		var serverSvc ServerService

		mux := http.NewServeMux()
		mux.HandleFunc("/panel/api/server/dropDepletedSessions", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Emails []string `json:"emails"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if err := r.Context().Err(); err != nil {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null}`, err.Error())
				return
			}
			// Simulate an admitted slow operation outliving the short caller HTTP timeout.
			if !remoteDepletionInFlight.CompareAndSwap(false, true) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`, ErrDepletionReceiverBusy.Error(), wirecodec.DepletionReceiverBusyCode)
				return
			}
			defer remoteDepletionInFlight.Store(false)
			opCtx, cancelOp := databaseWorkContext(remoteDepletionProcessTimeout)
			defer cancelOp()
			enteredOnce.Do(func() { close(entered) })
			select {
			case <-release:
			case <-opCtx.Done():
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null}`, opCtx.Err().Error())
				return
			}
			if _, err := (&XrayService{}).getXrayConfig(db.WithContext(opCtx), false); err != nil {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null}`, err.Error())
				return
			}
			admittedDone.Add(1)
			if reqErr := r.Context().Err(); reqErr != nil {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null}`, reqErr.Error())
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"success":true}`)
		})
		mux.HandleFunc("/panel/api/server/status", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"success":true}`)
		})
		srv := &http.Server{Handler: mux}
		serveDone := make(chan struct{})
		go func() {
			defer close(serveDone)
			_ = srv.Serve(limited)
		}()
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
			<-serveDone
		})

		baseURL := fmt.Sprintf("http://%s", rawLn.Addr().String())
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		defer client.CloseIdleConnections()

		// Deliberately short 60ms caller timeout while admitted receiver stays paused.
		shortCtx, cancelShort := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancelShort()
		slowDone := make(chan error, 1)
		startedAt := time.Now()
		go func() {
			req, _ := http.NewRequestWithContext(shortCtx, http.MethodPost, baseURL+"/panel/api/server/dropDepletedSessions", strings.NewReader(`{"emails":["slow@test"]}`))
			resp, err := client.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			slowDone <- err
		}()
		<-entered
		if err := <-slowDone; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("short caller err = %v, want context.DeadlineExceeded", err)
		}

		// While the single admitted operation finishes, duplicate depletion gets BUSY and status stays healthy.
		dupResp, err := client.Post(baseURL+"/panel/api/server/dropDepletedSessions", "application/json", strings.NewReader(`{"emails":["slow@test"]}`))
		if err != nil {
			t.Fatalf("duplicate depletion failed: %v", err)
		}
		var dupEnv struct {
			Success bool   `json:"success"`
			Code    string `json:"code"`
		}
		_ = json.NewDecoder(dupResp.Body).Decode(&dupEnv)
		_ = dupResp.Body.Close()
		if dupEnv.Success || dupEnv.Code != wirecodec.DepletionReceiverBusyCode {
			t.Fatalf("duplicate envelope = %+v, want DEPLETION_RECEIVER_BUSY", dupEnv)
		}
		hbResp, err := client.Get(baseURL + "/panel/api/server/status")
		if err != nil || hbResp.StatusCode != http.StatusOK {
			t.Fatalf("unrelated status probe failed while slow depletion ran: resp=%v err=%v", hbResp, err)
		}
		_ = hbResp.Body.Close()

		// Release barrier: admitted operation finishes cleanly despite earlier caller disconnect.
		close(release)
		for deadline := time.Now().Add(2 * time.Second); admittedDone.Load() == 0 && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		}
		if admittedDone.Load() != 1 {
			t.Fatalf("admitted slow op did not complete after caller timeout: count=%d", admittedDone.Load())
		}
		for deadline := time.Now().Add(2 * time.Second); (remoteDepletionInFlight.Load() || limited.openConns.Load() > 0) && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		}
		if remoteDepletionInFlight.Load() || limited.openConns.Load() != 0 {
			t.Fatalf("post-completion state: inFlight=%t openConns=%d, want false / 0", remoteDepletionInFlight.Load(), limited.openConns.Load())
		}
		// Subsequent strict and legacy calls succeed immediately now that contention cleared.
		if err := serverSvc.ConfirmDepletionCutoffContext(t.Context(), []string{"slow@test"}); err != nil {
			t.Fatalf("subsequent strict confirm err = %v", err)
		}
		if err := serverSvc.DropDepletedSessionsContext(t.Context(), []string{"slow@test"}); err != nil {
			t.Fatalf("subsequent legacy confirm err = %v", err)
		}
		t.Logf("slow admitted op completed and unwound in %v (peak_open_conns=%d)", time.Since(startedAt), limited.peakConns.Load())
	})

	t.Run("admission_released_after_error_and_panic_unwind", func(t *testing.T) {
		setupConflictDB(t)
		svc := &XrayService{}
		if err := svc.dropDepletedSessionsContext(t.Context(), []string{" "}, true); err == nil {
			t.Fatal("expected invalid email error")
		}
		if remoteDepletionInFlight.Load() {
			t.Fatal("admission leaked after invalid email error")
		}

		// Verify defer releases admission even if a panic unwinds inside the admitted path.
		func() {
			defer func() { _ = recover() }()
			if !remoteDepletionInFlight.CompareAndSwap(false, true) {
				t.Fatal("admission unexpectedly busy")
			}
			defer remoteDepletionInFlight.Store(false)
			panic("simulated receiver panic")
		}()
		if remoteDepletionInFlight.Load() {
			t.Fatal("admission leaked after panic unwind")
		}
		if err := svc.dropDepletedSessionsContext(t.Context(), []string{"ok@test"}, true); err != nil {
			t.Fatalf("subsequent cutoff failed after error/panic recovery: %v", err)
		}
	})

	t.Run("concurrent_accounting_and_restart_no_deadlock", func(t *testing.T) {
		setupConflictDB(t)
		StartTrafficWriter()
		t.Cleanup(StopTrafficWriter)

		db := database.GetDB()
		ib := &model.Inbound{
			UserId: 1, Tag: "concurrent-lock-order", Port: freeLoopbackPort(t), Enable: true, Protocol: model.VLESS,
			Settings: clientsSettings(t, []model.Client{{Email: "u@test", Enable: true, ID: "00000000-0000-4000-8000-000000000402"}}),
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: "u@test", Enable: true, Total: 1 << 30}).Error; err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		// Concurrent accounting ticks + simulated lifecycle lock holders + remote depletion callers.
		wg.Add(3)
		go func() {
			defer wg.Done()
			inbSvc := &InboundService{}
			for range 15 {
				_, _, _ = inbSvc.AddTrafficContext(ctx, nil, []*xray.ClientTraffic{{Email: "u@test", Up: 10, Down: 10}})
			}
		}()
		go func() {
			defer wg.Done()
			for range 20 {
				lock.Lock()
				time.Sleep(time.Millisecond)
				lock.Unlock()
			}
		}()
		go func() {
			defer wg.Done()
			srvSvc := &ServerService{}
			for range 20 {
				err := srvSvc.ConfirmDepletionCutoffContext(ctx, []string{"u@test"})
				if err != nil && !errors.Is(err, ErrDepletionReceiverBusy) && !errors.Is(err, context.Canceled) {
					t.Errorf("unexpected cutoff error under concurrent load: %v", err)
				}
			}
		}()
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock detected under concurrent accounting, lifecycle lock, and remote depletion")
		}
		if remoteDepletionInFlight.Load() {
			t.Fatal("remoteDepletionInFlight remained set after concurrent stress")
		}
	})
}
