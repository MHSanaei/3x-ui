package controller

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type stageTestFixture struct {
	engine   *gin.Engine
	api      *APIController
	manager  *service.InboundStageManager
	basePath string
}

func newStageTestFixture(t *testing.T) *stageTestFixture {
	t.Helper()
	return newStageTestFixtureAt(t, "", true)
}

func newStageTestFixtureAt(t *testing.T, basePath string, enabled bool) *stageTestFixture {
	t.Helper()
	cleanupPG, err := testpg.IsolatePackage("inbound_stage")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanupPG)

	t.Cleanup(service.IsolateXrayLifecycleForTest())
	prevRT := runtime.GetManager()
	runtime.SetManager(nil)
	t.Cleanup(func() { runtime.SetManager(prevRT) })

	gin.SetMode(gin.TestMode)
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	if enabled {
		if err := database.GetDB().Create(&model.Setting{Key: "nodeStagedInboundEnable", Value: "true"}).Error; err != nil {
			t.Fatal(err)
		}
	}

	mgr := service.DefaultInboundStageManager()
	mgr.AbortAll()
	origLimits := mgr.Limits()
	t.Cleanup(func() {
		mgr.AbortAll()
		mgr.SetClockForTest(nil)
		mgr.SetLimitsForTest(origLimits)
	})

	engine := gin.New()
	engine.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("stage-test-secret"))))
	api := &APIController{}
	api.registerInboundStageRoutes(engine.Group(basePath))
	apiGroup := engine.Group("/panel/api", api.checkAPIAuth, api.enforceTokenScope)
	api.inboundController = NewInboundController(apiGroup.Group("/inbounds"))
	engine.GET("/test-login", func(c *gin.Context) {
		u, err := api.userService.GetFirstUser()
		if err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		_ = session.SetLoginUser(c, u)
		c.Status(http.StatusOK)
	})

	db := database.GetDB()
	for _, tok := range []struct{ secret, scope string }{
		{"sync-a", model.ApiScopeNodeSync},
		{"sync-b", model.ApiScopeNodeSync},
		{"node-admin-tok", model.ApiScopeNodeAdmin},
		{"admin-tok", model.ApiScopeAdmin},
		{"monitor-tok", model.ApiScopeMonitor},
	} {
		if err := db.Create(&model.ApiToken{
			Name: tok.secret, Token: crypto.HashTokenSHA256(tok.secret), Enabled: true, Scope: tok.scope,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	return &stageTestFixture{engine: engine, api: api, manager: mgr, basePath: basePath}
}

func (f *stageTestFixture) postStage(t *testing.T, path, token, masterGuid string, msg proto.Message, opts ...func(*http.Request)) (*httptest.ResponseRecorder, *nodepb.Envelope) {
	t.Helper()
	raw, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	body := raw
	compressed := false
	if len(raw) >= 1024 {
		comp := wirecodec.Compress(raw)
		if len(comp) < len(raw) {
			body = comp
			compressed = true
		}
	}
	req := httptest.NewRequest(http.MethodPost, f.basePath+inboundStageRouteBase+path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", wirecodec.MediaTypeProtobuf)
	req.Header.Set("Accept", wirecodec.MediaTypeProtobuf)
	req.Header.Set(wirecodec.HashHeader, wirecodec.Sha256Hex(raw))
	if compressed {
		req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
	}
	if masterGuid != "" {
		req.Header.Set(wirecodec.MasterGuidHeader, masterGuid)
	}
	for _, fn := range opts {
		fn(req)
	}
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	var env *nodepb.Envelope
	if wirecodec.IsProtobufMediaType(w.Header().Get("Content-Type")) && w.Body.Len() > 0 {
		decoded, derr := nodepb.UnmarshalEnvelopeBounded(w.Body.Bytes(), nodepb.DefaultEnvelopeLimits)
		if derr == nil {
			env = decoded
		}
	}
	return w, env
}

func sampleStageInbound(tag string, port int, clientCount int) *model.Inbound {
	clients := make([]map[string]any, clientCount)
	for i := range clientCount {
		clients[i] = map[string]any{
			"id":         fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
			"email":      fmt.Sprintf("user-%04d@stage.test", i+1),
			"enable":     i%7 != 0,
			"flow":       "xtls-rprx-vision",
			"totalGB":    int64(53_687_091_200),
			"expiryTime": int64(1_893_456_000_000),
			"subId":      fmt.Sprintf("sub-%04d", i+1),
			"tgId":       int64(9_007_199_254_740_000) + int64(i),
			"customMeta": fmt.Sprintf("opaque-%04d", i),
		}
	}
	rawSettings, _ := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
	return &model.Inbound{
		Tag:            tag,
		Remark:         "Staged " + tag,
		Enable:         false, // Disabled keeps controller unit tests independent of live Xray core.
		Port:           port,
		Protocol:       model.VLESS,
		Listen:         "127.0.0.1",
		Settings:       string(rawSettings),
		StreamSettings: `{"network":"tcp","security":"none"}`,
		Sniffing:       `{"enabled":true}`,
	}
}

func marshalStagePush(t *testing.T, ib *model.Inbound) ([]byte, string) {
	t.Helper()
	raw, err := proto.Marshal(runtime.InboundConfigPushToProto(ib, 0))
	if err != nil {
		t.Fatal(err)
	}
	return raw, wirecodec.Sha256Hex(raw)
}

func TestInboundStageAuthScopeAndCredentialBinding(t *testing.T) {
	fx := newStageTestFixture(t)
	ib := sampleStageInbound("auth-vless", 21001, 4)
	raw, sum := marshalStagePush(t, ib)
	beginReq := &nodepb.InboundStageBeginRequest{
		Operation:       nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD,
		TargetTag:       ib.Tag,
		CodecVersion:    wirecodec.StageCodecVersion,
		TotalBytes:      int64(len(raw)),
		ChunkSize:       512,
		ChunkCount:      int32((len(raw) + 511) / 512),
		PayloadSha256:   sum,
		MembershipCount: 4,
	}

	// Monitor scope, non-protobuf, admin without MasterPushHeader, and browser cookie session must fail.
	if w, _ := fx.postStage(t, "/begin", "monitor-tok", "m1", beginReq); w.Code != http.StatusForbidden {
		t.Fatalf("monitor status = %d, want 403", w.Code)
	}
	if w, _ := fx.postStage(t, "/begin", "admin-tok", "m1", beginReq); w.Code != http.StatusForbidden {
		t.Fatalf("admin without MasterPushHeader status = %d, want 403", w.Code)
	}
	if w, _ := fx.postStage(t, "/begin", "sync-a", "m1", beginReq, func(r *http.Request) {
		r.Header.Set("Content-Type", "application/json")
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("non-protobuf status = %d, want 400", w.Code)
	}

	// Browser cookie session must never access stage routes.
	ts := httptest.NewServer(fx.engine)
	defer ts.Close()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	if resp, err := client.Get(ts.URL + "/test-login"); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("test-login failed: err=%v resp=%v", err, resp)
	}
	bodyBytes, _ := proto.Marshal(beginReq)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+inboundStageRouteBase+"/begin", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", wirecodec.MediaTypeProtobuf)
	req.Header.Set(wirecodec.MasterPushHeader, "1")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("browser session status = %d, want 403", resp.StatusCode)
	}

	// Admin token WITH MasterPushHeader is allowed.
	w, env := fx.postStage(t, "/begin", "admin-tok", "m1", beginReq, func(r *http.Request) {
		r.Header.Set(wirecodec.MasterPushHeader, "1")
	})
	if w.Code != http.StatusOK || env == nil || !env.Success || env.GetInboundStageBegin().GetHandle() == "" {
		t.Fatalf("admin+MasterPush begin failed: status=%d env=%+v", w.Code, env)
	}
	handle := env.GetInboundStageBegin().Handle

	// Stolen handle with a different token or different masterGuid must return 403.
	chunk0 := raw[:min(512, len(raw))]
	chunkReq := &nodepb.InboundStageChunkRequest{
		Handle: handle, Index: 0, Offset: 0, ChunkSha256: wirecodec.Sha256Hex(chunk0), Data: chunk0,
	}
	if w, _ := fx.postStage(t, "/chunk", "sync-b", "m1", chunkReq); w.Code != http.StatusForbidden {
		t.Fatalf("stolen handle (different token) status = %d, want 403", w.Code)
	}
	if w, _ := fx.postStage(t, "/chunk", "admin-tok", "other-master", chunkReq, func(r *http.Request) {
		r.Header.Set(wirecodec.MasterPushHeader, "1")
	}); w.Code != http.StatusForbidden {
		t.Fatalf("stolen handle (different masterGuid) status = %d, want 403", w.Code)
	}
	if w, _ := fx.postStage(t, "/abort", "sync-b", "m1", &nodepb.InboundStageAbortRequest{Handle: handle}); w.Code != http.StatusForbidden {
		t.Fatalf("stolen handle abort status = %d, want 403", w.Code)
	}

	// Revoking token mid-stage rejects subsequent chunk with 401.
	if err := database.GetDB().Model(&model.ApiToken{}).Where("name = ?", "admin-tok").Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	if w, _ := fx.postStage(t, "/chunk", "admin-tok", "m1", chunkReq, func(r *http.Request) {
		r.Header.Set(wirecodec.MasterPushHeader, "1")
	}); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token chunk status = %d, want 401", w.Code)
	}

	// Verified mTLS binds to leaf SPKI; a different leaf SPKI cannot hijack the handle.
	fx.manager.AbortAll()
	certA := &x509.Certificate{RawSubjectPublicKeyInfo: []byte("spki-leaf-alpha")}
	certB := &x509.Certificate{RawSubjectPublicKeyInfo: []byte("spki-leaf-beta")}
	w, env = fx.postStage(t, "/begin", "", "mtls-m1", beginReq, func(r *http.Request) {
		r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{certA}}}
	})
	if w.Code != http.StatusOK || env == nil || !env.Success {
		t.Fatalf("mTLS begin failed: status=%d env=%+v", w.Code, env)
	}
	mtlsHandle := env.GetInboundStageBegin().Handle
	chunkReq.Handle = mtlsHandle
	if w, _ := fx.postStage(t, "/chunk", "", "mtls-m1", chunkReq, func(r *http.Request) {
		r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{certB}}}
	}); w.Code != http.StatusForbidden {
		t.Fatalf("mTLS cross-cert hijack status = %d, want 403", w.Code)
	}
}

