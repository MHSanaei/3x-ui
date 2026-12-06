package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestRemoteDropDepletedSessionsWireContract(t *testing.T) {
	var gotPath, gotReason string
	var gotBody struct {
		Emails []string `json:"emails"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotReason = r.URL.Query().Get("reason")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"msg":"ok"}`))
	}))
	t.Cleanup(srv.Close)

	remote := NewRemote(nodeForPlainServer(t, srv, "insecure", "test-token"), nil)

	wantEmails := []string{"a@test", "b@test"}
	if err := remote.DropDepletedSessions(context.Background(), wantEmails); err != nil {
		t.Fatalf("DropDepletedSessions: %v", err)
	}
	if gotPath != "/panel/api/server/restartXrayService" {
		t.Fatalf("path = %q, want /panel/api/server/restartXrayService", gotPath)
	}
	if gotReason != "client_depletion" {
		t.Fatalf("reason = %q, want client_depletion", gotReason)
	}
	if !slices.Equal(gotBody.Emails, wantEmails) {
		t.Fatalf("emails = %v, want %v", gotBody.Emails, wantEmails)
	}
}
