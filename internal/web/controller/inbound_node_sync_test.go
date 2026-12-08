package controller

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestInboundTLSAdmissionAcrossNodeAndOperatorScopes(t *testing.T) {
	engine, auth := newAPIAuthTestEngine(t)
	api := engine.Group("/panel/api")
	api.Use(auth.checkAPIAuth, auth.enforceTokenScope)
	inbounds := &InboundController{}
	api.POST("/inbounds/add", inbounds.addInbound)
	api.POST("/inbounds/update/:id", inbounds.updateInbound)
	previous := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(previous) })

	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certServer.Close)
	pair := certServer.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	validStream, err := json.Marshal(map[string]any{
		"network": "tcp", "security": "tls",
		"tlsSettings": map[string]any{"certificates": []map[string]any{{
			"certificate": []string{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}))},
			"key":         []string{string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const invalidStream = `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{}]}}`
	for i, scope := range []string{model.ApiScopeNodeSync, model.ApiScopeNodeAdmin, model.ApiScopeAdmin} {
		t.Run(scope, func(t *testing.T) {
			token := scope + "-tls-fixture"
			db := database.GetDB()
			if err := db.Create(&model.ApiToken{Name: token, Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: scope}).Error; err != nil {
				t.Fatal(err)
			}
			port := strconv.Itoa(45001 + i)
			tag := "tls-" + scope
			request := func(path, stream, enable string) (bool, string) {
				t.Helper()
				form := url.Values{
					"protocol": {"vless"}, "port": {port}, "tag": {tag},
					"settings": {`{"clients":[],"decryption":"none"}`}, "streamSettings": {stream},
				}
				if enable != "" {
					form.Set("enable", enable)
				}
				req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/"+path, strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("Authorization", "Bearer "+token)
				out := httptest.NewRecorder()
				engine.ServeHTTP(out, req)
				var result struct {
					Success bool
					Msg     string
					Code    string
				}
				if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil || out.Code != http.StatusOK {
					t.Fatalf("%s returned HTTP %d: %s (%v)", path, out.Code, out.Body, err)
				}
				return result.Success, result.Code + " " + result.Msg
			}
			reject := func(path, enable string) {
				t.Helper()
				ok, detail := request(path, invalidStream, enable)
				if ok || !strings.Contains(detail, "TLS") || (scope != model.ApiScopeAdmin &&
					!strings.HasPrefix(detail, string(wirecodec.InboundTLSInvalid)+" ")) {
					t.Fatalf("%s with enable=%q: expected TLS rejection, got %q", path, enable, detail)
				}
			}
			reject("add", "true")
			var count int64
			if err := db.Model(&model.Inbound{}).Where("port = ?", port).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("invalid push inserted %d rows: %v", count, err)
			}
			if ok, detail := request("add", string(validStream), "true"); !ok {
				t.Fatalf("valid TLS add failed: %s", detail)
			}
			var stored, after model.Inbound
			if err := db.Where("port = ?", port).First(&stored).Error; err != nil {
				t.Fatal(err)
			}
			path := "update/" + strconv.Itoa(stored.Id)
			reject(path, "true")
			if scope == model.ApiScopeAdmin {
				reject(path, "false")
				reject(path, "")
			}
			if err := db.First(&after, stored.Id).Error; err != nil || !reflect.DeepEqual(stored, after) {
				t.Fatalf("invalid update changed stored inbound: %v", err)
			}
			if scope != model.ApiScopeAdmin {
				if ok, detail := request(path, invalidStream, "false"); !ok {
					t.Fatalf("disabled node draft failed: %s", detail)
				}
				if err := db.First(&after, stored.Id).Error; err != nil || after.Enable {
					t.Fatalf("node push did not disable the inbound: %v", err)
				}
			}
		})
	}
}

// Each "{}" of the pushed list decodes into a whole traffic row, so a body under the size
// cap could still cost the panel close to a gigabyte; the list is capped by entry count.
func TestPushClientTrafficsCapsTheListByEntryCount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewInboundController(engine.Group("/panel/api/inbounds"))
	body := `{"masterGuid":"m","traffics":[` + strings.TrimSuffix(strings.Repeat("{},", maxPushedClientTraffics+1), ",") + `]}`
	req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/pushClientTraffics", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatalf("an over-long traffic list was accepted: %.200s", w.Body.String())
	}
}

func TestNodeSyncConfigReconcilePortConflictIsSafeAndTyped(t *testing.T) {
	engine, a := newAPIAuthTestEngine(t)
	api := engine.Group("/panel/api")
	api.Use(a.checkAPIAuth, a.enforceTokenScope)
	controller := &InboundController{}
	api.POST("/inbounds/add", controller.addInbound)
	api.POST("/inbounds/update/:id", controller.updateInbound)
	const token = "typed-conflict-fixture"
	db := database.GetDB()
	if err := db.Create(&model.ApiToken{Name: token, Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: model.ApiScopeNodeSync}).Error; err != nil {
		t.Fatal(err)
	}
	const occupiedPort = 45310
	existing := model.Inbound{UserId: 1, Enable: true, Tag: "owner", Remark: "private-marker", Protocol: model.VLESS, Port: occupiedPort, Settings: `{"clients":[]}`}
	updating := model.Inbound{UserId: 1, Enable: true, Tag: "updating", Protocol: model.VLESS, Port: occupiedPort + 1, Settings: existing.Settings}
	for _, ib := range []*model.Inbound{&existing, &updating} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"add", "update/" + strconv.Itoa(updating.Id)} {
		t.Run(path, func(t *testing.T) {
			form := url.Values{
				"protocol": {"vless"}, "port": {strconv.Itoa(occupiedPort)}, "tag": {"updating"},
				"enable": {"true"}, "settings": {existing.Settings}, "streamSettings": {`{"network":"tcp"}`},
			}
			if path == "add" {
				form.Set("tag", "new")
			}
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/"+path, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			out := httptest.NewRecorder()
			engine.ServeHTTP(out, req)
			var response struct {
				Success bool
				Code    string
			}
			if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil || out.Code != http.StatusOK ||
				response.Success || response.Code != string(wirecodec.InboundPortConflict) ||
				strings.Contains(out.Body.String(), "private-marker") {
				t.Fatalf("expected safe typed response, HTTP %d body %s, err %v", out.Code, out.Body.String(), err)
			}
		})
	}
}

func TestInboundConfigBindingKeepsAdminDetailsAndRedactsNodePushes(t *testing.T) {
	for _, fromNode := range []bool{false, true} {
		t.Run(strconv.FormatBool(fromNode), func(t *testing.T) {
			router := gin.New()
			router.POST("/", func(c *gin.Context) {
				if bindInboundConfig(c, &model.Inbound{}, fromNode) {
					t.Error("accepted a nonnumeric port")
				}
			})
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("port=private-marker"))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != http.StatusOK || !strings.Contains(body, `"success":false`) {
				t.Fatalf("expected validation failure, got %d %s", response.Code, body)
			}
			if fromNode {
				if !strings.Contains(body, `"code":"INBOUND_VALIDATION_FAILED"`) || !strings.Contains(body, `"obj":null`) || strings.Contains(body, "private-marker") {
					t.Fatalf("expected safe node error: %s", body)
				}
			} else if !strings.Contains(body, `"issues"`) || !strings.Contains(body, "invalid syntax") {
				t.Fatalf("expected detailed admin error: %s", body)
			}
		})
	}
}