func TestInboundStageFaultInjectionBaselineAndAccountingParity(t *testing.T) {
	fx := newStageTestFixture(t)
	ib := sampleStageInbound("staged-edge", 21010, 6)
	raw, sum := marshalStagePush(t, ib)
	chunkSize := 400
	chunkCount := (len(raw) + chunkSize - 1) / chunkSize

	beginReq := &nodepb.InboundStageBeginRequest{
		Operation:       nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD,
		TargetTag:       ib.Tag,
		CodecVersion:    wirecodec.StageCodecVersion,
		TotalBytes:      int64(len(raw)),
		ChunkSize:       int32(chunkSize),
		ChunkCount:      int32(chunkCount),
		PayloadSha256:   sum,
		MembershipCount: 6,
	}

	// Overflow / over-limit manifests fail before spooling.
	badCount := proto.Clone(beginReq).(*nodepb.InboundStageBeginRequest)
	badCount.ChunkCount = wirecodec.StageMaxChunks + 1
	if w, env := fx.postStage(t, "/begin", "sync-a", "m1", badCount); w.Code != http.StatusRequestEntityTooLarge || env.GetCode() != wirecodec.StageTooLargeCode {
		t.Fatalf("over-chunk-count = (%d, %+v), want 413 STAGE_TOO_LARGE", w.Code, env)
	}
	badMembers := proto.Clone(beginReq).(*nodepb.InboundStageBeginRequest)
	badMembers.MembershipCount = wirecodec.StageMaxMemberships + 1
	if w, env := fx.postStage(t, "/begin", "sync-a", "m1", badMembers); w.Code != http.StatusRequestEntityTooLarge || env.GetCode() != wirecodec.StageTooLargeCode {
		t.Fatalf("over-memberships = (%d, %+v), want 413 STAGE_TOO_LARGE", w.Code, env)
	}

	// Begin + idempotent retry returns identical handle; conflicting sender gets 429 STAGE_BUSY.
	w, env := fx.postStage(t, "/begin", "sync-a", "m1", beginReq)
	if w.Code != http.StatusOK || !env.GetSuccess() {
		t.Fatalf("begin failed: %d %+v", w.Code, env)
	}
	handle := env.GetInboundStageBegin().Handle
	w2, env2 := fx.postStage(t, "/begin", "sync-a", "m1", beginReq)
	if w2.Code != http.StatusOK || env2.GetInboundStageBegin().GetHandle() != handle {
		t.Fatalf("idempotent begin mismatch: %d %+v", w2.Code, env2)
	}
	if wBusy, envBusy := fx.postStage(t, "/begin", "sync-b", "m2", beginReq); wBusy.Code != http.StatusTooManyRequests || envBusy.GetCode() != wirecodec.StageBusyCode {
		t.Fatalf("conflicting target stage = (%d, %+v), want 429 STAGE_BUSY", wBusy.Code, envBusy)
	}

	// Verify private spool permissions (0700 dir, 0600 file).
	spoolDir := fx.manager.SpoolDir()
	if info, err := os.Stat(spoolDir); err != nil || (goruntime.GOOS != "windows" && info.Mode().Perm() != 0o700) {
		t.Fatalf("spool dir perm = %v err=%v, want 0700", info, err)
	}
	spoolFile := filepath.Join(spoolDir, "stage-"+handle+".bin")
	if info, err := os.Stat(spoolFile); err != nil || (goruntime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("spool file perm = %v err=%v, want 0600", info, err)
	}

	// Fault injection: out-of-order, corrupt hash, premature commit, duplicate identical vs conflicting chunk.
	if chunkCount >= 2 {
		c1 := raw[chunkSize:min(2*chunkSize, len(raw))]
		if w, env := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
			Handle: handle, Index: 1, Offset: int64(chunkSize), ChunkSha256: wirecodec.Sha256Hex(c1), Data: c1,
		}); w.Code != http.StatusBadRequest || env.GetCode() != wirecodec.StageIntegrityFailedCode {
			t.Fatalf("out-of-order chunk = (%d, %+v), want 400 STAGE_INTEGRITY_FAILED", w.Code, env)
		}
	}
	c0 := raw[:min(chunkSize, len(raw))]
	if w, env := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
		Handle: handle, Index: 0, Offset: 0, ChunkSha256: strings.Repeat("0", 64), Data: c0,
	}); w.Code != http.StatusBadRequest || env.GetCode() != wirecodec.StageIntegrityFailedCode {
		t.Fatalf("corrupt chunk hash = (%d, %+v), want 400 STAGE_INTEGRITY_FAILED", w.Code, env)
	}
	if w, env := fx.postStage(t, "/commit", "sync-a", "m1", &nodepb.InboundStageCommitRequest{
		Handle: handle, PayloadSha256: sum, TotalBytes: int64(len(raw)),
	}); w.Code != http.StatusBadRequest || env.GetCode() != wirecodec.StageIntegrityFailedCode {
		t.Fatalf("incomplete commit = (%d, %+v), want 400 STAGE_INTEGRITY_FAILED", w.Code, env)
	}

	// Upload chunk 0, replay identical duplicate (idempotent), then reject conflicting duplicate.
	if w, env := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
		Handle: handle, Index: 0, Offset: 0, ChunkSha256: wirecodec.Sha256Hex(c0), Data: c0,
	}); w.Code != http.StatusOK || env.GetInboundStageChunk().GetNextChunkIndex() != 1 {
		t.Fatalf("chunk 0 failed: %d %+v", w.Code, env)
	}
	if w, env := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
		Handle: handle, Index: 0, Offset: 0, ChunkSha256: wirecodec.Sha256Hex(c0), Data: c0,
	}); w.Code != http.StatusOK || env.GetInboundStageChunk().GetNextChunkIndex() != 1 {
		t.Fatalf("idempotent duplicate chunk 0 failed: %d %+v", w.Code, env)
	}
	corruptDup := append([]byte(nil), c0...)
	corruptDup[0] ^= 0xff
	if w, env := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
		Handle: handle, Index: 0, Offset: 0, ChunkSha256: wirecodec.Sha256Hex(corruptDup), Data: corruptDup,
	}); w.Code != http.StatusBadRequest || env.GetCode() != wirecodec.StageIntegrityFailedCode {
		t.Fatalf("conflicting duplicate chunk = (%d, %+v), want 400 STAGE_INTEGRITY_FAILED", w.Code, env)
	}

	// Upload remaining chunks and commit; verify zero partial DB rows existed before commit.
	var preCount int64
	_ = database.GetDB().Model(&model.Inbound{}).Count(&preCount)
	if preCount != 0 {
		t.Fatalf("partial inbound appeared before commit: count=%d", preCount)
	}
	for idx := 1; idx < chunkCount; idx++ {
		off := idx * chunkSize
		end := min(off+chunkSize, len(raw))
		part := raw[off:end]
		w, env := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
			Handle: handle, Index: int32(idx), Offset: int64(off), ChunkSha256: wirecodec.Sha256Hex(part), Data: part,
		})
		if w.Code != http.StatusOK || env.GetInboundStageChunk().GetNextChunkIndex() != int32(idx+1) {
			t.Fatalf("chunk %d failed: %d %+v", idx, w.Code, env)
		}
	}
	w, env = fx.postStage(t, "/commit", "sync-a", "m1", &nodepb.InboundStageCommitRequest{
		Handle: handle, PayloadSha256: sum, TotalBytes: int64(len(raw)),
	})
	if w.Code != http.StatusOK || !env.GetSuccess() || !env.GetInboundStageCommit().GetCommitted() {
		t.Fatalf("commit ADD failed: %d %+v", w.Code, env)
	}
	commitResp := env.GetInboundStageCommit()
	if commitResp.InboundId <= 0 || commitResp.Tag != ib.Tag || commitResp.PayloadSha256 != sum ||
		commitResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		t.Fatalf("unexpected commit response: %+v", commitResp)
	}
	if _, err := os.Stat(spoolFile); !os.IsNotExist(err) {
		t.Fatalf("spool file leaked after commit: err=%v", err)
	}
	if active, reserved := fx.manager.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("stage slots leaked after commit: active=%d reserved=%d", active, reserved)
	}

	// Lost commit reply: replaying exact same Commit handle returns verified receipt while DB unchanged.
	wReplay, envReplay := fx.postStage(t, "/commit", "sync-a", "m1", &nodepb.InboundStageCommitRequest{
		Handle: handle, PayloadSha256: sum, TotalBytes: int64(len(raw)),
	})
	if wReplay.Code != http.StatusOK || envReplay.GetInboundStageCommit().GetInboundId() != commitResp.InboundId {
		t.Fatalf("lost-reply receipt replay failed: %d %+v", wReplay.Code, envReplay)
	}

	// Seed nonzero traffic counters and stage an UPDATE: monotonic Up/Down increments during staging MUST NOT fail commit,
	// and existing counters MUST be preserved!
	db := database.GetDB()
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "user-0001@stage.test").Updates(map[string]any{"up": 1111, "down": 2222}).Error; err != nil {
		t.Fatal(err)
	}
	updatedIb := sampleStageInbound(ib.Tag, 21010, 7)
	updatedIb.Remark = "Updated Staged Remark"
	uRaw, uSum := marshalStagePush(t, updatedIb)
	uChunks := (len(uRaw) + chunkSize - 1) / chunkSize
	w, env = fx.postStage(t, "/begin", "sync-a", "m1", &nodepb.InboundStageBeginRequest{
		Operation:       nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE,
		TargetId:        commitResp.InboundId,
		TargetTag:       ib.Tag,
		CodecVersion:    wirecodec.StageCodecVersion,
		TotalBytes:      int64(len(uRaw)),
		ChunkSize:       int32(chunkSize),
		ChunkCount:      int32(uChunks),
		PayloadSha256:   uSum,
		MembershipCount: 7,
	})
	if w.Code != http.StatusOK || !env.GetSuccess() {
		t.Fatalf("begin UPDATE failed: %d %+v", w.Code, env)
	}
	uHandle := env.GetInboundStageBegin().Handle
	for idx := range uChunks {
		off := idx * chunkSize
		end := min(off+chunkSize, len(uRaw))
		part := uRaw[off:end]
		if w, _ := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
			Handle: uHandle, Index: int32(idx), Offset: int64(off), ChunkSha256: wirecodec.Sha256Hex(part), Data: part,
		}); w.Code != http.StatusOK {
			t.Fatalf("update chunk %d failed: %d", idx, w.Code)
		}
	}
	// Simulate concurrent monotonic traffic counter increment while staging.
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "user-0001@stage.test").Updates(map[string]any{"up": 5555, "down": 9999}).Error; err != nil {
		t.Fatal(err)
	}
	w, env = fx.postStage(t, "/commit", "sync-a", "m1", &nodepb.InboundStageCommitRequest{
		Handle: uHandle, PayloadSha256: uSum, TotalBytes: int64(len(uRaw)),
	})
	if w.Code != http.StatusOK || !env.GetInboundStageCommit().GetCommitted() {
		t.Fatalf("commit UPDATE after traffic increment failed: %d %+v", w.Code, env)
	}
	var ct xray.ClientTraffic
	if err := db.Where("email = ?", "user-0001@stage.test").Take(&ct).Error; err != nil || ct.Up != 5555 || ct.Down != 9999 {
		t.Fatalf("existing traffic counters not preserved: up=%d down=%d err=%v", ct.Up, ct.Down, err)
	}

	// Concurrent client lifecycle mutation (e.g. client total/enable changed) while staging MUST fail commit with 409 STAGE_STALE!
	staleIb := sampleStageInbound(ib.Tag, 21010, 8)
	sRaw, sSum := marshalStagePush(t, staleIb)
	sChunks := (len(sRaw) + chunkSize - 1) / chunkSize
	w, env = fx.postStage(t, "/begin", "sync-a", "m1", &nodepb.InboundStageBeginRequest{
		Operation:       nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE,
		TargetId:        commitResp.InboundId,
		TargetTag:       ib.Tag,
		CodecVersion:    wirecodec.StageCodecVersion,
		TotalBytes:      int64(len(sRaw)),
		ChunkSize:       int32(chunkSize),
		ChunkCount:      int32(sChunks),
		PayloadSha256:   sSum,
		MembershipCount: 8,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("begin stale-baseline UPDATE failed: %d", w.Code)
	}
	sHandle := env.GetInboundStageBegin().Handle
	for idx := range sChunks {
		off := idx * chunkSize
		end := min(off+chunkSize, len(sRaw))
		part := sRaw[off:end]
		if w, _ := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
			Handle: sHandle, Index: int32(idx), Offset: int64(off), ChunkSha256: wirecodec.Sha256Hex(part), Data: part,
		}); w.Code != http.StatusOK {
			t.Fatalf("stale-baseline chunk %d failed: %d", idx, w.Code)
		}
	}
	// Mutate a client's quota/enable concurrently before commit.
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "user-0001@stage.test").Update("total", 123456).Error; err != nil {
		t.Fatal(err)
	}
	w, env = fx.postStage(t, "/commit", "sync-a", "m1", &nodepb.InboundStageCommitRequest{
		Handle: sHandle, PayloadSha256: sSum, TotalBytes: int64(len(sRaw)),
	})
	if w.Code != http.StatusConflict || env.GetCode() != wirecodec.StageStaleCode {
		t.Fatalf("concurrent client mutation commit = (%d, %+v), want 409 STAGE_STALE", w.Code, env)
	}
	// Verify previous 7-client revision remained completely intact.
	var stored model.Inbound
	if err := db.First(&stored, commitResp.InboundId).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Remark != "Updated Staged Remark" {
		t.Fatalf("stale commit overwrote previous inbound remark: %q", stored.Remark)
	}
}

