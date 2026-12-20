package netproxy

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNewHTTPClientStalledProxyHeadersTimeOutWithZeroClientTimeout(t *testing.T) {
	prev := defaultResponseHeaderTimeout
	defaultResponseHeaderTimeout = 80 * time.Millisecond
	t.Cleanup(func() { defaultResponseHeaderTimeout = prev })

	release := make(chan struct{})
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(proxySrv.Close)
	t.Cleanup(func() { close(release) })

	client, err := NewHTTPClient(proxySrv.URL, 0)
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		resp, reqErr := client.Get("http://example.invalid/")
		if reqErr == nil {
			resp.Body.Close()
		}
		errCh <- reqErr
	}()

	select {
	case reqErr := <-errCh:
		if reqErr == nil {
			t.Fatal("expected timeout error from stalled proxy, got nil")
		}
		var netErr net.Error
		if !errors.As(reqErr, &netErr) || !netErr.Timeout() {
			t.Fatalf("error = %v, want timeout net.Error", reqErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stalled proxy request hung instead of hitting ResponseHeaderTimeout")
	}
}
