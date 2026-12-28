package controller

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func newNodeCredentialTestEngine(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewNodeController(engine.Group("/panel/api/nodes"))
	return engine
}

func TestNodeControllerResponsesDoNotLeakApiToken(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	if err := database.GetDB().Create(&model.Node{
		Name:     "stored-node",
		Scheme:   "https",
		Address:  "example.com",
		Port:     2053,
		BasePath: "/",
		ApiToken: "stored-secret-token",
		Enable:   true,
	}).Error; err != nil {
		t.Fatalf("seed node: %v", err)
	}

	for _, path := range []string{"/panel/api/nodes/list", "/panel/api/nodes/get/1"} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", path, w.Code, w.Body.String())
		}
		body := w.Body.String()
		if strings.Contains(body, "stored-secret-token") || strings.Contains(body, "apiToken") {
			t.Fatalf("%s leaked api token: %s", path, body)
		}
		if !strings.Contains(body, `"hasApiToken":true`) {
			t.Fatalf("%s did not expose credential presence: %s", path, body)
		}
	}
}

func TestNodeControllerProbeReportsHeartbeatPersistenceFailure(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"obj":{"cpu":1,"mem":{"current":1,"total":2},"xray":{"version":"1","state":"running"},"panelVersion":"v3.6.0","panelGuid":"guid","uptime":7,"netIO":{"up":3,"down":4}}}`))
	}))
	defer remote.Close()
	host, portString, err := net.SplitHostPort(strings.TrimPrefix(remote.URL, "http://"))
	if err != nil {
		t.Fatalf("split remote addr: %v", err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatalf("parse remote port: %v", err)
	}
	node := &model.Node{Scheme: "http", Address: host, Port: port, BasePath: "/", ApiToken: "t", Enable: true, AllowPrivateAddress: true}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("seed node: %v", err)
	}

	db := database.GetDB()
	const callback = "test:fail_node_heartbeat_update"
	errInjected := errors.New("injected heartbeat persistence failure")
	if err := db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "nodes" {
			tx.AddError(errInjected)
		}
	}); err != nil {
		t.Fatalf("register update callback: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Callback().Update().Remove(callback); err != nil {
			t.Errorf("remove update callback: %v", err)
		}
	})

	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/panel/api/nodes/probe/"+strconv.Itoa(node.Id), nil))
	if !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatalf("probe reported success despite heartbeat persistence failure: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), errInjected.Error()) {
		t.Fatalf("probe response omitted persistence error: %s", w.Body.String())
	}
}

func TestNodeControllerProbeRejectsStaleOrDeletedBindingAndAllowsDisabled(t *testing.T) {
	t.Run("disabled_node_manual_probe_succeeds", func(t *testing.T) {
		engine := newNodeCredentialTestEngine(t)
		remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"obj":{"cpu":1,"mem":{"current":1,"total":2},"xray":{"version":"1","state":"running"},"panelVersion":"v3.6.0","panelGuid":"disabled-guid","uptime":7,"netIO":{"up":3,"down":4}}}`))
		}))
		defer remote.Close()
		host, portString, err := net.SplitHostPort(strings.TrimPrefix(remote.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(portString)
		if err != nil {
			t.Fatal(err)
		}
		node := &model.Node{Name: "disabled-probe", ApiToken: "t", Scheme: "http", Address: host, Port: port, BasePath: "/", Enable: false, AllowPrivateAddress: true}
		if err := database.GetDB().Create(node).Error; err != nil {
			t.Fatal(err)
		}
		// Node.Enable has GORM default:true; disable explicitly after Create.
		if err := database.GetDB().Model(&model.Node{}).Where("id = ?", node.Id).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/panel/api/nodes/probe/"+strconv.Itoa(node.Id), nil))
		if !strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatalf("disabled node manual probe failed: %s", w.Body.String())
		}
		var got model.Node
		if err := database.GetDB().Take(&got, node.Id).Error; err != nil {
			t.Fatal(err)
		}
		if got.Status != "online" || got.Guid != "disabled-guid" || got.UptimeSecs != 7 || got.Enable {
			t.Fatalf("unexpected disabled node state after probe: %+v", got)
		}
	})

	cases := []struct {
		name   string
		mutate func(t *testing.T, db *gorm.DB, node *model.Node)
		verify func(t *testing.T, db *gorm.DB, node *model.Node)
	}{
		{
			name: "concurrent_edit",
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node) {
				if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("address", "192.0.2.77").Error; err != nil {
					t.Fatal(err)
				}
			},
			verify: func(t *testing.T, db *gorm.DB, node *model.Node) {
				var got model.Node
				if err := db.Take(&got, node.Id).Error; err != nil {
					t.Fatal(err)
				}
				if got.Address != "192.0.2.77" || got.Guid == "stale-guid" {
					t.Fatalf("edited node overwritten by stale manual probe: %+v", got)
				}
			},
		},
		{
			name: "concurrent_delete",
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node) {
				if err := db.Where("id = ?", node.Id).Delete(&model.Node{}).Error; err != nil {
					t.Fatal(err)
				}
			},
			verify: func(t *testing.T, db *gorm.DB, node *model.Node) {
				var count int64
				if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Count(&count).Error; err != nil || count != 0 {
					t.Fatalf("deleted node count=%d err=%v", count, err)
				}
			},
		},
		{
			name: "concurrent_newer_heartbeat",
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node) {
				if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Updates(map[string]any{
					"last_heartbeat": time.Now().Unix() + 60, "guid": "newer-guid", "uptime_secs": uint64(999),
				}).Error; err != nil {
					t.Fatal(err)
				}
			},
			verify: func(t *testing.T, db *gorm.DB, node *model.Node) {
				var got model.Node
				if err := db.Take(&got, node.Id).Error; err != nil {
					t.Fatal(err)
				}
				if got.Guid != "newer-guid" || got.UptimeSecs != 999 {
					t.Fatalf("newer heartbeat overwritten by stale manual probe: %+v", got)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := newNodeCredentialTestEngine(t)
			inFlight, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(inFlight)
				<-release
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"success":true,"obj":{"cpu":1,"mem":{"current":1,"total":2},"xray":{"version":"1","state":"running"},"panelVersion":"v3.6.0","panelGuid":"stale-guid","uptime":7,"netIO":{"up":3,"down":4}}}`))
			}))
			defer func() {
				unblock()
				remote.Close()
			}()
			host, portString, err := net.SplitHostPort(strings.TrimPrefix(remote.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(portString)
			if err != nil {
				t.Fatal(err)
			}
			node := &model.Node{Name: tc.name, Scheme: "http", Address: host, Port: port, BasePath: "/", ApiToken: "t", Enable: true, AllowPrivateAddress: true}
			if err := database.GetDB().Create(node).Error; err != nil {
				t.Fatal(err)
			}

			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/panel/api/nodes/probe/"+strconv.Itoa(node.Id), nil))
			}()
			<-inFlight
			tc.mutate(t, database.GetDB(), node)
			unblock()
			<-done

			if !strings.Contains(w.Body.String(), `"success":false`) || !strings.Contains(w.Body.String(), service.ErrStaleNodeHeartbeat.Error()) {
				t.Fatalf("stale manual probe did not fail truthfully: %s", w.Body.String())
			}
			tc.verify(t, database.GetDB(), node)
		})
	}
}

func TestNodeControllerAddAcceptsTokenButReturnsView(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer input-secret-token" {
			t.Errorf("Authorization = %q", got)
		}
		if r.URL.Path != "/panel/api/server/status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"obj":{"cpu":1,"mem":{"current":1,"total":2},"xray":{"version":"1","state":"running"},"panelVersion":"v3.4.1","panelGuid":"guid","uptime":7,"netIO":{"up":3,"down":4}}}`))
	}))
	defer remote.Close()
	host, portString, err := net.SplitHostPort(strings.TrimPrefix(remote.URL, "http://"))
	if err != nil {
		t.Fatalf("split remote addr: %v", err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatalf("parse remote port: %v", err)
	}

	payload := map[string]any{
		"name":                "added-node",
		"scheme":              "http",
		"address":             host,
		"port":                port,
		"basePath":            "/",
		"apiToken":            "input-secret-token",
		"enable":              true,
		"allowPrivateAddress": true,
	}
	raw, _ := json.Marshal(payload)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/nodes/add", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("add status = %d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "input-secret-token") || strings.Contains(body, "apiToken") {
		t.Fatalf("add response leaked api token: %s", body)
	}
	if !strings.Contains(body, `"hasApiToken":true`) {
		t.Fatalf("add response did not expose credential presence: %s", body)
	}

	var stored model.Node
	if err := database.GetDB().Where("name = ?", "added-node").First(&stored).Error; err != nil {
		t.Fatalf("load stored node: %v", err)
	}
	if stored.ApiToken != "input-secret-token" {
		t.Fatalf("stored token = %q, want input-secret-token", stored.ApiToken)
	}
}