func TestInboundStageExpiryRestoreAndSpoolBudget(t *testing.T) {
	fx := newStageTestFixture(t)
	now := time.Unix(1_700_000_000, 0)
	fx.manager.SetClockForTest(func() time.Time { return now })

	ib := sampleStageInbound("ttl-edge", 21020, 3)
	raw, sum := marshalStagePush(t, ib)
	limits := fx.manager.Limits()
	limits.MaxSpoolBytes = int64(len(raw)) + 10
	fx.manager.SetLimitsForTest(limits)

	beginA := &nodepb.InboundStageBeginRequest{
		Operation:       nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD,
		TargetTag:       "ttl-edge",
		CodecVersion:    wirecodec.StageCodecVersion,
		TotalBytes:      int64(len(raw)),
		ChunkSize:       int32(len(raw)),
		ChunkCount:      1,
		PayloadSha256:   sum,
		MembershipCount: 3,
	}
	w, env := fx.postStage(t, "/begin", "sync-a", "m1", beginA)
	if w.Code != http.StatusOK || !env.GetSuccess() {
		t.Fatalf("begin A failed: %d %+v", w.Code, env)
	}
	handleA := env.GetInboundStageBegin().Handle

	// Second sender exceeds MaxSpoolBytes reservation -> 429 STAGE_BUSY.
	beginB := proto.Clone(beginA).(*nodepb.InboundStageBeginRequest)
	beginB.TargetTag = "ttl-edge-2"
	if wB, envB := fx.postStage(t, "/begin", "sync-b", "m2", beginB); wB.Code != http.StatusTooManyRequests || envB.GetCode() != wirecodec.StageBusyCode {
		t.Fatalf("spool budget exhaustion = (%d, %+v), want 429 STAGE_BUSY", wB.Code, envB)
	}

	// Advance clock past TTL -> handleA expires, spool file is deleted, and budget frees for sync-b!
	now = now.Add(limits.TTL + time.Second)
	if wExp, envExp := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
		Handle: handleA, Index: 0, Offset: 0, ChunkSha256: sum, Data: raw,
	}); wExp.Code != http.StatusConflict || envExp.GetCode() != wirecodec.StageStaleCode {
		t.Fatalf("expired handle chunk = (%d, %+v), want 409 STAGE_STALE", wExp.Code, envExp)
	}
	if active, reserved := fx.manager.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("expired stage leaked slots: active=%d reserved=%d", active, reserved)
	}

	// DB restore hook aborts active stages immediately and unlinks spool files.
	w, env = fx.postStage(t, "/begin", "sync-b", "m2", beginB)
	if w.Code != http.StatusOK || !env.GetSuccess() {
		t.Fatalf("begin B after expiry failed: %d %+v", w.Code, env)
	}
	handleB := env.GetInboundStageBegin().Handle
	spoolB := filepath.Join(fx.manager.SpoolDir(), "stage-"+handleB+".bin")
	service.AbortAllInboundStages()
	if _, err := os.Stat(spoolB); !os.IsNotExist(err) {
		t.Fatalf("spool file survived restore abort: err=%v", err)
	}
	if wRest, envRest := fx.postStage(t, "/chunk", "sync-b", "m2", &nodepb.InboundStageChunkRequest{
		Handle: handleB, Index: 0, Offset: 0, ChunkSha256: sum, Data: raw,
	}); wRest.Code != http.StatusConflict || envRest.GetCode() != wirecodec.StageStaleCode {
		t.Fatalf("post-restore chunk = (%d, %+v), want 409 STAGE_STALE", wRest.Code, envRest)
	}
}

