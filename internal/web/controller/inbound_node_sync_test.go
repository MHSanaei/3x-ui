package controller

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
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
	t.Cleanup(func() {
		runtime.SetManager(previous)
		_ = (&service.XrayService{}).IsNeedRestartAndSetFalse()
	})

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
	existing := model.Inbound{UserId: 1, Enable: true, Tag: "owner", Remark: "private-marker", Protocol: model.VLESS, Port: occupiedPort, Settings: `{"clients":[],"decryption":"none"}`}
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

type writerQueuedContext struct {
	context.Context
	calls  atomic.Int32
	queued chan struct{}
	once   sync.Once
}

func (c *writerQueuedContext) Done() <-chan struct{} {
	if c.calls.Add(1) >= 2 {
		c.once.Do(func() { close(c.queued) })
	}
	return c.Context.Done()
}

type pauseLocalRuntime struct {
	runtime.Runtime
	applies atomic.Int32
	dels    atomic.Int32
	mu      sync.Mutex
	onAdd   func(*model.Inbound) error
}

func (p *pauseLocalRuntime) setOnAdd(fn func(*model.Inbound) error) {
	p.mu.Lock()
	p.onAdd = fn
	p.mu.Unlock()
}

func (p *pauseLocalRuntime) AddInbound(ctx context.Context, ib *model.Inbound) error {
	p.applies.Add(1)
	p.mu.Lock()
	fn := p.onAdd
	p.mu.Unlock()
	if fn != nil {
		if err := fn(ib); err != nil {
			return err
		}
	}
	return p.Runtime.AddInbound(ctx, ib)
}

func (p *pauseLocalRuntime) DelInbound(ctx context.Context, ib *model.Inbound) error {
	p.dels.Add(1)
	return p.Runtime.DelInbound(ctx, ib)
}

