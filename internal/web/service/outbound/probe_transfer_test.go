package outbound

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type transferTransport func(*http.Request) (*http.Response, error)

func (f transferTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestNodeTrafficTransferNeedsFullBody(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		status, bytes, length int
		want                  bool
	}{
		{"complete", 200, 65536, 65536, true},
		{"chunked", 200, 65536, -1, true},
		{"headers only", 200, 0, 65536, false},
		{"first packet", 200, 1428, 65536, false},
		{"partial", 200, 16 << 10, -1, false},
		{"oversized", 200, 65537, -1, false},
		{"redirect", 302, 65536, 65536, false},
		{"empty", 204, 0, 0, false},
		{"error page", 503, 65536, 65536, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			tr := transferTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.String() != "https://speed.cloudflare.com/__down?bytes=65536" || req.Header.Get("Accept-Encoding") != "identity" {
					t.Fatal(req.URL)
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {"https://example.test/"}}, ContentLength: int64(tc.length), Body: io.NopCloser(strings.NewReader(strings.Repeat("x", tc.bytes)))}, nil
			})
			if checkTransfer(t.Context(), tr) != tc.want || calls != 1 {
				t.Fatalf("expected pass=%v and one request, calls=%d", tc.want, calls)
			}
		})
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