func stageManifest(t *testing.T, ib *model.Inbound) ([]byte, string, int, int) {
	t.Helper()
	raw, sum := marshalStagePush(t, ib)
	chunkSize := min(256, len(raw))
	count, err := wirecodec.CountInboundSettingsMemberships(ib.Settings, wirecodec.StageMaxMemberships)
	if err != nil {
		t.Fatalf("count memberships: %v", err)
	}
	return raw, sum, chunkSize, count
}

func TestInboundStageCommitRejectsUnderstatedMembershipManifest(t *testing.T) {
	cases := []struct {
		name            string
		maxMembers      int
		maxMeta         int
		maxTokens       int
		maxClientTokens int
		manifest        int32
		mutate          func(seed, updated *model.Inbound)
		wantStatus      int
		wantCode        string
	}{
		{
			name:       "canonical clients understated manifest",
			maxMembers: 10,
			manifest:   1,
			wantStatus: http.StatusBadRequest,
			wantCode:   wirecodec.StageIntegrityFailedCode,
		},
		{
			name:       "canonical clients over receiver bound",
			maxMembers: 2,
			manifest:   2,
			wantStatus: http.StatusRequestEntityTooLarge,
			wantCode:   wirecodec.StageTooLargeCode,
		},
		{
			name:       "case variant CLIENTS rejected",
			maxMembers: 10,
			manifest:   0,
			mutate: func(_, updated *model.Inbound) {
				updated.Settings = strings.Replace(updated.Settings, `"clients"`, `"CLIENTS"`, 1)
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   wirecodec.StageInvalidRequestCode,
		},
		{
			name:       "users alias rejected",
			maxMembers: 10,
			manifest:   0,
			mutate: func(_, updated *model.Inbound) {
				updated.Settings = strings.Replace(updated.Settings, `"clients"`, `"users"`, 1)
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   wirecodec.StageInvalidRequestCode,
		},
		{
			name:       "null clients rejected",
			maxMembers: 10,
			manifest:   0,
			mutate: func(_, updated *model.Inbound) {
				updated.Settings = `{"clients":null,"decryption":"none"}`
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   wirecodec.StageInvalidRequestCode,
		},
		{
			name:       "duplicate case variants rejected",
			maxMembers: 10,
			manifest:   2,
			mutate: func(seed, updated *model.Inbound) {
				var seedObj, updatedObj map[string]any
				_ = json.Unmarshal([]byte(seed.Settings), &seedObj)
				_ = json.Unmarshal([]byte(updated.Settings), &updatedObj)
				three, _ := updatedObj["clients"].([]any)
				seedObj["CLIENTS"] = three[len(three)-1:]
				raw, _ := json.Marshal(seedObj)
				updated.Settings = string(raw)
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   wirecodec.StageInvalidRequestCode,
		},
		{
			name:       "non-roster metadata bytes over receiver bound",
			maxMembers: 10,
			maxMeta:    128,
			manifest:   3,
			mutate: func(_, updated *model.Inbound) {
				updated.StreamSettings = `{"network":"tcp","security":"none","pad":"` + strings.Repeat("p", 256) + `"}`
			},
			wantStatus: http.StatusRequestEntityTooLarge,
			wantCode:   wirecodec.StageTooLargeCode,
		},
		{
			name:       "non-roster metadata tokens over receiver bound",
			maxMembers: 10,
			maxTokens:  24,
			manifest:   3,
			mutate: func(_, updated *model.Inbound) {
				updated.Sniffing = `{"enabled":false,"destOverride":[` + strings.Repeat(`"a",`, 30) + `"b"]}`
			},
			wantStatus: http.StatusRequestEntityTooLarge,
			wantCode:   wirecodec.StageTooLargeCode,
		},
		{
			name:       "case variant client Flow rejected",
			maxMembers: 10,
			manifest:   1,
			mutate: func(_, updated *model.Inbound) {
				updated.Settings = `{"clients":[{"id":"00000000-0000-4000-8000-000000000001","email":"a@stage.test","Flow":"xtls-rprx-vision","enable":true}],"decryption":"none"}`
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   wirecodec.StageInvalidRequestCode,
		},
		{
			name:       "non-object client entry rejected",
			maxMembers: 10,
			manifest:   1,
			mutate: func(_, updated *model.Inbound) {
				updated.Settings = `{"clients":[123],"decryption":"none"}`
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   wirecodec.StageInvalidRequestCode,
		},
		{
			name:            "client token budget exceeded",
			maxMembers:      10,
			maxClientTokens: 16,
			manifest:        1,
			mutate: func(_, updated *model.Inbound) {
				updated.Settings = `{"clients":[{"id":"00000000-0000-4000-8000-000000000001","email":"a@stage.test","enable":true,"extra":[1,2,3,4,5,6,7,8,9,10,11,12]}],"decryption":"none"}`
			},
			wantStatus: http.StatusRequestEntityTooLarge,
			wantCode:   wirecodec.StageTooLargeCode,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newStageTestFixture(t)
			limits := fx.manager.Limits()
			limits.MaxMemberships = tc.maxMembers
			if tc.maxMeta > 0 {
				limits.MaxMetadataBytes = tc.maxMeta
			}
			if tc.maxTokens > 0 {
				limits.MaxNonRosterTokens = tc.maxTokens
			}
			if tc.maxClientTokens > 0 {
				limits.MaxClientTokens = tc.maxClientTokens
			}
			fx.manager.SetLimitsForTest(limits)

			seed := sampleStageInbound("member-bound", 21030, 2)
			seed.UserId = 1
			if err := database.GetDB().Create(seed).Error; err != nil {
				t.Fatal(err)
			}
			updated := sampleStageInbound(seed.Tag, seed.Port, 3)
			updated.Id = seed.Id
			if tc.mutate != nil {
				tc.mutate(seed, updated)
			}
			raw, sum := marshalStagePush(t, updated)
			chunkSize := min(256, len(raw))
			chunkCount := (len(raw) + chunkSize - 1) / chunkSize
			wb, envb := fx.postStage(t, "/begin", "sync-a", "m1", &nodepb.InboundStageBeginRequest{
				Operation: nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, TargetId: int64(seed.Id), TargetTag: seed.Tag,
				RevisionFingerprint: "fp-" + sum[:56], CodecVersion: wirecodec.StageCodecVersion,
				TotalBytes: int64(len(raw)), ChunkSize: int32(chunkSize), ChunkCount: int32(chunkCount),
				PayloadSha256: sum, MembershipCount: tc.manifest,
			})
			if wb.Code != http.StatusOK || envb == nil || !envb.GetSuccess() {
				t.Fatalf("begin failed: %d %+v", wb.Code, envb)
			}
			handle := envb.GetInboundStageBegin().GetHandle()
			for idx := range chunkCount {
				off := idx * chunkSize
				part := raw[off:min(off+chunkSize, len(raw))]
				wc, ec := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
					Handle: handle, Index: int32(idx), Offset: int64(off),
					ChunkSha256: wirecodec.Sha256Hex(part), Data: part,
				})
				if wc.Code != http.StatusOK || ec == nil || !ec.GetSuccess() {
					t.Fatalf("chunk %d failed: %d %+v", idx, wc.Code, ec)
				}
			}
			w, env := fx.postStage(t, "/commit", "sync-a", "m1", &nodepb.InboundStageCommitRequest{
				Handle: handle, PayloadSha256: sum, TotalBytes: int64(len(raw)),
			})
			if w.Code != tc.wantStatus || env == nil || env.GetCode() != tc.wantCode {
				t.Fatalf("commit = HTTP %d env=%+v, want (%d, %s)", w.Code, env, tc.wantStatus, tc.wantCode)
			}
			var stored model.Inbound
			if err := database.GetDB().First(&stored, seed.Id).Error; err != nil {
				t.Fatal(err)
			}
			if stored.Remark != seed.Remark || stored.Settings != seed.Settings {
				t.Fatalf("rejected commit altered previous revision: remark=%q settings=%q", stored.Remark, stored.Settings)
			}
			if active, reserved := fx.manager.ActiveCount(); active != 0 || reserved != 0 {
				t.Fatalf("rejected commit leaked stage slots: active=%d reserved=%d", active, reserved)
			}
			if files, _ := filepath.Glob(filepath.Join(fx.manager.SpoolDir(), "stage-*.bin")); len(files) != 0 {
				t.Fatalf("rejected commit leaked spool files: %v", files)
			}
			// The failed handle is released; replaying its commit is stale.
			if wReplay, envReplay := fx.postStage(t, "/commit", "sync-a", "m1", &nodepb.InboundStageCommitRequest{
				Handle: handle, PayloadSha256: sum, TotalBytes: int64(len(raw)),
			}); wReplay.Code != http.StatusConflict || envReplay == nil || envReplay.GetCode() != wirecodec.StageStaleCode {
				t.Fatalf("failed handle replay = HTTP %d env=%+v, want 409 STAGE_STALE", wReplay.Code, envReplay)
			}
		})
	}
}

func TestInboundStageHTTPStatusAndErrorClassification(t *testing.T) {
	fx := newStageTestFixture(t)
	ib := sampleStageInbound("status-tag", 21040, 1)
	raw, sum, chunkSize, memberships := stageManifest(t, ib)
	chunkCount := (len(raw) + chunkSize - 1) / chunkSize
	beginReq := &nodepb.InboundStageBeginRequest{
		Operation: nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, TargetTag: ib.Tag,
		RevisionFingerprint: "fp-" + sum[:56], CodecVersion: wirecodec.StageCodecVersion,
		TotalBytes: int64(len(raw)), ChunkSize: int32(chunkSize), ChunkCount: int32(chunkCount),
		PayloadSha256: sum, MembershipCount: int32(memberships),
	}
	w, env := fx.postStage(t, "/begin", "sync-a", "m1", beginReq)
	if w.Code != http.StatusOK || env == nil || !env.GetSuccess() {
		t.Fatalf("begin status-tag: HTTP %d env=%+v", w.Code, env)
	}
	handle := env.GetInboundStageBegin().GetHandle()

	// Busy: a second stage for the same sender exceeds MaxActivePerSender.
	otherReq := proto.Clone(beginReq).(*nodepb.InboundStageBeginRequest)
	otherReq.TargetTag = "status-other"
	if setup, _ := fx.postStage(t, "/begin", "sync-b", "m2", otherReq); setup.Code != http.StatusOK {
		t.Fatalf("second sender setup begin failed: %d", setup.Code)
	}
	wBusy, envBusy := fx.postStage(t, "/begin", "sync-a", "m1", otherReq)
	if wBusy.Code != http.StatusTooManyRequests || envBusy == nil || envBusy.GetCode() != wirecodec.StageBusyCode ||
		envBusy.GetMsg() != "receiver staging capacity is busy" {
		t.Fatalf("busy = HTTP %d env=%+v, want 429 STAGE_BUSY with known message", wBusy.Code, envBusy)
	}

	// Stale handle.
	if wStale, envStale := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
		Handle: strings.Repeat("0", 32), Index: 0, Offset: 0, ChunkSha256: sum, Data: raw[:1],
	}); wStale.Code != http.StatusConflict || envStale == nil || envStale.GetCode() != wirecodec.StageStaleCode {
		t.Fatalf("stale = HTTP %d env=%+v, want 409 STAGE_STALE", wStale.Code, envStale)
	}

	// Integrity failure for the valid handle.
	if wInt, envInt := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
		Handle: handle, Index: 0, Offset: 0, ChunkSha256: wirecodec.Sha256Hex([]byte("bad")), Data: raw[:min(chunkSize, len(raw))],
	}); wInt.Code != http.StatusBadRequest || envInt == nil || envInt.GetCode() != wirecodec.StageIntegrityFailedCode {
		t.Fatalf("integrity = HTTP %d env=%+v, want 400 STAGE_INTEGRITY_FAILED", wInt.Code, envInt)
	}

	// Invalid request.
	if wInv, envInv := fx.postStage(t, "/abort", "sync-a", "m1", &nodepb.InboundStageAbortRequest{Handle: "invalid"}); wInv.Code != http.StatusBadRequest || envInv == nil || envInv.GetCode() != wirecodec.StageInvalidRequestCode {
		t.Fatalf("invalid = HTTP %d env=%+v, want 400 STAGE_INVALID_REQUEST", wInv.Code, envInv)
	}

	// Receiver bound.
	over := proto.Clone(beginReq).(*nodepb.InboundStageBeginRequest)
	over.MembershipCount = wirecodec.StageMaxMemberships + 1
	if wLarge, envLarge := fx.postStage(t, "/begin", "sync-a", "m1", over); wLarge.Code != http.StatusRequestEntityTooLarge || envLarge == nil || envLarge.GetCode() != wirecodec.StageTooLargeCode {
		t.Fatalf("too large = HTTP %d env=%+v, want 413 STAGE_TOO_LARGE", wLarge.Code, envLarge)
	}

	// Unsupported protocol payload rejected at Commit with 400 STAGE_INVALID_REQUEST.
	_, _ = fx.postStage(t, "/abort", "sync-a", "m1", &nodepb.InboundStageAbortRequest{Handle: handle})
	unsupported := sampleStageInbound("status-mtproto", 21041, 1)
	unsupported.Protocol = model.MTProto
	uRaw, uSum, uChunkSize, uMemberships := stageManifest(t, unsupported)
	uChunkCount := (len(uRaw) + uChunkSize - 1) / uChunkSize
	wUB, envUB := fx.postStage(t, "/begin", "sync-a", "m1", &nodepb.InboundStageBeginRequest{
		Operation: nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, TargetTag: unsupported.Tag,
		RevisionFingerprint: "fp-" + uSum[:56], CodecVersion: wirecodec.StageCodecVersion,
		TotalBytes: int64(len(uRaw)), ChunkSize: int32(uChunkSize), ChunkCount: int32(uChunkCount),
		PayloadSha256: uSum, MembershipCount: int32(uMemberships),
	})
	if wUB.Code != http.StatusOK || envUB == nil || !envUB.GetSuccess() {
		t.Fatalf("begin unsupported protocol: HTTP %d env=%+v", wUB.Code, envUB)
	}
	uHandle := envUB.GetInboundStageBegin().GetHandle()
	for idx := range uChunkCount {
		start := idx * uChunkSize
		chunk := uRaw[start:min(start+uChunkSize, len(uRaw))]
		wUC, _ := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
			Handle: uHandle, Index: int32(idx), Offset: int64(start), ChunkSha256: wirecodec.Sha256Hex(chunk), Data: chunk,
		})
		if wUC.Code != http.StatusOK {
			t.Fatalf("chunk unsupported protocol[%d]: HTTP %d", idx, wUC.Code)
		}
	}
	if wUCom, envUCom := fx.postStage(t, "/commit", "sync-a", "m1", &nodepb.InboundStageCommitRequest{
		Handle: uHandle, PayloadSha256: uSum, TotalBytes: int64(len(uRaw)),
	}); wUCom.Code != http.StatusBadRequest || envUCom == nil || envUCom.GetCode() != wirecodec.StageInvalidRequestCode {
		t.Fatalf("unsupported protocol commit = HTTP %d env=%+v, want 400 STAGE_INVALID_REQUEST", wUCom.Code, envUCom)
	}
}

