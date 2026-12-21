package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

type subscriptionTestRecorder struct {
	mu    sync.Mutex
	calls int
	host  string
	path  string
}

func (r *subscriptionTestRecorder) record(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.host = req.Host
	r.path = req.URL.Path
}

func (r *subscriptionTestRecorder) snapshot() (int, string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, r.host, r.path
}

func setSubscriptionTestSetting(t *testing.T, key, value string) {
	t.Helper()
	var setting model.Setting
	if err := database.GetDB().Where("key = ?", key).
		Assign(model.Setting{Value: value}).
		FirstOrCreate(&setting, model.Setting{Key: key}).Error; err != nil {
		t.Fatalf("seed setting %s=%q: %v", key, value, err)
	}
}

func newSubscriptionDownloadRouter(t *testing.T, handler http.Handler) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	_, port, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatalf("split test server host: %v", err)
	}
	for key, value := range map[string]string{
		"subListen":     "127.0.0.1",
		"subPort":       port,
		"subPath":       "/sub/",
		"subEnable":     "true",
		"subJsonEnable": "true",
		"subJsonPath":   "/json/",
		"subJsonURI":    "https://json.example.test/json/",
		"subURI":        "https://sub.example.test/custom/",
		"subDomain":     "",
	} {
		setSubscriptionTestSetting(t, key, value)
	}
	service.InvalidateSettingsCache()
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewClientController(router.Group("/panel/api/clients"))
	return router
}

type subscriptionDownloadTestResponse struct {
	Success bool                 `json:"success"`
	Msg     string               `json:"msg"`
	Obj     *subscriptionPayload `json:"obj"`
}

func requestSubscriptionDownload(t *testing.T, router *gin.Engine, subID, format string) (subscriptionDownloadTestResponse, *httptest.ResponseRecorder) {
	t.Helper()
	target := "/panel/api/clients/subscription/download/" + url.PathEscape(subID) + "?format=" + url.QueryEscape(format)
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Host = "panel.example.test"
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("download %s returned HTTP %d: %s", format, rec.Code, rec.Body.String())
	}
	var response subscriptionDownloadTestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode download response %s: %v", rec.Body.String(), err)
	}
	return response, rec
}

func TestDownloadSubscriptionStandardUsesConfiguredSubURIHost(t *testing.T) {
	const payload = "dmxlc3M6Ly9leGFtcGxl"
	recorder := &subscriptionTestRecorder{}
	router := newSubscriptionDownloadRouter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, payload)
	}))

	response, _ := requestSubscriptionDownload(t, router, "abcdef1234567890", "standard")
	if !response.Success || response.Obj == nil {
		t.Fatalf("standard download failed: %+v", response)
	}
	if response.Obj.Content != payload || response.Obj.ContentType != "text/plain; charset=utf-8" {
		t.Fatalf("standard download obj = %+v", response.Obj)
	}
	calls, host, path := recorder.snapshot()
	if calls != 1 || host != "sub.example.test" || path != "/sub/abcdef1234567890" {
		t.Fatalf("loopback request = calls:%d host:%q path:%q", calls, host, path)
	}
}

func TestDownloadSubscriptionAcceptsStoredSubIDs(t *testing.T) {
	cases := []struct {
		name string
		id   string
	}{
		{name: "uuid", id: "123e4567-e89b-12d3-a456-426614174000"},
		{name: "long hyphenated", id: "custom-client-id.with-dots_and-a-very-long-suffix-0123456789"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &subscriptionTestRecorder{}
			router := newSubscriptionDownloadRouter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				recorder.record(r)
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = io.WriteString(w, "ok")
			}))

			response, _ := requestSubscriptionDownload(t, router, tc.id, "standard")
			if !response.Success || response.Obj == nil || response.Obj.Content != "ok" {
				t.Fatalf("stored subId %q was rejected: %+v", tc.id, response)
			}
			calls, _, path := recorder.snapshot()
			if calls != 1 || path != "/sub/"+tc.id {
				t.Fatalf("stored subId %q loopback = calls:%d path:%q", tc.id, calls, path)
			}
		})
	}
}

func TestDownloadSubscriptionJSONUsesConfiguredSubURI(t *testing.T) {
	recorder := &subscriptionTestRecorder{}
	router := newSubscriptionDownloadRouter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"outbounds":[]}`)
	}))

	response, _ := requestSubscriptionDownload(t, router, "abcdef1234567890", "json")
	if !response.Success || response.Obj == nil || response.Obj.Content != `{"outbounds":[]}` {
		t.Fatalf("json download failed: %+v", response)
	}
	calls, host, path := recorder.snapshot()
	if calls != 1 || host != "json.example.test" || path != "/json/abcdef1234567890" {
		t.Fatalf("json loopback request = calls:%d host:%q path:%q", calls, host, path)
	}
}

func TestDownloadSubscriptionRejectsOversizedPayload(t *testing.T) {
	oversized := bytes.Repeat([]byte("x"), maxSubscriptionBodySize+1)
	router := newSubscriptionDownloadRouter(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(oversized)
	}))

	response, _ := requestSubscriptionDownload(t, router, "abcdef1234567890", "standard")
	if response.Success || response.Obj != nil {
		t.Fatalf("oversized payload was accepted: success=%t obj nil=%t len=%d", response.Success, response.Obj == nil, len(response.Obj.Content))
	}
	wantMsg := fmt.Sprintf(" (subscription payload exceeds %d bytes)", maxSubscriptionBodySize)
	if response.Msg != wantMsg {
		t.Fatalf("oversized payload msg = %q, want %q", response.Msg, wantMsg)
	}
}

func TestDownloadSubscriptionRejectsDisabledJSON(t *testing.T) {
	recorder := &subscriptionTestRecorder{}
	router := newSubscriptionDownloadRouter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		_, _ = io.WriteString(w, "unexpected")
	}))
	setSubscriptionTestSetting(t, "subJsonEnable", "false")
	service.InvalidateSettingsCache()

	response, _ := requestSubscriptionDownload(t, router, "abcdef1234567890", "json")
	if response.Success || response.Obj != nil {
		t.Fatalf("disabled json download succeeded: %+v", response)
	}
	if response.Msg != " (json subscription is disabled)" {
		t.Fatalf("disabled json msg = %q", response.Msg)
	}
	calls, _, _ := recorder.snapshot()
	if calls != 0 {
		t.Fatalf("disabled json still reached listener %d times", calls)
	}
}
