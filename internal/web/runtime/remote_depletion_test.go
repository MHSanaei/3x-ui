package runtime

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