func TestInboundStageDisabledInboundLifecycleAndExistingHandler(t *testing.T) {
	stageDisabledAdd := func(t *testing.T, fx *stageTestFixture, tag string, port int) *nodepb.InboundStageCommitResponse {
		t.Helper()
		ib := sampleStageInbound(tag, port, 1)
		raw, sum, chunkSize, memberships := stageManifest(t, ib)
		chunkCount := (len(raw) + chunkSize - 1) / chunkSize
		wb, envb := fx.postStage(t, "/begin", "sync-a", "m1", &nodepb.InboundStageBeginRequest{
			Operation: nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, TargetTag: ib.Tag,
			RevisionFingerprint: "fp-" + sum[:56], CodecVersion: wirecodec.StageCodecVersion,
			TotalBytes: int64(len(raw)), ChunkSize: int32(chunkSize), ChunkCount: int32(chunkCount),
			PayloadSha256: sum, MembershipCount: int32(memberships),
		})
		if wb.Code != http.StatusOK || envb == nil || !envb.GetSuccess() {
			t.Fatalf("begin %s failed: %d %+v", tag, wb.Code, envb)
		}
		handle := envb.GetInboundStageBegin().GetHandle()
		for idx := range chunkCount {
			off := idx * chunkSize
			part := raw[off:min(off+chunkSize, len(raw))]
			if wc, ec := fx.postStage(t, "/chunk", "sync-a", "m1", &nodepb.InboundStageChunkRequest{
				Handle: handle, Index: int32(idx), Offset: int64(off),
				ChunkSha256: wirecodec.Sha256Hex(part), Data: part,
			}); wc.Code != http.StatusOK || ec == nil || !ec.GetSuccess() {
				t.Fatalf("chunk %s[%d] failed: %d %+v", tag, idx, wc.Code, ec)
			}
		}
		w, env := fx.postStage(t, "/commit", "sync-a", "m1", &nodepb.InboundStageCommitRequest{
			Handle: handle, PayloadSha256: sum, TotalBytes: int64(len(raw)),
		})
		if w.Code != http.StatusOK || env == nil || !env.GetSuccess() {
			t.Fatalf("commit %s failed: %d %+v", tag, w.Code, env)
		}
		return env.GetInboundStageCommit()
	}

	t.Run("healthy isolated disabled add reports APPLIED", func(t *testing.T) {
		fx := newStageTestFixture(t)
		resp := stageDisabledAdd(t, fx, "disabled-clean", 21051)
		if !resp.Committed || resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("clean disabled add = %+v, want Committed APPLIED", resp)
		}
	})

	t.Run("disabled add during unsettled pending restart stays RESTART_PENDING", func(t *testing.T) {
		fx := newStageTestFixture(t)
		(&service.XrayService{}).SetToNeedRestart()
		resp := stageDisabledAdd(t, fx, "disabled-unsettled", 21052)
		if !resp.Committed || resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("unsettled disabled add = %+v, want Committed RESTART_PENDING", resp)
		}
	})
}

