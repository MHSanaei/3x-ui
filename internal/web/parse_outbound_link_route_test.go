package web

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/panel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

type parseLinkReply struct {
	status       int
	cacheControl string
	Success      bool           `json:"success"`
	Msg          string         `json:"msg"`
	Obj          map[string]any `json:"obj"`
}

func postParseLink(t *testing.T, hc *http.Client, endpoint, link string, header http.Header) parseLinkReply {
	t.Helper()
	return postParseLinkForm(t, hc, endpoint, url.Values{"link": {link}}, header)
}

func postParseLinkForm(t *testing.T, hc *http.Client, endpoint string, form url.Values, header http.Header) parseLinkReply {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	reply := parseLinkReply{status: resp.StatusCode, cacheControl: resp.Header.Get("Cache-Control")}
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
			t.Fatalf("decode reply: %v", err)
		}
	}
	return reply
}

func bearerHeader(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

// TestParseOutboundLinkRouteKeepsThePanelBoundary drives the registered route through the
// real middleware chain: the link carries credentials, so only an admin may send it.
func TestParseOutboundLinkRouteKeepsThePanelBoundary(t *testing.T) {
	srv := httptest.NewServer(newTestEngine(t))
	t.Cleanup(srv.Close)
	endpoint := srv.URL + "/panel/api/xray/parseOutboundLink"
	const link = "trojan://route-secret@example.com:8443?security=tls#edge"

	t.Run("anonymous caller is hidden", func(t *testing.T) {
		if reply := postParseLink(t, http.DefaultClient, endpoint, link, nil); reply.status != http.StatusNotFound {
			t.Fatalf("status %d, want 404", reply.status)
		}
	})

	t.Run("restricted tokens are refused", func(t *testing.T) {
		for _, scope := range []string{model.ApiScopeMonitor, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin} {
			reply := postParseLink(t, http.DefaultClient, endpoint, link, bearerHeader(createToken(t, scope, scope)))
			if reply.status != http.StatusForbidden {
				t.Errorf("%s token: status %d, want 403", scope, reply.status)
			}
		}
	})

	t.Run("admin token parses", func(t *testing.T) {
		reply := postParseLink(t, http.DefaultClient, endpoint, link, bearerHeader(createToken(t, "admin", model.ApiScopeAdmin)))
		if !reply.Success || reply.Obj["protocol"] != "trojan" || reply.Obj["tag"] != "edge" {
			t.Fatalf("reply = %+v", reply)
		}
		// The reply carries the link's credentials.
		if reply.cacheControl != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", reply.cacheControl)
		}
	})

	t.Run("browser session needs the CSRF token", func(t *testing.T) {
		if err := (&panel.UserService{}).UpdateFirstUser("linkuser", "link-pass-123"); err != nil {
			t.Fatal(err)
		}
		jar, _ := cookiejar.New(nil)
		hc := &http.Client{Jar: jar}
		form := url.Values{"username": {"linkuser"}, "password": {"link-pass-123"}}
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set(session.CSRFHeaderName, fetchCSRFToken(t, hc, srv.URL))
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login status %d", resp.StatusCode)
		}

		if reply := postParseLink(t, hc, endpoint, link, nil); reply.status != http.StatusForbidden {
			t.Fatalf("session without CSRF: status %d, want 403", reply.status)
		}
		reply := postParseLink(t, hc, endpoint, link, http.Header{session.CSRFHeaderName: {fetchCSRFToken(t, hc, srv.URL)}})
		if !reply.Success || reply.Obj["tag"] != "edge" {
			t.Fatalf("session with CSRF: reply = %+v", reply)
		}
	})

	admin := bearerHeader(createToken(t, "admin-errors", model.ApiScopeAdmin))

	t.Run("a refusal quotes neither the link nor logs it", func(t *testing.T) {
		reply := postParseLink(t, http.DefaultClient, endpoint, "vless://route-secret@exa%zzmple.com:443", admin)
		if reply.Success || reply.Obj != nil || strings.Contains(reply.Msg, "route-secret") {
			t.Fatalf("reply = %+v", reply)
		}
		if logs := strings.Join(logger.GetLogs(1000, "DEBUG"), "\n"); strings.Contains(logs, "route-secret") {
			t.Fatalf("the panel log quotes the link:\n%s", logs)
		}
	})

	t.Run("proxy URLs only with includeProxy", func(t *testing.T) {
		const proxy = "socks5h://alice:proxy-secret@proxy.example.com:1080#Office"
		if reply := postParseLink(t, http.DefaultClient, endpoint, proxy, admin); reply.Success || reply.Obj != nil {
			t.Fatalf("without includeProxy: reply = %+v", reply)
		}
		for _, flag := range []string{"false", "0", "yes"} {
			reply := postParseLinkForm(t, http.DefaultClient, endpoint, url.Values{"link": {proxy}, "includeProxy": {flag}}, admin)
			if reply.Success || reply.Obj != nil {
				t.Fatalf("includeProxy=%s: reply = %+v", flag, reply)
			}
		}
		// A boolean form field, as the API docs describe it.
		for _, flag := range []string{"true", "1", "True"} {
			reply := postParseLinkForm(t, http.DefaultClient, endpoint, url.Values{"link": {proxy}, "includeProxy": {flag}}, admin)
			if !reply.Success || reply.Obj["protocol"] != "socks" || reply.Obj["targetStrategy"] != "AsIs" || reply.Obj["tag"] != "Office" {
				t.Fatalf("includeProxy=%s: reply = %+v", flag, reply)
			}
		}

		const broken = "socks5://alice:proxy-secret@proxy.example.com:0"
		reply := postParseLinkForm(t, http.DefaultClient, endpoint, url.Values{"link": {broken}, "includeProxy": {"true"}}, admin)
		if reply.Success || reply.Obj != nil || strings.Contains(reply.Msg, "proxy-secret") {
			t.Fatalf("broken proxy URL: reply = %+v", reply)
		}
		if logs := strings.Join(logger.GetLogs(1000, "DEBUG"), "\n"); strings.Contains(logs, "proxy-secret") {
			t.Fatalf("the panel log quotes the proxy URL:\n%s", logs)
		}
	})

	t.Run("a body over the panel limit is not parsed", func(t *testing.T) {
		huge := "trojan://route-secret@example.com:8443?pad=" + strings.Repeat("a", 11<<20) + "#edge"
		reply := postParseLink(t, http.DefaultClient, endpoint, huge, admin)
		if reply.Success || reply.Obj != nil || strings.Contains(reply.Msg, "route-secret") {
			t.Fatalf("oversized body: success=%v msg=%.200q", reply.Success, reply.Msg)
		}
	})
}
