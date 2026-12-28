package netproxy

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestNewHTTPClientResponseHeaderTimeoutAppliesOnlyToZeroTimeout(t *testing.T) {
	prev := defaultResponseHeaderTimeout
	defaultResponseHeaderTimeout = 100 * time.Millisecond
	t.Cleanup(func() { defaultResponseHeaderTimeout = prev })
	const delay = 250 * time.Millisecond
	httpProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(delay):
			_, _ = w.Write([]byte("ok"))
		case <-r.Context().Done():
		}
	}))
	defer httpProxy.Close()

	for _, p := range []struct {
		name string
		url  string
	}{
		{"http", httpProxy.URL},
		{"socks5", delayedSOCKSProxy(t, delay)},
	} {
		t.Run(p.name, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				timeout time.Duration
				scoped  time.Duration
			}{
				{"zero", 0, 0},
				{"positive", 3 * time.Second, 0},
				{"scoped", 50 * time.Millisecond, 3 * time.Second},
			} {
				t.Run(tc.name, func(t *testing.T) {
					client, err := NewHTTPClient(p.url, tc.timeout)
					if err != nil {
						t.Fatal(err)
					}
					defer client.CloseIdleConnections()
					if tc.scoped != 0 {
						copyClient := *client
						copyClient.Timeout = tc.scoped
						client = &copyClient
					}
					req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.invalid/", nil)
					if err != nil {
						t.Fatal(err)
					}
					resp, err := client.Do(req)
					if tc.timeout == 0 {
						if resp != nil {
							resp.Body.Close()
						}
						var netErr net.Error
						if !errors.As(err, &netErr) || !netErr.Timeout() {
							t.Fatalf("zero-timeout client error = %v, want header timeout", err)
						}
						return
					}
					if err != nil {
						t.Fatalf("longer request was interrupted by the header timeout: %v", err)
					}
					defer resp.Body.Close()
					body, err := io.ReadAll(resp.Body)
					if err != nil || resp.StatusCode != http.StatusOK || string(body) != "ok" {
						t.Fatalf("status=%d body=%q error=%v", resp.StatusCode, body, err)
					}
				})
			}
		})
	}
}

// delayedSOCKSProxy completes a local SOCKS5 handshake and acts as the HTTP
// peer so the test exercises the real proxied transport without external DNS.
func delayedSOCKSProxy(t *testing.T, delay time.Duration) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				var greeting [3]byte
				if _, err := io.ReadFull(conn, greeting[:]); err != nil || greeting != [3]byte{5, 1, 0} {
					return
				}
				if _, err := conn.Write([]byte{5, 0}); err != nil {
					return
				}
				var header [4]byte
				if _, err := io.ReadFull(conn, header[:]); err != nil || header != [4]byte{5, 1, 0, 3} {
					return
				}
				var length [1]byte
				if _, err := io.ReadFull(conn, length[:]); err != nil {
					return
				}
				if _, err := io.CopyN(io.Discard, conn, int64(length[0])+2); err != nil {
					return
				}
				if _, err := conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
					return
				}
				if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
					return
				}
				time.Sleep(delay)
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
			}()
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); workers.Wait() })
	return "socks5://" + ln.Addr().String()
}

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