func TestInboundStageDefaultOffAndLiveOptIn(t *testing.T) {
	for _, basePath := range []string{"", "/private-panel"} {
		t.Run(basePath+"/", func(t *testing.T) {
			testInboundStageOptInAt(t, basePath)
		})
	}
}

func testInboundStageOptInAt(t *testing.T, basePath string) {
	t.Helper()
	fx := newStageTestFixtureAt(t, basePath, false)
	if strings.Contains(fx.api.nodeCaps(), wirecodec.CapInboundConfigStage) {
		t.Fatal("default-off capability advertised")
	}
	for _, tc := range []struct {
		path string
		msg  proto.Message
	}{
		{"/begin", &nodepb.InboundStageBeginRequest{}},
		{"/chunk", &nodepb.InboundStageChunkRequest{}},
		{"/commit", &nodepb.InboundStageCommitRequest{}},
	} {
		w, env := fx.postStage(t, tc.path, "sync-a", "m1", tc.msg, func(r *http.Request) {
			// Invalid encoding must never reach the decoder when disabled.
			r.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
		})
		if w.Code != http.StatusConflict || env.GetCode() != wirecodec.StageDisabledCode ||
			strings.Contains(w.Header().Get(wirecodec.CapsHeader), wirecodec.CapInboundConfigStage) {
			t.Fatalf("%s: got %d %v; want STAGE_DISABLED without capability", tc.path, w.Code, env)
		}
	}
	spool := filepath.Join(os.Getenv("XUI_DB_FOLDER"), ".x-ui-inbound-stage")
	if _, err := os.Stat(spool); !os.IsNotExist(err) {
		t.Fatalf("disabled stage touched spool: %v", err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: "nodeStagedInboundEnable", Value: "true"}).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fx.api.nodeCaps(), wirecodec.CapInboundConfigStage) {
		t.Fatal("enabled capability not advertised")
	}
	ib := sampleStageInbound("opt-in-edge", 21019, 4)
	raw, sum := marshalStagePush(t, ib)
	req := &nodepb.InboundStageBeginRequest{
		Operation: nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD,
		TargetTag: ib.Tag, CodecVersion: wirecodec.StageCodecVersion,
		TotalBytes: int64(len(raw)), ChunkSize: 512,
		ChunkCount: int32((len(raw) + 511) / 512), PayloadSha256: sum, MembershipCount: 4,
	}
	w, env := fx.postStage(t, "/begin", "sync-a", "m1", req)
	if w.Code != http.StatusOK || !env.GetSuccess() {
		t.Fatalf("live opt-in begin: %d %v", w.Code, env)
	}
	handle := env.GetInboundStageBegin().GetHandle()
	if err := database.GetDB().Model(&model.Setting{}).Where("key = ?", "nodeStagedInboundEnable").Update("value", "false").Error; err != nil {
		t.Fatal(err)
	}
	w, env = fx.postStage(t, "/commit", "sync-a", "m1", &nodepb.InboundStageCommitRequest{Handle: handle})
	if w.Code != http.StatusConflict || env.GetCode() != wirecodec.StageDisabledCode {
		t.Fatalf("disabled commit: %d %v", w.Code, env)
	}
	abort := &nodepb.InboundStageAbortRequest{Handle: handle}
	w, env = fx.postStage(t, "/abort", "sync-b", "m1", abort)
	if w.Code != http.StatusForbidden || env.GetSuccess() {
		t.Fatalf("abort with a different credential: %d %v", w.Code, env)
	}
	if count, reserved := fx.manager.ActiveCount(); count != 1 || reserved != int64(len(raw)) {
		t.Fatalf("stage changed after forbidden abort: active=%d reserved=%d", count, reserved)
	}
	w, env = fx.postStage(t, "/abort", "sync-a", "m1", abort)
	if w.Code != http.StatusOK || !env.GetSuccess() ||
		strings.Contains(w.Header().Get(wirecodec.CapsHeader), wirecodec.CapInboundConfigStage) {
		t.Fatalf("cleanup abort while off: %d %v", w.Code, env)
	}
	if count, reserved := fx.manager.ActiveCount(); count != 0 || reserved != 0 {
		t.Fatalf("abort left active=%d reserved=%d", count, reserved)
	}
}
