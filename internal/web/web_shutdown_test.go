package web

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestServerStopWhenXrayNotRunningSucceeds(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	s := NewServer(nil)
	if err := s.Stop(); err != nil {
		t.Fatalf("expected nil error when stopping server with unstarted xray, got: %v", err)
	}
}

func TestServerStopPanelOnlyWithPreclosedListenerSucceeds(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	s := NewServer(nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	s.listener = ln
	s.httpServer = &http.Server{}
	go func() { _ = s.httpServer.Serve(ln) }()
	time.Sleep(10 * time.Millisecond)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.httpServer.Shutdown(shutdownCtx)

	if err := s.StopPanelOnly(context.Background()); err != nil {
		t.Fatalf("expected nil error when listener is already closed, got: %v", err)
	}
}

func TestServerStopPanelOnlyHonorsCallerDeadline(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	s := NewServer(nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.listener = ln
	entered, release := make(chan struct{}), make(chan struct{})
	s.httpServer = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})}
	t.Cleanup(func() {
		close(release)
		_ = s.httpServer.Close()
	})
	go func() { _ = s.httpServer.Serve(ln) }()
	requestDone := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 3 * time.Second}
		res, err := client.Get("http://" + ln.Addr().String())
		if err == nil {
			_ = res.Body.Close()
		}
		requestDone <- err
	}()
	select {
	case <-entered:
	case err := <-requestDone:
		t.Fatalf("handler did not start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := s.StopPanelOnly(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("active HTTP drain ignored its caller deadline: %v", err)
	}
}