func TestNodeSyncInboundPushHonorsCancellationAndSkipsCommittedReplay(t *testing.T) {
	engine, auth := newAPIAuthTestEngine(t)
	api := engine.Group("/panel/api")
	api.Use(auth.checkAPIAuth, auth.enforceTokenScope)
	controller := &InboundController{}
	api.POST("/inbounds/add", controller.addInbound)
	api.POST("/inbounds/update/:id", controller.updateInbound)
	previous := runtime.GetManager()
	mgr := runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}})
	rtProbe := &pauseLocalRuntime{Runtime: mgr.Local()}
	mgr.SetLocalRuntimeOverride(rtProbe)
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(previous) })

	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)

	const token = "reconcile-cancel-replay-fixture"
	db := database.GetDB()
	if err := db.Create(&model.ApiToken{Name: token, Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: model.ApiScopeNodeSync}).Error; err != nil {
		t.Fatal(err)
	}
	seedSettings := `{"clients":[{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000101","email":"c1@node.test","enable":true}],"decryption":"none"}`
	seed := model.Inbound{
		UserId: 1, Enable: true, Tag: "peer-vless-1", Remark: "initial-remark",
		Protocol: model.VLESS, Port: 46301, Settings: seedSettings, StreamSettings: `{"network":"tcp"}`,
	}
	var seeded *model.Inbound
	if created, _, err := (&service.InboundService{FromNodeSync: true}).AddInbound(&seed); err != nil {
		t.Fatalf("seed AddInbound: %v", err)
	} else {
		seeded = created
	}

	t.Run("canceled_push_does_not_commit_after_caller_disconnect", func(t *testing.T) {
		if err := db.Create(&xray.ClientTraffic{InboundId: seeded.Id, Email: "park@writer.test", Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
		parkStarted, releasePark := make(chan struct{}), make(chan struct{})
		var parkOnce sync.Once
		const parkHook = "test:park_inbound_push_writer"
		if err := db.Callback().Update().Before("gorm:update").Register(parkHook, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "client_traffics" {
				parkOnce.Do(func() {
					close(parkStarted)
					<-releasePark
				})
			}
		}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Callback().Update().Remove(parkHook) }()

		parkDone := make(chan error, 1)
		go func() {
			parkDone <- (&service.InboundService{}).BumpClientsLastOnline([]string{"park@writer.test"})
		}()
		<-parkStarted

		updBase, cancelUpd := context.WithCancel(t.Context())
		defer cancelUpd()
		updCtx := &writerQueuedContext{Context: updBase, queued: make(chan struct{})}
		updForm := url.Values{
			"protocol": {"vless"}, "port": {"46301"}, "tag": {"peer-vless-1"},
			"remark": {"canceled-update"}, "enable": {"true"},
			"settings":       {`{"clients":[{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000102","email":"c2@node.test","enable":true}],"decryption":"none"}`},
			"streamSettings": {`{"network":"tcp"}`},
		}
		updDone := make(chan struct{})
		go func() {
			defer close(updDone)
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(seeded.Id), strings.NewReader(updForm.Encode())).WithContext(updCtx)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			engine.ServeHTTP(httptest.NewRecorder(), req)
		}()
		select {
		case <-updCtx.queued:
		case <-time.After(150 * time.Millisecond):
		}

		addBase, cancelAdd := context.WithCancel(t.Context())
		defer cancelAdd()
		addCtx := &writerQueuedContext{Context: addBase, queued: make(chan struct{})}
		addForm := url.Values{
			"protocol": {"vless"}, "port": {"46302"}, "tag": {"canceled-add-tag"},
			"remark": {"canceled-add"}, "enable": {"true"},
			"settings": {seedSettings}, "streamSettings": {`{"network":"tcp"}`},
		}
		addDone := make(chan struct{})
		go func() {
			defer close(addDone)
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/add", strings.NewReader(addForm.Encode())).WithContext(addCtx)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			engine.ServeHTTP(httptest.NewRecorder(), req)
		}()
		select {
		case <-addCtx.queued:
		case <-time.After(150 * time.Millisecond):
		}

		cancelUpd()
		cancelAdd()
		close(releasePark)
		<-updDone
		<-addDone
		if err := <-parkDone; err != nil {
			t.Fatalf("parked write: %v", err)
		}
		service.StopTrafficWriter()
		service.StartTrafficWriter()

		var after model.Inbound
		if err := db.First(&after, seeded.Id).Error; err != nil {
			t.Fatal(err)
		}
		if after.Remark != "initial-remark" {
			t.Fatalf("canceled update committed remark = %q, want initial-remark", after.Remark)
		}
		var addedCount int64
		if err := db.Model(&model.Inbound{}).Where("tag = ?", "canceled-add-tag").Count(&addedCount).Error; err != nil {
			t.Fatal(err)
		}
		if addedCount != 0 {
			t.Fatalf("canceled add committed %d inbound rows, want 0", addedCount)
		}
	})

	t.Run("replayed_node_push_skips_redundant_writes_until_db_state_drifts", func(t *testing.T) {
		var writes atomic.Int32
		const countHook = "test:count_inbound_push_writes"
		countFn := func(tx *gorm.DB) {
			if tx.Statement == nil {
				return
			}
			switch tx.Statement.Table {
			case "inbounds", "clients", "client_inbounds", "client_traffics":
				writes.Add(1)
			}
		}
		for _, reg := range []func(string, func(*gorm.DB)) error{
			db.Callback().Create().Before("gorm:create").Register,
			db.Callback().Update().Before("gorm:update").Register,
			db.Callback().Delete().Before("gorm:delete").Register,
		} {
			if err := reg(countHook, countFn); err != nil {
				t.Fatal(err)
			}
		}
		defer func() {
			_ = db.Callback().Create().Remove(countHook)
			_ = db.Callback().Update().Remove(countHook)
			_ = db.Callback().Delete().Remove(countHook)
		}()

		pushForm := url.Values{
			"protocol": {"vless"}, "port": {"46301"}, "tag": {"peer-vless-1"},
			"remark": {"committed-push"}, "enable": {"true"},
			"settings":       {`{"clients":[{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000101","email":"c1@node.test","enable":true},{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000103","email":"c3@node.test","enable":true}],"decryption":"none"}`},
			"streamSettings": {`{"network":"tcp"}`}, "sniffing": {`{"enabled":false}`},
		}
		sendPush := func() {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(seeded.Id), strings.NewReader(pushForm.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			out := httptest.NewRecorder()
			engine.ServeHTTP(out, req)
			var resp struct {
				Success bool
				Msg     string
			}
			if err := json.Unmarshal(out.Body.Bytes(), &resp); err != nil || out.Code != http.StatusOK || !resp.Success {
				t.Fatalf("push HTTP %d: %s (%v)", out.Code, out.Body.String(), err)
			}
		}

		writes.Store(0)
		sendPush()
		if firstWrites := writes.Load(); firstWrites == 0 {
			t.Fatal("initial push performed 0 writes")
		}
		var revAfterFirst string
		if err := db.Model(&model.Inbound{}).Select("snapshot_revision").Where("id = ?", seeded.Id).Scan(&revAfterFirst).Error; err != nil {
			t.Fatal(err)
		}

		writes.Store(0)
		sendPush()
		if replayWrites := writes.Load(); replayWrites != 0 {
			t.Fatalf("identical replayed node push executed %d DB writes, want 0", replayWrites)
		}
		var revAfterReplay string
		if err := db.Model(&model.Inbound{}).Select("snapshot_revision").Where("id = ?", seeded.Id).Scan(&revAfterReplay).Error; err != nil {
			t.Fatal(err)
		}
		if revAfterReplay != revAfterFirst {
			t.Fatalf("identical replay mutated snapshot_revision from %q to %q", revAfterFirst, revAfterReplay)
		}

		if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "c3@node.test").Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		writes.Store(0)
		sendPush()
		if driftWrites := writes.Load(); driftWrites == 0 {
			t.Fatal("replay after local client_traffics drift skipped reconciliation writes")
		}
		var ct xray.ClientTraffic
		if err := db.Where("email = ?", "c3@node.test").First(&ct).Error; err != nil || !ct.Enable {
			t.Fatalf("reconcile after drift left c3@node.test enable=%v (err=%v), want true", ct.Enable, err)
		}
	})

	t.Run("in_flight_node_push_commits_past_caller_timeout_and_replay_skips_second_restart", func(t *testing.T) {
		xraySvc := &service.XrayService{}
		_ = xraySvc.IsNeedRestartAndSetFalse()

		slowSeed := &model.Inbound{
			UserId: 1, Protocol: model.VLESS, Port: 47301, Tag: "peer-slow-1",
			Remark: "before-slow-push", Enable: true,
			Settings:       `{"clients":[{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000401","email":"s1@node.test","enable":true}],"decryption":"none"}`,
			StreamSettings: `{"network":"tcp"}`, Sniffing: `{"enabled":false}`,
		}
		if _, _, err := (&service.InboundService{FromNodeSync: true}).AddInbound(slowSeed); err != nil {
			t.Fatalf("seed inbound: %v", err)
		}
		_ = xraySvc.IsNeedRestartAndSetFalse()
		rtProbe.applies.Store(0)

		var inboundsUpdates atomic.Int32
		var lockedReads atomic.Int32
		overlapEnteredWriter := make(chan struct{})
		var overlapOnce sync.Once

		const inFlightHook = "test:in_flight_node_push_timeout"
		const queryHook = "test:in_flight_locked_reads"
		txEntered := make(chan struct{})
		releaseTx := make(chan struct{})
		var enterOnce sync.Once
		if err := db.Callback().Update().Before("gorm:update").Register(inFlightHook, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "inbounds" {
				inboundsUpdates.Add(1)
				enterOnce.Do(func() {
					close(txEntered)
					<-releaseTx
				})
			}
		}); err != nil {
			t.Fatalf("register callback: %v", err)
		}
		defer func() { _ = db.Callback().Update().Remove(inFlightHook) }()

		if err := db.Callback().Query().After("gorm:query").Register(queryHook, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "inbounds" {
				if _, locked := tx.Statement.Clauses["FOR"]; locked {
					if lockedReads.Add(1) >= 3 {
						overlapOnce.Do(func() { close(overlapEnteredWriter) })
					}
				}
			}
		}); err != nil {
			t.Fatalf("register query callback: %v", err)
		}
		defer func() { _ = db.Callback().Query().Remove(queryHook) }()

		runtimeEntered := make(chan struct{})
		releaseRuntime := make(chan struct{})
		var runtimeOnce sync.Once
		rtProbe.setOnAdd(func(_ *model.Inbound) error {
			runtimeOnce.Do(func() {
				close(runtimeEntered)
				<-releaseRuntime
			})
			return nil
		})
		defer rtProbe.setOnAdd(nil)

		slowForm := url.Values{
			"protocol": {"vless"}, "port": {"47301"}, "tag": {"peer-slow-1"},
			"remark": {"committed-past-timeout"}, "enable": {"true"},
			"settings":       {`{"clients":[{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000401","email":"s1@node.test","enable":true},{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000402","email":"s2@node.test","enable":true}],"decryption":"none"}`},
			"streamSettings": {`{"network":"tcp"}`}, "sniffing": {`{"enabled":false}`},
		}

		reqCtx, cancelCaller := context.WithCancel(context.Background())
		defer cancelCaller()
		pushDone := make(chan struct{})
		go func() {
			defer close(pushDone)
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(slowSeed.Id), strings.NewReader(slowForm.Encode())).WithContext(reqCtx)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			engine.ServeHTTP(httptest.NewRecorder(), req)
		}()

		<-txEntered
		cancelCaller()
		close(releaseTx)
		<-runtimeEntered

		stored, err := (&service.InboundService{}).GetInbound(slowSeed.Id)
		if err != nil {
			t.Fatalf("GetInbound while runtime callback paused: %v", err)
		}
		if stored.Remark != "committed-past-timeout" {
			t.Fatalf("in-flight node push rolled back on caller timeout: remark = %q, want committed-past-timeout", stored.Remark)
		}
		var committedClients int64
		if err := db.Model(&model.ClientInbound{}).Where("inbound_id = ?", slowSeed.Id).Count(&committedClients).Error; err != nil || committedClients != 2 {
			t.Fatalf("committed client memberships while runtime paused = %d (err=%v), want 2", committedClients, err)
		}

		// A retry whose own caller cancels while waiting for the first runtime apply
		// leaves promptly instead of blocking until the runtime callback finishes.
		cancelRetryCtx, cancelRetry := context.WithCancel(context.Background())
		cancelRetryDone := make(chan struct{})
		go func() {
			defer close(cancelRetryDone)
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(slowSeed.Id), strings.NewReader(slowForm.Encode())).WithContext(cancelRetryCtx)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			engine.ServeHTTP(httptest.NewRecorder(), req)
		}()
		for lockedReads.Load() < 2 {
			time.Sleep(time.Millisecond)
		}
		cancelRetry()
		select {
		case <-cancelRetryDone:
		case <-time.After(time.Second):
			t.Fatal("canceled retry remained blocked on paused runtime apply")
		}

		// Submit a live overlapping retry while the runtime callback is still held open.
		overlapOut := httptest.NewRecorder()
		overlapDone := make(chan struct{})
		go func() {
			defer close(overlapDone)
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(slowSeed.Id), strings.NewReader(slowForm.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			engine.ServeHTTP(overlapOut, req)
		}()
		<-overlapEnteredWriter
		close(releaseRuntime)
		<-overlapDone
		<-pushDone

		if overlapOut.Code != http.StatusOK || !strings.Contains(overlapOut.Body.String(), `"success":true`) {
			t.Fatalf("overlapping retry HTTP %d: %s", overlapOut.Code, overlapOut.Body.String())
		}
		if got := inboundsUpdates.Load(); got != 1 {
			t.Fatalf("overlapping retry executed %d inbound DB updates, want 1", got)
		}
		if got := rtProbe.applies.Load(); got != 1 {
			t.Fatalf("overlapping retry executed %d runtime applies, want 1", got)
		}
		if !xraySvc.IsNeedRestartAndSetFalse() {
			t.Fatal("initial committed push with stopped local Xray did not arm pending restart")
		}
		if xraySvc.IsNeedRestartAndSetFalse() {
			t.Fatal("overlapping retry armed a duplicate Xray restart")
		}

		var writes atomic.Int32
		const replayWriteHook = "test:count_slow_replay_writes"
		for _, reg := range []func(string, func(*gorm.DB)) error{
			db.Callback().Create().Before("gorm:create").Register,
			db.Callback().Update().Before("gorm:update").Register,
			db.Callback().Delete().Before("gorm:delete").Register,
		} {
			if err := reg(replayWriteHook, func(tx *gorm.DB) {
				if tx.Statement != nil {
					writes.Add(1)
				}
			}); err != nil {
				t.Fatalf("register count hook: %v", err)
			}
		}
		defer func() {
			_ = db.Callback().Create().Remove(replayWriteHook)
			_ = db.Callback().Update().Remove(replayWriteHook)
			_ = db.Callback().Delete().Remove(replayWriteHook)
		}()

		replayReq := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(slowSeed.Id), strings.NewReader(slowForm.Encode()))
		replayReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		replayReq.Header.Set("Authorization", "Bearer "+token)
		replayOut := httptest.NewRecorder()
		engine.ServeHTTP(replayOut, replayReq)
		if replayOut.Code != http.StatusOK {
			t.Fatalf("replay HTTP %d: %s", replayOut.Code, replayOut.Body.String())
		}
		if got := writes.Load(); got != 0 {
			t.Fatalf("replay after late commit executed %d DB writes, want 0", got)
		}
		if got := rtProbe.applies.Load(); got != 1 {
			t.Fatalf("sequential replay executed another runtime apply: got %d, want 1", got)
		}
		if xraySvc.IsNeedRestartAndSetFalse() {
			t.Fatal("identical replay re-armed Xray restart after first restart flag was already consumed")
		}

		// A failed runtime apply invalidates its receipt so a retry re-applies, but
		// must not delete a newer receipt that already superseded it.
		failForm := url.Values{
			"protocol": {"vless"}, "port": {"47301"}, "tag": {"peer-slow-1"},
			"remark": {"failed-apply-remark"}, "enable": {"true"},
			"settings":       {slowForm.Get("settings")},
			"streamSettings": {`{"network":"tcp"}`}, "sniffing": {`{"enabled":true,"destOverride":["http"]}`},
		}
		rtProbe.setOnAdd(func(_ *model.Inbound) error {
			return errors.New("transient runtime apply failure")
		})
		failReq := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(slowSeed.Id), strings.NewReader(failForm.Encode()))
		failReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		failReq.Header.Set("Authorization", "Bearer "+token)
		engine.ServeHTTP(httptest.NewRecorder(), failReq)

		rtProbe.setOnAdd(nil)
		writes.Store(0)
		retryAfterFail := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(slowSeed.Id), strings.NewReader(failForm.Encode()))
		retryAfterFail.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		retryAfterFail.Header.Set("Authorization", "Bearer "+token)
		engine.ServeHTTP(httptest.NewRecorder(), retryAfterFail)
		if writes.Load() == 0 {
			t.Fatal("retry after failed runtime apply short-circuited on a failed receipt")
		}

		staleEntered := make(chan struct{})
		releaseStale := make(chan struct{})
		var staleOnce sync.Once
		rtProbe.setOnAdd(func(ib *model.Inbound) error {
			if ib != nil && ib.Remark == "stale-failing-remark" {
				staleOnce.Do(func() {
					close(staleEntered)
					<-releaseStale
				})
				return errors.New("stale runtime apply failure")
			}
			return nil
		})
		staleForm := url.Values{
			"protocol": {"vless"}, "port": {"47301"}, "tag": {"peer-slow-1"},
			"remark": {"stale-failing-remark"}, "enable": {"true"},
			"settings":       {slowForm.Get("settings")},
			"streamSettings": {`{"network":"tcp"}`}, "sniffing": {`{"enabled":false}`},
		}
		staleDone := make(chan struct{})
		go func() {
			defer close(staleDone)
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(slowSeed.Id), strings.NewReader(staleForm.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			engine.ServeHTTP(httptest.NewRecorder(), req)
		}()
		<-staleEntered

		lockedBeforeStaleRetry := lockedReads.Load()
		staleRetryOut := httptest.NewRecorder()
		staleRetryDone := make(chan struct{})
		go func() {
			defer close(staleRetryDone)
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(slowSeed.Id), strings.NewReader(staleForm.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			engine.ServeHTTP(staleRetryOut, req)
		}()
		for lockedReads.Load() <= lockedBeforeStaleRetry {
			time.Sleep(time.Millisecond)
		}

		newerForm := url.Values{
			"protocol": {"vless"}, "port": {"47301"}, "tag": {"peer-slow-1"},
			"remark": {"newer-current-remark"}, "enable": {"false"},
			"settings":       {slowForm.Get("settings")},
			"streamSettings": {`{"network":"tcp"}`}, "sniffing": {`{"enabled":true,"destOverride":["tls"]}`},
		}
		newerReq := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(slowSeed.Id), strings.NewReader(newerForm.Encode()))
		newerReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		newerReq.Header.Set("Authorization", "Bearer "+token)
		newerOut := httptest.NewRecorder()
		engine.ServeHTTP(newerOut, newerReq)
		if newerOut.Code != http.StatusOK || !strings.Contains(newerOut.Body.String(), `"success":true`) {
			t.Fatalf("newer disabling push HTTP %d: %s", newerOut.Code, newerOut.Body.String())
		}
		select {
		case <-staleRetryDone:
			t.Fatal("waiting retry exited before stale runtime callback finished")
		default:
		}
		storedNewer, err := (&service.InboundService{}).GetInbound(slowSeed.Id)
		if err != nil {
			t.Fatalf("GetInbound after newer disabling push: %v", err)
		}
		if storedNewer.Enable || storedNewer.Remark != "newer-current-remark" {
			t.Fatalf("stored inbound after newer push = (enable=%v, remark=%q), want (false, newer-current-remark)", storedNewer.Enable, storedNewer.Remark)
		}

		writesBeforeRelease := writes.Load()
		appliesBeforeRelease := rtProbe.applies.Load()
		delsBeforeRelease := rtProbe.dels.Load()
		close(releaseStale)
		<-staleDone
		<-staleRetryDone
		rtProbe.setOnAdd(nil)

		afterStale, err := (&service.InboundService{}).GetInbound(slowSeed.Id)
		if err != nil {
			t.Fatalf("GetInbound after stale callback release: %v", err)
		}
		if afterStale.Enable || afterStale.Remark != "newer-current-remark" {
			t.Fatalf("waiting retry overwrote newer inbound state: got (enable=%v, remark=%q), want (false, newer-current-remark)", afterStale.Enable, afterStale.Remark)
		}
		if gotWrites := writes.Load() - writesBeforeRelease; gotWrites != 0 {
			t.Fatalf("waiting retry performed %d additional DB writes after newer update, want 0", gotWrites)
		}
		if gotApplies, gotDels := rtProbe.applies.Load()-appliesBeforeRelease, rtProbe.dels.Load()-delsBeforeRelease; gotApplies != 0 || gotDels != 0 {
			t.Fatalf("waiting retry performed runtime work after newer update: appliesDelta=%d delsDelta=%d", gotApplies, gotDels)
		}
		if staleRetryOut.Code != http.StatusOK || !strings.Contains(staleRetryOut.Body.String(), `"success":false`) || !strings.Contains(staleRetryOut.Body.String(), string(wirecodec.InboundApplyFailed)) {
			t.Fatalf("waiting retry response = HTTP %d %s, want retryable %s failure", staleRetryOut.Code, staleRetryOut.Body.String(), wirecodec.InboundApplyFailed)
		}

		writes.Store(0)
		appliesBeforeNewerReplay := rtProbe.applies.Load()
		delsBeforeNewerReplay := rtProbe.dels.Load()
		newerReplay := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(slowSeed.Id), strings.NewReader(newerForm.Encode()))
		newerReplay.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		newerReplay.Header.Set("Authorization", "Bearer "+token)
		newerReplayOut := httptest.NewRecorder()
		engine.ServeHTTP(newerReplayOut, newerReplay)
		if newerReplayOut.Code != http.StatusOK || !strings.Contains(newerReplayOut.Body.String(), `"success":true`) {
			t.Fatalf("newer replay HTTP %d: %s", newerReplayOut.Code, newerReplayOut.Body.String())
		}
		if got := writes.Load(); got != 0 || rtProbe.applies.Load() != appliesBeforeNewerReplay || rtProbe.dels.Load() != delsBeforeNewerReplay {
			t.Fatalf("stale failed apply evicted newer receipt: writes=%d appliesDelta=%d delsDelta=%d", got, rtProbe.applies.Load()-appliesBeforeNewerReplay, rtProbe.dels.Load()-delsBeforeNewerReplay)
		}
	})

	t.Run("two_masters_pushing_identical_inbound_marks_client_shared_and_blocks_retirement", func(t *testing.T) {
		const (
			masterA = "master-guid-alpha"
			masterB = "master-guid-bravo"
			email   = "shared-trojan@node.test"
		)
		trojanSeed := &model.Inbound{
			UserId: 1, Protocol: model.Trojan, Port: 48301, Tag: "peer-trojan-shared",
			Remark: "multi-master", Enable: true,
			Settings: `{"clients":[]}`, StreamSettings: `{"network":"tcp"}`, Sniffing: `{"enabled":false}`,
		}
		if _, _, err := (&service.InboundService{FromNodeSync: true, MasterGuid: masterA}).AddInbound(trojanSeed); err != nil {
			t.Fatalf("seed trojan inbound: %v", err)
		}

		clientPayload := `{"clients":[{"password":"trojan-pw-shared","email":"` + email + `","subId":"sub-shared-trojan","enable":true,"created_at":1700000000000,"updated_at":1700000000000}]}`
		emptyPayload := `{"clients":[]}`
		sendAs := func(masterGuid, settings string) {
			t.Helper()
			form := url.Values{
				"protocol": {"trojan"}, "port": {"48301"}, "tag": {"peer-trojan-shared"},
				"remark": {"multi-master"}, "enable": {"true"},
				"settings": {settings}, "streamSettings": {`{"network":"tcp"}`}, "sniffing": {`{"enabled":false}`},
			}
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(trojanSeed.Id), strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set(wirecodec.MasterGuidHeader, masterGuid)
			out := httptest.NewRecorder()
			engine.ServeHTTP(out, req)
			if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), `"success":true`) {
				t.Fatalf("push from %s failed HTTP %d: %s", masterGuid, out.Code, out.Body.String())
			}
		}

		var writes atomic.Int32
		const multiWriteHook = "test:count_multi_master_writes"
		for _, reg := range []func(string, func(*gorm.DB)) error{
			db.Callback().Create().Before("gorm:create").Register,
			db.Callback().Update().Before("gorm:update").Register,
			db.Callback().Delete().Before("gorm:delete").Register,
		} {
			if err := reg(multiWriteHook, func(tx *gorm.DB) {
				if tx.Statement != nil {
					switch tx.Statement.Table {
					case "inbounds", "clients", "client_inbounds", "client_traffics":
						writes.Add(1)
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
		}
		defer func() {
			_ = db.Callback().Create().Remove(multiWriteHook)
			_ = db.Callback().Update().Remove(multiWriteHook)
			_ = db.Callback().Delete().Remove(multiWriteHook)
		}()

		sendAs(masterA, clientPayload)
		clientSvc := &service.ClientService{}
		recA, err := clientSvc.GetRecordByEmail(db, email)
		if err != nil {
			t.Fatalf("GetRecordByEmail after masterA: %v", err)
		}
		if recA.ReplicaOwnerGuid != masterA || recA.ReplicaProvenance != model.ClientReplicaProvenanceMaster {
			t.Fatalf("provenance after masterA = (%q, %q), want (%q, %q)", recA.ReplicaOwnerGuid, recA.ReplicaProvenance, masterA, model.ClientReplicaProvenanceMaster)
		}
		origIdentity := recA.ClientDeleteIdentity()

		writes.Store(0)
		sendAs("  "+masterA+"  ", clientPayload)
		if got := writes.Load(); got != 0 {
			t.Fatalf("retry by same master executed %d DB writes, want 0", got)
		}

		sendAs(masterB, clientPayload)
		recB, err := clientSvc.GetRecordByEmail(db, email)
		if err != nil {
			t.Fatalf("GetRecordByEmail after masterB: %v", err)
		}
		if recB.ReplicaOwnerGuid != "" || recB.ReplicaProvenance != model.ClientReplicaProvenanceShared {
			t.Fatalf("provenance after masterB = (%q, %q), want ('', %q)", recB.ReplicaOwnerGuid, recB.ReplicaProvenance, model.ClientReplicaProvenanceShared)
		}

		writes.Store(0)
		sendAs(masterB, clientPayload)
		if got := writes.Load(); got != 0 {
			t.Fatalf("retry by masterB executed %d DB writes, want 0", got)
		}

		sendAs(masterA, emptyPayload)
		if _, err := clientSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
			Email: email, Identity: origIdentity, MasterGuid: masterA,
		}); !errors.Is(err, runtime.ReplicaConflictNotOwned) {
			t.Fatalf("RetireManagedReplica on shared client err = %v, want ReplicaConflictNotOwned", err)
		}
		if _, err := clientSvc.GetRecordByEmail(db, email); err != nil {
			t.Fatalf("shared client row was deleted despite second master touch: %v", err)
		}
	})

	t.Run("null_reset_max_in_client_traffics_invalidates_receipt_and_renews_client", func(t *testing.T) {
		const email = "null-reset-max@node.test"
		past := time.Now().Add(-48 * time.Hour).UnixMilli()
		renewSeed := &model.Inbound{
			UserId: 1, Protocol: model.VLESS, Port: 48302, Tag: "peer-null-reset-max",
			Remark: "null-reset-max", Enable: true,
			Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp"}`, Sniffing: `{"enabled":false}`,
		}
		if _, _, err := (&service.InboundService{FromNodeSync: true}).AddInbound(renewSeed); err != nil {
			t.Fatalf("seed renew inbound: %v", err)
		}

		pushSettings := `{"clients":[{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000601","email":"` + email + `","enable":true,"expiryTime":` + strconv.FormatInt(past, 10) + `,"reset":30,"resetMax":0,"created_at":1700000000000,"updated_at":1700000000000}],"decryption":"none"}`
		pushForm := url.Values{
			"protocol": {"vless"}, "port": {"48302"}, "tag": {"peer-null-reset-max"},
			"remark": {"null-reset-max"}, "enable": {"true"},
			"settings": {pushSettings}, "streamSettings": {`{"network":"tcp"}`}, "sniffing": {`{"enabled":false}`},
		}
		sendPush := func() {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(renewSeed.Id), strings.NewReader(pushForm.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+token)
			out := httptest.NewRecorder()
			engine.ServeHTTP(out, req)
			if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), `"success":true`) {
				t.Fatalf("push HTTP %d: %s", out.Code, out.Body.String())
			}
		}

		sendPush()
		if err := db.Exec("UPDATE client_traffics SET reset_max = NULL WHERE email = ?", email).Error; err != nil {
			t.Fatalf("set reset_max NULL: %v", err)
		}

		sendPush()
		var storedLimit struct {
			ResetMax *int `gorm:"column:reset_max"`
		}
		if err := db.Raw("SELECT reset_max FROM client_traffics WHERE email = ?", email).Scan(&storedLimit).Error; err != nil {
			t.Fatalf("read reset_max: %v", err)
		}
		if storedLimit.ResetMax == nil || *storedLimit.ResetMax != 0 {
			t.Fatalf("replay left reset_max = %v, want non-null 0", storedLimit.ResetMax)
		}

		var renewedBefore int64
		if err := db.Model(&xray.ClientTraffic{}).Where("reset_count > 0").Count(&renewedBefore).Error; err != nil {
			t.Fatal(err)
		}
		if _, _, err := (&service.InboundService{}).AddTraffic(nil, nil); err != nil {
			t.Fatalf("AddTraffic renewal tick: %v", err)
		}
		var renewedAfter int64
		if err := db.Model(&xray.ClientTraffic{}).Where("reset_count > 0").Count(&renewedAfter).Error; err != nil {
			t.Fatal(err)
		}
		if renewedAfter-renewedBefore != 1 {
			t.Fatalf("renewed client count delta = %d, want 1", renewedAfter-renewedBefore)
		}
		var ct xray.ClientTraffic
		if err := db.Where("email = ?", email).First(&ct).Error; err != nil {
			t.Fatal(err)
		}
		if ct.ResetCount != 1 || ct.ExpiryTime <= time.Now().UnixMilli() {
			t.Fatalf("renewed traffic row = (resetCount=%d, expiryTime=%d), want (1, future)", ct.ResetCount, ct.ExpiryTime)
		}
	})
}
