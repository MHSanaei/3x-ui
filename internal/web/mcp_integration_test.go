package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/robfig/cron/v3"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/sub"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/panel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

func setMCPEnabled(t *testing.T, enabled bool) {
	t.Helper()
	db := database.GetDB()
	if err := db.Where("key = ?", "mcpEnable").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "mcpEnable", Value: strconv.FormatBool(enabled)}).Error; err != nil {
		t.Fatal(err)
	}
}

func newMCPTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	setMCPEnabled(t, true)
	previous := global.GetWebServer()
	s := NewServer(nil)
	s.cron = cron.New(cron.WithLocation(time.Local), cron.WithSeconds())
	global.SetWebServer(s)
	t.Cleanup(func() {
		s.cancel()
		global.SetWebServer(previous)
	})
	engine, err := s.initRouter()
	if err != nil {
		t.Fatalf("init router: %v", err)
	}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return srv
}

func createToken(t *testing.T, name, scope string) string {
	t.Helper()
	view, err := (&panel.ApiTokenService{}).Create(name, scope, 0)
	if err != nil {
		t.Fatalf("create %s token: %v", scope, err)
	}
	return view.Token
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

type csrfHeader struct{ token string }

func (c csrfHeader) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if c.token != "" {
		r.Header.Set(session.CSRFHeaderName, c.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func fetchCSRFToken(t *testing.T, hc *http.Client, base string) string {
	t.Helper()
	resp, err := hc.Get(base + "/csrf-token")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Obj string `json:"obj"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Obj == "" {
		t.Fatalf("csrf token: %v (%q)", err, body.Obj)
	}
	return body.Obj
}

func connectMCP(t *testing.T, endpoint, token string) (*sdk.ClientSession, error) {
	t.Helper()
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "0"}, nil)
	return client.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: &http.Client{Transport: bearer{token}},
	}, nil)
}

// TestMCPEndpointUsesPanelAuth catches the MCP route escaping checkAPIAuth or
// token scopes, and tool calls that drop the caller's credentials on re-entry.
// The endpoint puts an admin token's whole reach in an agent's hands, so a panel
// serves it only after the operator has turned it on.
func TestMCPEndpointIsHiddenUntilEnabled(t *testing.T) {
	srv := newMCPTestServer(t)
	endpoint := srv.URL + "/panel/api/mcp"
	token := createToken(t, "admin", model.ApiScopeAdmin)

	if err := database.GetDB().Where("key = ?", "mcpEnable").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := connectMCP(t, endpoint, token); err == nil || !strings.HasSuffix(err.Error(), http.StatusText(http.StatusNotFound)) {
		t.Fatalf("default panel: connect err = %v, want a 404", err)
	}

	setMCPEnabled(t, true)
	session, err := connectMCP(t, endpoint, token)
	if err != nil {
		t.Fatalf("enabled panel: %v", err)
	}
	_ = session.Close()
}

func TestMCPEndpointUsesPanelAuth(t *testing.T) {
	srv := newMCPTestServer(t)
	endpoint := srv.URL + "/panel/api/mcp"

	t.Run("anonymous request is hidden", func(t *testing.T) {
		resp, err := http.Post(endpoint, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status %d, want 404", resp.StatusCode)
		}
	})

	t.Run("monitor token is refused", func(t *testing.T) {
		token := createToken(t, "monitor", model.ApiScopeMonitor)
		if _, err := connectMCP(t, endpoint, token); err == nil || !strings.HasSuffix(err.Error(), http.StatusText(http.StatusForbidden)) {
			t.Fatalf("connect err = %v, want a 403 refusal", err)
		}
	})

	t.Run("browser session needs CSRF and carries it into tool calls", func(t *testing.T) {
		if err := (&panel.UserService{}).UpdateFirstUser("mcpuser", "mcp-pass-123"); err != nil {
			t.Fatal(err)
		}
		jar, _ := cookiejar.New(nil)
		hc := &http.Client{Jar: jar}
		login := url.Values{"username": {"mcpuser"}, "password": {"mcp-pass-123"}}
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/login", strings.NewReader(login.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set(session.CSRFHeaderName, fetchCSRFToken(t, hc, srv.URL))
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		csrf := fetchCSRFToken(t, hc, srv.URL)

		connect := func(token string) (*sdk.ClientSession, error) {
			client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "0"}, nil)
			return client.Connect(context.Background(), &sdk.StreamableClientTransport{
				Endpoint: endpoint, HTTPClient: &http.Client{Jar: jar, Transport: csrfHeader{token}},
			}, nil)
		}
		if _, err := connect(""); err == nil || !strings.HasSuffix(err.Error(), http.StatusText(http.StatusForbidden)) {
			t.Fatalf("session without CSRF: err = %v, want a 403 refusal", err)
		}
		mcpSession, err := connect(csrf)
		if err != nil {
			t.Fatalf("connect with CSRF: %v", err)
		}
		defer func() { _ = mcpSession.Close() }()
		// An inner POST passes CSRFMiddleware only if the cookie and token were forwarded.
		res, err := mcpSession.CallTool(context.Background(), &sdk.CallToolParams{
			Name: "call_api", Arguments: map[string]any{"method": "POST", "path": "/inbounds/resetAllTraffics"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if text := res.Content[0].(*sdk.TextContent).Text; res.IsError {
			t.Fatalf("inner POST failed: %s", text)
		}
	})

	t.Run("admin token reaches real handlers", func(t *testing.T) {
		session, err := connectMCP(t, endpoint, createToken(t, "admin", model.ApiScopeAdmin))
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer func() { _ = session.Close() }()
		res, err := session.CallTool(context.Background(), &sdk.CallToolParams{
			Name: "call_api", Arguments: map[string]any{"method": "GET", "path": "/inbounds/list"},
		})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(*sdk.TextContent).Text
		if res.IsError || text != "[]" {
			t.Fatalf("got (%q, isErr=%v), want the empty inbound list", text, res.IsError)
		}
	})
}

// forwardedHost adds the header a reverse proxy sets in front of the panel.
type forwardedHost struct {
	next http.RoundTripper
	host string
}

func (f forwardedHost) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Forwarded-Host", f.host)
	return f.next.RoundTrip(r)
}

func callMCPTool(t *testing.T, s *sdk.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	text := res.Content[0].(*sdk.TextContent).Text
	if res.IsError {
		t.Fatalf("%s failed: %s", name, text)
	}
	return text
}

// TestMCPToolsMatchRESTBehindAProxy catches tool calls dropping X-Forwarded-Host (share links
// then name the panel's internal address) and an empty host list being reported as "ok".
func TestMCPToolsMatchRESTBehindAProxy(t *testing.T) {
	srv := newMCPTestServer(t)
	service.RegisterSubLinkProvider(sub.NewLinkProvider())
	t.Cleanup(func() { service.RegisterSubLinkProvider(nil) })
	token := createToken(t, "admin", model.ApiScopeAdmin)
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint:   srv.URL + "/panel/api/mcp",
		HTTPClient: &http.Client{Transport: forwardedHost{bearer{token}, "panel.example.com"}},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	var inbound struct {
		Id int `json:"id"`
	}
	created := callMCPTool(t, session, "save_inbound", map[string]any{"inbound": map[string]any{
		"remark": "lab", "protocol": "vless", "port": 39443, "enable": true,
		"settings":       map[string]any{"clients": []any{}, "decryption": "none"},
		"streamSettings": map[string]any{"network": "tcp", "security": "none"},
	}})
	if err := json.Unmarshal([]byte(created), &inbound); err != nil || inbound.Id == 0 {
		t.Fatalf("save_inbound returned %q (%v)", created, err)
	}
	callMCPTool(t, session, "save_client", map[string]any{
		"client":      map[string]any{"email": "alice", "id": "11111111-2222-4333-8444-555555555555"},
		"inbound_ids": []any{inbound.Id},
	})

	links := callMCPTool(t, session, "get_client_links", map[string]any{"email": "alice"})
	want := `["vless://11111111-2222-4333-8444-555555555555@panel.example.com:39443?encryption=none&security=none&type=tcp#lab-alice"]`
	if links != want {
		t.Errorf("get_client_links:\n got %s\nwant %s", links, want)
	}

	if hosts := callMCPTool(t, session, "list_hosts", map[string]any{"inbound_id": inbound.Id}); hosts != "[]" {
		t.Errorf("list_hosts for an inbound without host groups = %q, want []", hosts)
	}
}

// TestMCPEndpointAnswersGetWith405 catches the event-stream probe MCP clients send after
// initialize being answered 404: the spec allows a stream or 405, and SDKs report the rest as errors.
func TestMCPEndpointAnswersGetWith405(t *testing.T) {
	srv := newMCPTestServer(t)
	token := createToken(t, "admin", model.ApiScopeAdmin)
	probe := func() *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/panel/api/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}

	if resp := probe(); resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodPost {
		t.Fatalf("enabled panel: GET = %d with Allow %q, want 405 with Allow POST", resp.StatusCode, resp.Header.Get("Allow"))
	}
	setMCPEnabled(t, false)
	if resp := probe(); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled panel: GET = %d, want the endpoint hidden behind a 404", resp.StatusCode)
	}
}
