package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

func TestRemoteLegacyDepletionCutoffWireContract(t *testing.T) {
	var gotPath, gotReason string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotReason = r.URL.Query().Get("reason")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"msg":"ok"}`))
	}))
	t.Cleanup(srv.Close)

	remote := NewRemote(nodeForPlainServer(t, srv, "insecure", "test-token"), nil)

	if dispatched, err := remote.TryLegacyDepletionCutoff(context.Background()); !dispatched || err != nil {
		t.Fatalf("legacy cutoff dispatched=%t: %v", dispatched, err)
	}
	if gotPath != "/panel/api/server/restartXrayService" {
		t.Fatalf("path = %q, want /panel/api/server/restartXrayService", gotPath)
	}
	if gotReason != "" {
		t.Fatalf("forced legacy restart unexpectedly used reason = %q", gotReason)
	}
	if len(gotBody) != 0 {
		t.Fatalf("legacy roster cutoff unexpectedly sent a request body: %s", gotBody)
	}
}

type cutoffRoundTripFunc func(*http.Request) (*http.Response, error)

func (f cutoffRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRemoteLegacyDepletionWriteFailure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		headers        bool
		transportRetry bool
		wantDispatched bool
	}{
		{name: "before headers"},
		{name: "after headers", headers: true, wantDispatched: true},
		{name: "transport retried zero-byte write", headers: true, transportRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"success":true}`)
			}))
			t.Cleanup(srv.Close)
			remote := NewRemote(nodeForPlainServer(t, srv, "insecure", "test-token"), nil)
			writeErr := errors.New("injected stale connection write failure")
			var requests int
			remote.clientOnce.Do(func() {
				remote.client = &http.Client{Transport: cutoffRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					requests++
					if requests != 1 {
						return http.DefaultTransport.RoundTrip(req)
					}
					trace := httptrace.ContextClientTrace(req.Context())
					if trace.GotConn != nil {
						trace.GotConn(httptrace.GotConnInfo{Reused: true})
					}
					if tc.headers && trace.WroteHeaders != nil {
						trace.WroteHeaders()
					}
					if trace.WroteRequest != nil {
						trace.WroteRequest(httptrace.WroteRequestInfo{Err: writeErr})
					}
					if tc.transportRetry && trace.GetConn != nil {
						trace.GetConn(req.URL.Host)
					}
					return nil, writeErr
				})}
			})
			if dispatched, err := remote.TryLegacyDepletionCutoff(t.Context()); dispatched != tc.wantDispatched || !errors.Is(err, writeErr) {
				t.Fatalf("write failure dispatched=%t, want %t; error=%v", dispatched, tc.wantDispatched, err)
			}
			if !tc.wantDispatched {
				if dispatched, err := remote.TryLegacyDepletionCutoff(t.Context()); !dispatched || err != nil || requests != 2 {
					t.Fatalf("retry dispatched=%t, requests=%d, error=%v", dispatched, requests, err)
				}
			}
		})
	}
}

