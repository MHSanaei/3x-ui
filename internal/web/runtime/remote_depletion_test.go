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
