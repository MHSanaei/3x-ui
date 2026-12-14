package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func adGuardServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	t.Setenv("XRAY_LOCATION_ASSET", t.TempDir())
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	old := adGuardClient.Transport
	adGuardClient.Transport = server.Client().Transport
	t.Cleanup(func() { adGuardClient.Transport = old })
	return server.URL
}

func TestAdGuardRefreshKeepsLastGoodDatabase(t *testing.T) {
	var body atomic.Value
	body.Store("||ads.example^")
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, body.Load())
	}) + "/list?key=private"
	update := func(wantChanged bool, wantErr string) string {
		t.Helper()
		changed, err := updateAdGuardList(t.Context(), source, true)
		if changed != wantChanged || (wantErr == "" && err != nil) || (wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr))) {
			t.Fatalf("changed=%t err=%v, want %t %q", changed, err, wantChanged, wantErr)
		}
		token, err := adGuardToken(source)
		if err != nil || !strings.HasPrefix(token, "ext:") || strings.Contains(token, "private") {
			t.Fatalf("unusable token %q: %v", token, err)
		}
		return token
	}
	initial := update(true, "")
	body.Store("! update\n||ads.example^")
	if update(false, "") != initial {
		t.Fatal("comment caused a reload")
	}
	body.Store("<html>error</html>")
	if update(false, "text filter list") != initial {
		t.Fatal("invalid update replaced last good database")
	}
	body.Store("||tracker.example^")
	if update(true, "") == initial {
		t.Fatal("changed content did not invalidate matcher")
	}
	files, err := os.ReadDir(assetDir())
	if err != nil || len(files) != 1 || filepath.Ext(files[0].Name()) != ".dat" {
		t.Fatalf("unexpected cache files: %v %v", files, err)
	}
}

func TestAdGuardRefusesPrivateDestinations(t *testing.T) {
	t.Setenv("XRAY_LOCATION_ASSET", t.TempDir())
	_, err := updateAdGuardList(t.Context(), "https://127.0.0.1/list?secret", true)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "private") {
		t.Fatalf("expected a redacted private address error, got %v", err)
	}
}

func TestAdGuardRejectsUnsafeDownloads(t *testing.T) {
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/insecure":
			http.Redirect(w, r, "http://example.org/a", http.StatusFound)
		case "/partial":
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprintln(w, "||partial.example^")
		default:
			http.Redirect(w, r, "/loop", http.StatusFound)
		}
	})
	for path, want := range map[string]string{"/insecure": "HTTPS", "/partial": "206", "/loop": "redirects"} {
		_, err := updateAdGuardList(t.Context(), source+path+"?secret", true)
		if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: expected %q, got %v", path, want, err)
		}
	}
}
