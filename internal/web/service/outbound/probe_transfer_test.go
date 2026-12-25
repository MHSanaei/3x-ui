package outbound

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type transferTransport func(*http.Request) (*http.Response, error)

func (f transferTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestNodeTrafficTransferNeedsFullBody(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		status, bytes, length int
		encoding              string
		readErr               error
		reason                string
		httpStatus            int
	}{
		{"complete", 200, 65536, 65536, "", nil, "", 0},
		{"chunked", 200, 65536, -1, "identity", nil, "", 0},
		{"headers only", 200, 0, 65536, "", nil, "partial", 0},
		{"first packet and reset", 200, 1428, 65536, "", io.ErrUnexpectedEOF, "partial", 0},
		{"stall after 16 KiB", 200, 16 << 10, 65536, "", context.DeadlineExceeded, "partial", 0},
		{"short chunked body", 200, 16 << 10, -1, "", nil, "partial", 0},
		{"short declared body", 200, 1428, 1428, "", nil, "partial", 0},
		{"timeout before body", 200, 0, 65536, "", context.DeadlineExceeded, "timeout", 0},
		{"oversized", 200, 65537, -1, "", nil, "response", 0},
		{"oversized declaration", 200, 65536, 65537, "", nil, "response", 0},
		{"encoded", 200, 65536, 65536, "gzip", nil, "response", 0},
		{"redirect", 302, 65536, 65536, "", nil, "http", 302},
		{"empty", 204, 0, 0, "", nil, "http", 204},
		{"error page", 503, 100, 100, "gzip", nil, "http", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			tr := transferTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.String() != "https://speed.cloudflare.com/__down?bytes=65536" || req.Header.Get("Accept-Encoding") != "identity" {
					t.Fatal(req.URL)
				}
				var body io.Reader = strings.NewReader(strings.Repeat("x", tc.bytes))
				if tc.readErr != nil {
					body = io.MultiReader(body, iotest.ErrReader(tc.readErr))
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {"https://example.test/"}, "Content-Encoding": {tc.encoding}}, ContentLength: int64(tc.length), Body: io.NopCloser(body)}, nil
			})
			want := TransferResult{Reason: tc.reason, HTTPStatus: tc.httpStatus}
			if got := checkTransfer(t.Context(), tr); got != want || calls != 1 {
				t.Fatalf("got %+v after %d requests, want %+v after one", got, calls, want)
			}
		})
	}
}

func TestNodeTrafficTransferDoesNotExposeRawDialErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{{context.DeadlineExceeded, "timeout"}, {errors.New("dial 192.0.2.1: internal detail"), "connection"}} {
		tr := transferTransport(func(*http.Request) (*http.Response, error) { return nil, tc.err })
		if got := checkTransfer(t.Context(), tr); got != (TransferResult{Reason: tc.want}) {
			t.Fatalf("got %+v, want only %q", got, tc.want)
		}
	}
}

func TestManualLatencyTestDoesNotSuppressScheduledChecks(t *testing.T) {
	httpTestSemaphore.Lock()
	defer httpTestSemaphore.Unlock()
	starts := 0
	withStubProcess(t, func(cfg *xray.Config, _ string) batchProcess {
		starts++
		return &stubProcess{cfg: cfg, startErr: io.ErrUnexpectedEOF}
	})
	ProbeTransfers(t.Context(), []string{"edge"}, []any{map[string]any{"tag": "edge", "protocol": "vless"}}, nil)
	if starts != 1 {
		t.Fatalf("scheduled probe launched %d times during a manual test", starts)
	}
}

func TestNodeTrafficTransferUnavailableIsNotFailure(t *testing.T) {
	starts := 0
	withStubProcess(t, func(cfg *xray.Config, _ string) batchProcess {
		starts++
		if len(cfg.InboundConfigs) != 1 || cfg.InboundConfigs[0].Listen == nil || !strings.Contains(string(cfg.InboundConfigs[0].Settings), `"auth":"password"`) {
			t.Fatal("expected one private, authenticated listener")
		}
		if !strings.Contains(string(cfg.RouterConfig), `"outboundTag":"edge"`) {
			t.Fatal("missing route pin")
		}
		return &stubProcess{cfg: cfg, startErr: io.ErrUnexpectedEOF}
	})
	proxy := []any{map[string]any{"tag": "edge", "protocol": "vless"}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		ctx context.Context
		tag string
	}{{ctx, "edge"}, {t.Context(), "missing"}, {t.Context(), "edge"}} {
		if got := ProbeTransfers(tc.ctx, []string{tc.tag}, proxy, nil); len(got) != 0 {
			t.Fatal(got)
		}
	}
	if starts != 1 {
		t.Fatalf("got %d process starts", starts)
	}
}

type exitedTransferCore struct {
	*stubProcess
	exited atomic.Bool
}

func (p *exitedTransferCore) Start() error {
	if err := p.stubProcess.Start(); err != nil {
		return err
	}
	go func(l net.Listener) {
		defer l.Close()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			// The readiness check closes without sending a SOCKS handshake.
			var hello [1]byte
			n, _ := c.Read(hello[:])
			if n > 0 {
				p.exited.Store(true)
			}
			c.Close()
			if n > 0 {
				return
			}
		}
	}(p.listeners[0])
	return nil
}

func (p *exitedTransferCore) IsRunning() bool {
	return p.stubProcess.IsRunning() && !p.exited.Load()
}

func TestNodeTrafficLocalExitCannotReportFailure(t *testing.T) {
	withStubProcess(t, func(cfg *xray.Config, _ string) batchProcess {
		return &exitedTransferCore{stubProcess: &stubProcess{cfg: cfg, serveSocks: false}}
	})
	ctx := t.Context()
	got := ProbeTransfers(ctx, []string{"edge"}, []any{map[string]any{"protocol": "vless", "tag": "edge"}}, nil)
	if _, ok := got["edge"]; ok {
		t.Fatal("exited tester produced a path result")
	}
}

func TestTransferCoreExitKeepsOnlyCompletedSuccesses(t *testing.T) {
	items := []*httpBatchItem{
		{tag: "ok", result: &TestOutboundResult{Success: true}},
		{tag: "interrupted", result: &TestOutboundResult{Error: "partial"}},
	}
	got := transferResults(items, ErrTransferCoreExited)
	if success, ok := got["ok"]; len(got) != 1 || !ok || success != (TransferResult{}) {
		t.Fatalf("core exit should retain only complete transfers, got %+v", got)
	}
}
