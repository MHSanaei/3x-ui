package sub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

func blockQueriesOnTable(t *testing.T, table string, want int, entered chan struct{}, release <-chan struct{}, respectContext bool) {
	t.Helper()
	db := database.GetDB()
	name := fmt.Sprintf("test:block-%s-%d", table, time.Now().UnixNano())
	var arrivals atomic.Int32
	var enteredOnce sync.Once
	cb := func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != table {
			return
		}
		if int(arrivals.Add(1)) == want {
			enteredOnce.Do(func() { close(entered) })
		}
		if respectContext {
			select {
			case <-release:
			case <-tx.Statement.Context.Done():
				tx.AddError(tx.Statement.Context.Err())
				return
			}
		} else {
			<-release
		}
	}
	if err := db.Callback().Query().Before("gorm:query").Register(name, cb); err != nil {
		t.Fatalf("register blocking query callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
}

func waitForActiveRenders(t *testing.T, srv *Server, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.Lock()
		active := srv.activeRenders
		srv.mu.Unlock()
		if active == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	srv.mu.Lock()
	active := srv.activeRenders
	srv.mu.Unlock()
	t.Fatalf("activeRenders = %d, want %d", active, want)
}

func TestServerRenderSubscriptionDownload_CancelsBlockedSettingsRead(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-cancel-settings", "cancel-settings@e", 0)
	srv, _ := startTestSubServer(t, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	blockQueriesOnTable(t, "settings", 1, entered, release, true)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := srv.RenderSubscriptionDownload(ctx, "sub-cancel-settings", "standard", SubscriptionDownloadTarget{RequestHost: "sub.example.test"})
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("render never entered the blocked settings read")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("render error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("render did not stop after request cancellation")
	}
	waitForActiveRenders(t, srv, 0)
}

func TestServerRenderSubscriptionDownload_StopCancelsBlockedRead(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-stop-cancel", "stop-cancel@e", 0)
	srv, port := startTestSubServer(t, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	blockQueriesOnTable(t, "settings", 1, entered, release, true)

	result := make(chan error, 1)
	go func() {
		_, err := srv.RenderSubscriptionDownload(t.Context(), "sub-stop-cancel", "standard", SubscriptionDownloadTarget{RequestHost: "sub.example.test"})
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("render never entered the blocked settings read")
	}

	stopCtx, stopCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer stopCancel()
	started := time.Now()
	if err := srv.StopWithContext(stopCtx); err != nil {
		t.Fatalf("StopWithContext: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("StopWithContext took %v after cancellation, want prompt return", elapsed)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrSubscriptionUnavailable) {
			t.Fatalf("active render error = %v, want ErrSubscriptionUnavailable", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("render did not drain after server cancellation")
	}
	if _, err := srv.RenderSubscriptionDownload(t.Context(), "sub-stop-cancel", "standard", SubscriptionDownloadTarget{RequestHost: "sub.example.test"}); !errors.Is(err, ErrSubscriptionUnavailable) {
		t.Fatalf("admission after stop = %v, want ErrSubscriptionUnavailable", err)
	}
	if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("public listener still accepted connections after StopWithContext")
	}
	waitForActiveRenders(t, srv, 0)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.renderDone != nil || srv.stopCtrl != nil || !srv.closed {
		t.Fatalf("stopped state = closed:%v renderDone:%v stopCtrl:%v", srv.closed, srv.renderDone != nil, srv.stopCtrl != nil)
	}
}

func TestServerRenderSubscriptionDownload_StopDrainDeadlineIsTruthful(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-stop-timeout", "stop-timeout@e", 0)
	srv, port := startTestSubServer(t, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	blockQueriesOnTable(t, "settings", 1, entered, release, false)

	result := make(chan error, 1)
	go func() {
		_, err := srv.RenderSubscriptionDownload(t.Context(), "sub-stop-timeout", "standard", SubscriptionDownloadTarget{RequestHost: "sub.example.test"})
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("render never entered the blocked settings read")
	}

	stopCtx, stopCancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer stopCancel()
	started := time.Now()
	err := srv.StopWithContext(stopCtx)
	elapsed := time.Since(started)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StopWithContext error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("StopWithContext blocked for %v past its deadline", elapsed)
	}
	srv.mu.Lock()
	closed, stopCtrl := srv.closed, srv.stopCtrl
	srv.mu.Unlock()
	if !closed || stopCtrl == nil {
		t.Fatalf("after timeout closed=%v stopCtrl=%v, want admission closed with pending controller cleanup", closed, stopCtrl != nil)
	}
	if _, err := srv.RenderSubscriptionDownload(t.Context(), "sub-stop-timeout", "standard", SubscriptionDownloadTarget{RequestHost: "sub.example.test"}); !errors.Is(err, ErrSubscriptionUnavailable) {
		t.Fatalf("admission while draining = %v, want ErrSubscriptionUnavailable", err)
	}
	if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("public listener still accepted connections after drain timeout")
	}
	secondCtx, secondCancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer secondCancel()
	if err := srv.StopWithContext(secondCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("repeated StopWithContext error = %v, want context.DeadlineExceeded while cleanup pending", err)
	}

	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-result:
		if !errors.Is(err, ErrSubscriptionUnavailable) {
			t.Fatalf("draining render error = %v, want ErrSubscriptionUnavailable", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("render did not finish after release")
	}
	waitForActiveRenders(t, srv, 0)
	deadline := time.Now().Add(2 * time.Second)
	for {
		srv.mu.Lock()
		stopCtrl = srv.stopCtrl
		renderDone := srv.renderDone
		srv.mu.Unlock()
		if stopCtrl == nil && renderDone == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("late render cleanup left stopCtrl=%v renderDone=%v", stopCtrl != nil, renderDone != nil)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServerRenderSubscriptionDownload_StopDrainsHTTPAndInternalOverlap(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-overlap", "overlap@e", 0)
	srv, port := startTestSubServer(t, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	blockQueriesOnTable(t, "settings", 2, entered, release, true)

	internalResult := make(chan error, 1)
	go func() {
		_, err := srv.RenderSubscriptionDownload(t.Context(), "sub-overlap", "standard", SubscriptionDownloadTarget{RequestHost: "sub.example.test"})
		internalResult <- err
	}()
	httpResult := make(chan error, 1)
	client := &http.Client{Timeout: 5 * time.Second}
	go func() {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/sub/sub-overlap", port), nil)
		if reqErr != nil {
			httpResult <- reqErr
			return
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			httpResult <- doErr
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		httpResult <- nil
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("both overlapping renders never entered the blocked settings reads")
	}

	stopCtx, stopCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer stopCancel()
	started := time.Now()
	if err := srv.StopWithContext(stopCtx); err != nil {
		t.Fatalf("StopWithContext overlapping request: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("StopWithContext overlap drain took %v", elapsed)
	}
	select {
	case err := <-internalResult:
		if !errors.Is(err, ErrSubscriptionUnavailable) {
			t.Fatalf("internal render error = %v, want ErrSubscriptionUnavailable", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("internal render did not stop")
	}
	select {
	case <-httpResult:
	case <-time.After(2 * time.Second):
		t.Fatal("overlapping public HTTP request did not finish")
	}
	waitForActiveRenders(t, srv, 0)
}

func TestServerRenderSubscriptionDownload_CancelsBlockedInboundRead(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-cancel-inbounds", "cancel-inbounds@e", 0)
	srv, _ := startTestSubServer(t, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	blockQueriesOnTable(t, "inbounds", 1, entered, release, true)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := srv.RenderSubscriptionDownload(ctx, "sub-cancel-inbounds", "standard", SubscriptionDownloadTarget{RequestHost: "sub.example.test"})
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("render never entered the blocked inbound read")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("render error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("render did not stop after request cancellation in inbound read")
	}
	waitForActiveRenders(t, srv, 0)
}