func TestConfirmDepletionCutoffClassifiesOnlyExactPendingAndBusyCodes(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		hijackClose bool
		wantErr     bool
		wantPending bool
		wantBusy    bool
	}{
		{
			name:        "classified_pending",
			status:      http.StatusOK,
			body:        fmt.Sprintf(`{"success":false,"code":%q,"msg":"depletion cutoff is waiting for disabled credentials","obj":null}`, wirecodec.DepletionDesiredStatePendingCode),
			wantErr:     true,
			wantPending: true,
		},
		{
			name:     "classified_receiver_busy",
			status:   http.StatusOK,
			body:     fmt.Sprintf(`{"success":false,"code":%q,"msg":"depletion cutoff receiver is busy","obj":null}`, wirecodec.DepletionReceiverBusyCode),
			wantErr:  true,
			wantBusy: true,
		},
		{
			name:    "older_receiver_without_code",
			status:  http.StatusOK,
			body:    `{"success":false,"msg":"depletion cutoff is waiting for disabled credentials","obj":null}`,
			wantErr: true,
		},
		{
			name:    "busy_message_without_code_not_classified",
			status:  http.StatusOK,
			body:    `{"success":false,"msg":"DEPLETION_RECEIVER_BUSY","obj":null}`,
			wantErr: true,
		},
		{
			name:    "unknown_code_never_acknowledged",
			status:  http.StatusOK,
			body:    `{"success":false,"code":"UNKNOWN_PENDING_CODE","msg":"unknown"}`,
			wantErr: true,
		},
		{
			name:    "malformed_code_with_whitespace",
			status:  http.StatusOK,
			body:    `{"success":false,"code":"DEPLETION_DESIRED_STATE_PENDING ","msg":"pending"}`,
			wantErr: true,
		},
		{
			name:    "malformed_busy_code",
			status:  http.StatusOK,
			body:    `{"success":false,"code":"DEPLETION_RECEIVER_BUSY ","msg":"busy"}`,
			wantErr: true,
		},
		{
			name:    "code_in_message_only",
			status:  http.StatusOK,
			body:    `{"success":false,"msg":"DEPLETION_DESIRED_STATE_PENDING"}`,
			wantErr: true,
		},
		{
			name:    "success_true_with_pending_code_rejected",
			status:  http.StatusOK,
			body:    fmt.Sprintf(`{"success":true,"code":%q}`, wirecodec.DepletionDesiredStatePendingCode),
			wantErr: true,
		},
		{
			name:    "success_true_with_busy_code_rejected",
			status:  http.StatusOK,
			body:    fmt.Sprintf(`{"success":true,"code":%q}`, wirecodec.DepletionReceiverBusyCode),
			wantErr: true,
		},
		{
			name:    "http_500_with_pending_code_not_classified",
			status:  http.StatusInternalServerError,
			body:    fmt.Sprintf(`{"success":false,"code":%q}`, wirecodec.DepletionDesiredStatePendingCode),
			wantErr: true,
		},
		{
			name:    "http_503_with_busy_code_not_classified",
			status:  http.StatusServiceUnavailable,
			body:    fmt.Sprintf(`{"success":false,"code":%q}`, wirecodec.DepletionReceiverBusyCode),
			wantErr: true,
		},
		{
			name:    "http_401_auth_error_not_classified",
			status:  http.StatusUnauthorized,
			body:    fmt.Sprintf(`{"success":false,"code":%q}`, wirecodec.DepletionDesiredStatePendingCode),
			wantErr: true,
		},
		{
			name:    "malformed_json_not_classified",
			status:  http.StatusOK,
			body:    `{"success":false,"code":`,
			wantErr: true,
		},
		{
			name:        "network_eof_not_classified",
			hijackClose: true,
			wantErr:     true,
		},
		{
			name:    "clean_success",
			status:  http.StatusOK,
			body:    `{"success":true,"msg":"","obj":null}`,
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/panel/api/server/dropDepletedSessions" {
					t.Errorf("unexpected path %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if tc.hijackClose {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()

			remote := NewRemote(nodeForPlainServer(t, srv, "peer", "tok"), nil)
			err := remote.ConfirmDepletionCutoff(t.Context(), "peer-guid", []string{"depleted@example.test"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %t", err, tc.wantErr)
			}
			if got := errors.Is(err, ErrDepletionDesiredStatePending); got != tc.wantPending {
				t.Fatalf("Is(ErrDepletionDesiredStatePending) = %t, want %t (err=%v)", got, tc.wantPending, err)
			}
			if got := errors.Is(err, ErrDepletionReceiverBusy); got != tc.wantBusy {
				t.Fatalf("Is(ErrDepletionReceiverBusy) = %t, want %t (err=%v)", got, tc.wantBusy, err)
			}
		})
	}
}