func TestNodeControllerUpdateBlankApiTokenKeepsStoredToken(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/panel/api/server/status" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer stored-secret-token" {
			t.Fatalf("Authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"obj":{"cpu":1,"mem":{"current":1,"total":2},"xray":{"version":"1","state":"running"},"panelVersion":"v3.4.1","panelGuid":"guid","uptime":7,"netIO":{"up":3,"down":4}}}`))
	}))
	defer remote.Close()
	host, portString, err := net.SplitHostPort(strings.TrimPrefix(remote.URL, "http://"))
	if err != nil {
		t.Fatalf("split remote addr: %v", err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatalf("parse remote port: %v", err)
	}
	node := &model.Node{
		Name:                "stored-node",
		Scheme:              "http",
		Address:             host,
		Port:                port,
		BasePath:            "/",
		ApiToken:            "stored-secret-token",
		Enable:              true,
		AllowPrivateAddress: true,
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("seed node: %v", err)
	}

	payload := map[string]any{
		"name":                "stored-node-renamed",
		"scheme":              "http",
		"address":             host,
		"port":                port,
		"basePath":            "/",
		"apiToken":            "",
		"enable":              true,
		"allowPrivateAddress": true,
	}
	raw, _ := json.Marshal(payload)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/nodes/update/"+strconv.Itoa(node.Id), strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("update status = %d body=%s", w.Code, w.Body.String())
	}

	var stored model.Node
	if err := database.GetDB().Where("id = ?", node.Id).First(&stored).Error; err != nil {
		t.Fatalf("load stored node: %v", err)
	}
	if stored.ApiToken != "stored-secret-token" {
		t.Fatalf("blank update changed token to %q", stored.ApiToken)
	}
	if stored.Name != "stored-node-renamed" {
		t.Fatalf("stored name = %q, want stored-node-renamed", stored.Name)
	}
}
