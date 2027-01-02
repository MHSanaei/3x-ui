package sub

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/rift"
	"github.com/mhsanaei/3x-ui/v3/internal/util/rift/rifttest"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func staticRiftLoader(cfg RiftConfig) func(context.Context) (RiftConfig, error) {
	return func(context.Context) (RiftConfig, error) { return cfg, nil }
}

func TestIsRiftClient(t *testing.T) {
	if !IsRiftClient("Rift/1.0.2 (Windows; x64)") {
		t.Fatal("expected Rift/1.0.2 to match")
	}
	if !IsRiftClient("rift/1.0.2-android") {
		t.Fatal("expected rift/1.0.2-android to match")
	}
	for _, ua := range []string{"curl/8.7.1", "v2rayNG/1.8.5", "Happ/1.0", "Clash/1.18", "Incy/1.0", ""} {
		if IsRiftClient(ua) {
			t.Fatalf("expected non-Rift UA %q not to match", ua)
		}
	}
}

func TestComputeRiftHeadersAutoInlineAndUrlSwitch(t *testing.T) {
	hosted := "https://sub.example.invalid/sub/abc/rift-config"

	smallCfg := RiftConfig{
		AutoDetect:           true,
		ConfigDelivery:       "auto",
		HideConfig:           true,
		PingConcurrency:      6,
		PingConcurrencyScope: "mobile_only",
		EmojiTriggers:        `["🖥","📱","🔔"]`,
		DefaultMode:          "rule",
	}
	hdrs, compact, resolved, err := computeRiftHeaders(smallCfg, hosted)
	if err != nil {
		t.Fatalf("computeRiftHeaders small: %v", err)
	}
	if resolved != "inline" {
		t.Fatalf("expected inline for small config, got %q", resolved)
	}
	if hdrs["X-Rift-Hide-Config"] != "true" {
		t.Fatalf("missing X-Rift-Hide-Config")
	}
	if hdrs["X-Rift-Ping-Concurrency"] != "6" || hdrs["X-Rift-Ping-Concurrency-Scope"] != "mobile_only" {
		t.Fatalf("unexpected ping headers: %+v", hdrs)
	}
	if !strings.HasPrefix(hdrs["X-Rift-Config"], "base64:") || len(compact) == 0 {
		t.Fatalf("expected base64 X-Rift-Config")
	}
	if _, hasURL := hdrs["X-Rift-Config-Url"]; hasURL {
		t.Fatalf("did not expect X-Rift-Config-Url for small config")
	}

	// Build a > 4 KiB remote config to verify auto-switch to X-Rift-Config-Url.
	rules := make([]rift.GroupedRuleSpec, 0, 120)
	for i := 0; i < 120; i++ {
		rules = append(rules, rift.GroupedRuleSpec{
			Match:   "domain:service-node-" + strings.Repeat("x", 24) + ".example.invalid",
			Target:  "PROXY",
			Comment: "Rule entry",
		})
	}
	rc := rift.RemoteConfig{
		Version: 1,
		Routing: &rift.RemoteRoutingConfig{
			PreferredMode: "grouped",
			Grouped:       &rift.GroupedRoutingConfig{Rules: rules},
		},
	}
	bigJSON, _ := json.Marshal(rc)

	bigCfg := RiftConfig{
		AutoDetect:     true,
		ConfigDelivery: "auto",
		ConfigJSON:     string(bigJSON),
	}
	bigHdrs, _, bigResolved, err := computeRiftHeaders(bigCfg, hosted)
	if err != nil {
		t.Fatalf("computeRiftHeaders big: %v", err)
	}
	if bigResolved != "url" {
		t.Fatalf("expected auto switch to url for >4KiB config, got %q", bigResolved)
	}
	if bigHdrs["X-Rift-Config-Url"] != hosted {
		t.Fatalf("expected X-Rift-Config-Url=%q, got %q", hosted, bigHdrs["X-Rift-Config-Url"])
	}
	if _, hasInline := bigHdrs["X-Rift-Config"]; hasInline {
		t.Fatalf("did not expect inline X-Rift-Config when switched to URL")
	}
}

func TestApplyRiftHeadersZeroLeakageForNonRift(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "rift-noleak-sub", "nl-edge", 443, 1, `{"network":"tcp","security":"none"}`)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewSUBController(
		r.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{
			AutoDetect:      true,
			HideConfig:      true,
			PingConcurrency: 4,
			EmojiTriggers:   `["🖥"]`,
		})),
	)
	defer ctrl.Close()

	req := httptest.NewRequest(http.MethodGet, "/sub/rift-noleak-sub", nil)
	req.Host = "sub.example.invalid"
	req.Header.Set("User-Agent", "curl/8.7.1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	for k := range rec.Header() {
		if strings.HasPrefix(strings.ToLower(k), "x-rift-") {
			t.Fatalf("leaked Rift header %q to non-Rift client", k)
		}
	}
}

func TestEffectiveStreamNetwork(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"xdrive network", `{"network":"xdrive","security":"none"}`, "xdrive"},
		{"method overrides network", `{"network":"tcp","method":"XDrive"}`, "xdrive"},
		{"standard tcp", `{"network":"tcp","security":"reality"}`, "tcp"},
		{"invalid json", `{not-json`, ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		if got := effectiveStreamNetwork(tc.raw); got != tc.want {
			t.Errorf("%s: effectiveStreamNetwork = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestNormalizeSealedNodesSplitsMultiLineAndDropsBlank(t *testing.T) {
	got := normalizeSealedNodes([]string{
		"",
		"  ",
		"vless://a@198.51.100.1:443#A\nvless://b@198.51.100.2:443#B\r\n",
		"trojan://c@198.51.100.3:443#C",
	})
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %v", len(got), got)
	}
	if got[0] != "vless://a@198.51.100.1:443#A" || got[1] != "vless://b@198.51.100.2:443#B" || got[2] != "trojan://c@198.51.100.3:443#C" {
		t.Fatalf("unexpected normalized nodes: %v", got)
	}
}

func TestRiftAutoFormatSwitchesToXrayJsonForXDrive(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "rift-xdrive-sub", "de-tcp", 443, 1, `{"network":"tcp","security":"none"}`)
	seedSubInbound(t, "rift-xdrive-sub", "eu-xdrive", 8443, 2, `{"network":"xdrive","security":"none","xdriveSettings":{"service":"Google Drive","remoteFolder":"xray-tunnel","secrets":["id","secret","token"]}}`)
	seedSubInbound(t, "rift-plain-sub", "nl-tcp", 443, 1, `{"network":"tcp","security":"none"}`)

	makeRouter := func(respFmt string, jsonEnabled bool) (*gin.Engine, *SUBController) {
		gin.SetMode(gin.TestMode)
		r := gin.New()
		ctrl := NewSUBController(
			r.Group("/"),
			WithSUBPath("/sub/"),
			WithSUBJsonEnabled(jsonEnabled),
			WithSUBEncryption(true),
			WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{
				AutoDetect:     true,
				ResponseFormat: respFmt,
			})),
		)
		return r, ctrl
	}

	// 1. Auto format + XDRIVE inbound + public /json/ disabled => Rift still receives Xray JSON array with XDRIVE node.
	rAuto, ctrlAuto := makeRouter("auto", false)
	defer ctrlAuto.Close()

	req := httptest.NewRequest(http.MethodGet, "/sub/rift-xdrive-sub", nil)
	req.Host = "sub.example.invalid"
	req.Header.Set("User-Agent", "Rift/1.0.2 (Windows; x64)")
	rec := httptest.NewRecorder()
	rAuto.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auto+xdrive status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("auto+xdrive content-type = %q, want application/json", rec.Header().Get("Content-Type"))
	}
	var configs []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &configs); err != nil {
		t.Fatalf("auto+xdrive invalid json: %v; body=%s", err, rec.Body.String())
	}
	if len(configs) != 2 {
		t.Fatalf("auto+xdrive config count = %d, want 2 (TCP + XDRIVE)", len(configs))
	}
	if !strings.Contains(rec.Body.String(), `"xdrive"`) {
		t.Fatalf("auto+xdrive missing xdrive outbound in JSON body")
	}

	// 2. Non-Rift client on the same XDRIVE subscriber => still gets Base64 URI (zero regression).
	reqNonRift := httptest.NewRequest(http.MethodGet, "/sub/rift-xdrive-sub", nil)
	reqNonRift.Host = "sub.example.invalid"
	reqNonRift.Header.Set("User-Agent", "v2rayNG/1.8.5")
	recNonRift := httptest.NewRecorder()
	rAuto.ServeHTTP(recNonRift, reqNonRift)
	if recNonRift.Code != http.StatusOK {
		t.Fatalf("non-rift status = %d, want 200", recNonRift.Code)
	}
	if strings.Contains(recNonRift.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("non-rift client unexpectedly received application/json")
	}

	// 3. Auto format + subscriber WITHOUT XDRIVE => Rift receives Base64 URI.
	reqPlain := httptest.NewRequest(http.MethodGet, "/sub/rift-plain-sub", nil)
	reqPlain.Host = "sub.example.invalid"
	reqPlain.Header.Set("User-Agent", "Rift/1.0.3 (Android)")
	recPlain := httptest.NewRecorder()
	rAuto.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK {
		t.Fatalf("auto+plain status = %d, want 200", recPlain.Code)
	}
	rawBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(recPlain.Body.String()))
	if err != nil || !strings.Contains(string(rawBytes), "vless://") {
		t.Fatalf("auto+plain expected base64 vless URI, err=%v body=%q", err, recPlain.Body.String())
	}

	// 4. Explicit "base64" overrides auto-XDRIVE switch.
	rBase64, ctrlBase64 := makeRouter("base64", false)
	defer ctrlBase64.Close()
	reqB64 := httptest.NewRequest(http.MethodGet, "/sub/rift-xdrive-sub", nil)
	reqB64.Host = "sub.example.invalid"
	reqB64.Header.Set("User-Agent", "Rift/1.0.2")
	recB64 := httptest.NewRecorder()
	rBase64.ServeHTTP(recB64, reqB64)
	if recB64.Code != http.StatusOK || strings.Contains(recB64.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("explicit base64 should stay base64, got status=%d ct=%q", recB64.Code, recB64.Header().Get("Content-Type"))
	}

	// 5. Explicit "xray_json" works even when public subJsonEnabled is false.
	rJSON, ctrlJSON := makeRouter("xray_json", false)
	defer ctrlJSON.Close()
	reqJSON := httptest.NewRequest(http.MethodGet, "/sub/rift-plain-sub", nil)
	reqJSON.Host = "sub.example.invalid"
	reqJSON.Header.Set("User-Agent", "Rift/1.0.2")
	recJSON := httptest.NewRecorder()
	rJSON.ServeHTTP(recJSON, reqJSON)
	if recJSON.Code != http.StatusOK || !strings.Contains(recJSON.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("explicit xray_json with subJsonEnabled=false failed: status=%d ct=%q", recJSON.Code, recJSON.Header().Get("Content-Type"))
	}
}

func makeSealedTestRequest(t *testing.T, urlPath string, authSecret []byte) (*http.Request, *ecdh.PrivateKey, []byte, string) {
	t.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	pubB64 := base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes())
	nonceB64 := base64.RawURLEncoding.EncodeToString(nonce)

	req := httptest.NewRequest(http.MethodGet, urlPath, nil)
	req.Host = "sub.example.invalid"
	req.Header.Set("User-Agent", "Rift/1.0.5 (Windows; x64)")
	req.Header.Set(rift.HeaderProtocol, "1")
	req.Header.Set(rift.HeaderPub, pubB64)
	req.Header.Set(rift.HeaderTS, ts)
	req.Header.Set(rift.HeaderNonce, nonceB64)
	mac := hmac.New(sha256.New, []byte(rift.ClientProofContext))
	mac.Write([]byte("1|" + pubB64 + "|" + ts + "|" + nonceB64 + "|" + urlPath))
	req.Header.Set(rift.HeaderClientSig, base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
	if len(authSecret) > 0 {
		req.Header.Set(rift.HeaderKeyAuth, rift.ComputeKeyAuth(authSecret, ts, nonceB64, urlPath))
	}
	return req, priv, nonce, ts
}

func TestRiftAuthSecretAndRequireSealEnforcement(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "rift-sec-sub", "nl-edge", 443, 1, `{"network":"tcp","security":"none"}`)

	secB64, err := rift.GenerateAuthSecret()
	if err != nil {
		t.Fatal(err)
	}
	secBytes, err := rift.DecodeBase64Flexible(secB64)
	if err != nil {
		t.Fatal(err)
	}
	_, privB64, err := rift.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewSUBController(
		r.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBJsonPath("/json/"),
		WithSUBClashPath("/clash/"),
		WithSUBJsonEnabled(true),
		WithSUBClashEnabled(true),
		WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{
			AutoDetect:     true,
			SealedEnable:   true,
			SealedRequire:  true,
			Ed25519PrivKey: privB64,
			AuthSecret:     secB64,
		})),
	)
	defer ctrl.Close()

	// 1. Sealed request WITHOUT X-Rift-Key-Auth MUST return 403 (never bypassed).
	reqNoAuth, _, _, _ := makeSealedTestRequest(t, "/sub/rift-sec-sub", nil)
	recNoAuth := httptest.NewRecorder()
	r.ServeHTTP(recNoAuth, reqNoAuth)
	if recNoAuth.Code != http.StatusForbidden {
		t.Fatalf("sealed without X-Rift-Key-Auth status = %d, want 403", recNoAuth.Code)
	}

	// 2. Sealed request WITH valid X-Rift-Key-Auth succeeds.
	reqAuth, _, _, _ := makeSealedTestRequest(t, "/sub/rift-sec-sub", secBytes)
	recAuth := httptest.NewRecorder()
	r.ServeHTTP(recAuth, reqAuth)
	if recAuth.Code != http.StatusOK || recAuth.Header().Get("Content-Type") != rift.ContentTypeSealed {
		t.Fatalf("sealed with valid X-Rift-Key-Auth status=%d ct=%q", recAuth.Code, recAuth.Header().Get("Content-Type"))
	}

	// 3. Sealed request with missing X-Rift-Client-Sig MUST return 400.
	reqNoSig, _, _, _ := makeSealedTestRequest(t, "/sub/rift-sec-sub", secBytes)
	reqNoSig.Header.Del(rift.HeaderClientSig)
	recNoSig := httptest.NewRecorder()
	r.ServeHTTP(recNoSig, reqNoSig)
	if recNoSig.Code != http.StatusBadRequest {
		t.Fatalf("sealed without X-Rift-Client-Sig status = %d, want 400", recNoSig.Code)
	}

	// 4. Plaintext Rift requests on ALL routes (/sub/, /json/, /clash/, /mihomo/, /clash-legacy/) + HEAD return 426.
	for _, p := range []string{"/sub/rift-sec-sub", "/json/rift-sec-sub", "/clash/rift-sec-sub", "/mihomo/rift-sec-sub", "/clash-legacy/rift-sec-sub"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req := httptest.NewRequest(method, p, nil)
			req.Host = "sub.example.invalid"
			req.Header.Set("User-Agent", "Rift/1.0.5 (Android)")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusUpgradeRequired || rec.Header().Get("X-Rift-Sealed-Required") != "true" {
				t.Fatalf("%s %s plaintext with SealedRequire: status=%d header=%q, want 426/true", method, p, rec.Code, rec.Header().Get("X-Rift-Sealed-Required"))
			}
		}
	}

	// 5. With SealedEnable=false and AuthSecret set, plaintext Rift requests fail 403 on missing/wrong-path/skewed auth.
	rPlain := gin.New()
	ctrlPlain := NewSUBController(
		rPlain.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBJsonPath("/json/"),
		WithSUBClashPath("/clash/"),
		WithSUBJsonEnabled(true),
		WithSUBClashEnabled(true),
		WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{
			AutoDetect:   true,
			SealedEnable: false,
			AuthSecret:   secB64,
		})),
	)
	defer ctrlPlain.Close()

	for _, p := range []string{"/sub/rift-sec-sub", "/json/rift-sec-sub", "/clash/rift-sec-sub", "/mihomo/rift-sec-sub", "/clash-legacy/rift-sec-sub"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Host = "sub.example.invalid"
		req.Header.Set("User-Agent", "Rift/1.0.5 (Windows; x64)")
		rec := httptest.NewRecorder()
		rPlain.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s plaintext without auth secret: status=%d, want 403", p, rec.Code)
		}
	}

	// Wrong-path Key-Auth rejected with 403.
	reqWrongPath := httptest.NewRequest(http.MethodGet, "/sub/rift-sec-sub", nil)
	reqWrongPath.Host = "sub.example.invalid"
	reqWrongPath.Header.Set("User-Agent", "Rift/1.0.5 (Windows; x64)")
	nowTS := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	reqWrongPath.Header.Set(rift.HeaderTS, nowTS)
	reqWrongPath.Header.Set(rift.HeaderNonce, "nonce1234567890")
	reqWrongPath.Header.Set(rift.HeaderKeyAuth, rift.ComputeKeyAuth(secBytes, nowTS, "nonce1234567890", "/sub/other-sub"))
	recWrongPath := httptest.NewRecorder()
	rPlain.ServeHTTP(recWrongPath, reqWrongPath)
	if recWrongPath.Code != http.StatusForbidden {
		t.Fatalf("wrong-path Key-Auth status=%d, want 403", recWrongPath.Code)
	}

	// Skewed (>5m) timestamp Key-Auth rejected with 403.
	reqSkew := httptest.NewRequest(http.MethodGet, "/sub/rift-sec-sub", nil)
	reqSkew.Host = "sub.example.invalid"
	reqSkew.Header.Set("User-Agent", "Rift/1.0.5 (Windows; x64)")
	oldTS := strconv.FormatInt(time.Now().UTC().Add(-10*time.Minute).Unix(), 10)
	reqSkew.Header.Set(rift.HeaderTS, oldTS)
	reqSkew.Header.Set(rift.HeaderNonce, "nonce1234567890")
	reqSkew.Header.Set(rift.HeaderKeyAuth, rift.ComputeKeyAuth(secBytes, oldTS, "nonce1234567890", "/sub/rift-sec-sub"))
	recSkew := httptest.NewRecorder()
	rPlain.ServeHTTP(recSkew, reqSkew)
	if recSkew.Code != http.StatusForbidden {
		t.Fatalf("skewed timestamp Key-Auth status=%d, want 403", recSkew.Code)
	}

	// 6. Non-Rift client on the same server still receives normal subscription (zero regression).
	reqOther := httptest.NewRequest(http.MethodGet, "/sub/rift-sec-sub", nil)
	reqOther.Host = "sub.example.invalid"
	reqOther.Header.Set("User-Agent", "v2rayNG/1.8.5")
	recOther := httptest.NewRecorder()
	rPlain.ServeHTTP(recOther, reqOther)
	if recOther.Code != http.StatusOK {
		t.Fatalf("non-Rift client status=%d, want 200", recOther.Code)
	}
}

func TestRiftFailClosedOnLoaderErrorAndCorruptSigningKey(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "rift-err-sub", "nl-edge", 443, 1, `{"network":"tcp","security":"none"}`)

	gin.SetMode(gin.TestMode)
	// 1. Settings loader failure denies Rift with 503 while non-Rift clients still get 200.
	rErr := gin.New()
	ctrlErr := NewSUBController(
		rErr.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBRiftConfigLoader(func(context.Context) (RiftConfig, error) {
			return RiftConfig{}, errors.New("db unavailable")
		}),
	)
	defer ctrlErr.Close()

	reqRift := httptest.NewRequest(http.MethodGet, "/sub/rift-err-sub", nil)
	reqRift.Host = "sub.example.invalid"
	reqRift.Header.Set("User-Agent", "Rift/1.0.5")
	recRift := httptest.NewRecorder()
	rErr.ServeHTTP(recRift, reqRift)
	if recRift.Code != http.StatusServiceUnavailable {
		t.Fatalf("Rift request on loader error status=%d, want 503", recRift.Code)
	}

	reqNonRift := httptest.NewRequest(http.MethodGet, "/sub/rift-err-sub", nil)
	reqNonRift.Host = "sub.example.invalid"
	reqNonRift.Header.Set("User-Agent", "v2rayNG/1.8.5")
	recNonRift := httptest.NewRecorder()
	rErr.ServeHTTP(recNonRift, reqNonRift)
	if recNonRift.Code != http.StatusOK {
		t.Fatalf("non-Rift request on Rift loader error status=%d, want 200", recNonRift.Code)
	}

	// 2. Corrupt Ed25519 signing key returns 500 instead of silently sending unsigned envelope.
	rBadKey := gin.New()
	ctrlBadKey := NewSUBController(
		rBadKey.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{
			AutoDetect:     true,
			SealedEnable:   true,
			Ed25519PrivKey: "not-a-valid-ed25519-key",
		})),
	)
	defer ctrlBadKey.Close()

	reqBadKey, _, _, _ := makeSealedTestRequest(t, "/sub/rift-err-sub", nil)
	recBadKey := httptest.NewRecorder()
	rBadKey.ServeHTTP(recBadKey, reqBadKey)
	if recBadKey.Code != http.StatusInternalServerError {
		t.Fatalf("corrupt Ed25519 key status=%d, want 500", recBadKey.Code)
	}

	// 3. AutoDetect=false returns 404 on /rift-config and leaves X-Rift-Protocol: 1 unaffected.
	rOff := gin.New()
	ctrlOff := NewSUBController(
		rOff.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{AutoDetect: false})),
	)
	defer ctrlOff.Close()

	reqCfg := httptest.NewRequest(http.MethodGet, "/sub/rift-err-sub/rift-config", nil)
	reqCfg.Host = "sub.example.invalid"
	recCfg := httptest.NewRecorder()
	rOff.ServeHTTP(recCfg, reqCfg)
	if recCfg.Code != http.StatusNotFound {
		t.Fatalf("/rift-config with AutoDetect=false status=%d, want 404", recCfg.Code)
	}

	reqOffSealed, _, _, _ := makeSealedTestRequest(t, "/sub/rift-err-sub", nil)
	recOffSealed := httptest.NewRecorder()
	rOff.ServeHTTP(recOffSealed, reqOffSealed)
	if recOffSealed.Code != http.StatusOK || recOffSealed.Header().Get("Content-Type") == rift.ContentTypeSealed {
		t.Fatalf("AutoDetect=false must serve plain subscription, got status=%d ct=%q", recOffSealed.Code, recOffSealed.Header().Get("Content-Type"))
	}
}

func TestRiftSealedPreservesXDriveDNSAndHeaders(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "rift-full-sub", "de-tcp", 443, 1, `{"network":"tcp","security":"none"}`)
	seedSubInbound(t, "rift-full-sub", "eu-xdrive", 8443, 2, `{"network":"xdrive","security":"none","xdriveSettings":{"service":"Google Drive","remoteFolder":"xray-tunnel","secrets":["id","secret","token"]}}`)

	pubB64, privB64, err := rift.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	pubBytes, err := rift.DecodeBase64Flexible(pubB64)
	if err != nil {
		t.Fatal(err)
	}

	rcJSON := `{"version":1,"pingConcurrency":4,"pingConcurrencyScope":"mobile_only","dns":{"remote":"https://1.1.1.1/dns-query","direct":"77.88.8.8","fake_dns":true,"rules":[{"id":"r1","enabled":true,"domains":["geosite:ru"],"server":"77.88.8.8"}]}}`

	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewSUBController(
		r.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{
			AutoDetect:        true,
			ResponseFormat:    "auto",
			ConfigDelivery:    "external",
			ConfigExternalURL: "https://cdn.example.invalid/rift.json",
			RoutingEnable:     "true",
			ConfigJSON:        rcJSON,
			SealedEnable:      true,
			Ed25519PrivKey:    privB64,
		})),
	)
	defer ctrl.Close()

	req, priv, nonce, ts := makeSealedTestRequest(t, "/sub/rift-full-sub", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("sealed status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Routing-Enable") != "true" {
		t.Fatalf("Routing-Enable = %q, want true", rec.Header().Get("Routing-Enable"))
	}
	if rec.Header().Get("X-Rift-Config-Url") != "https://cdn.example.invalid/rift.json" {
		t.Fatalf("X-Rift-Config-Url = %q, want external URL", rec.Header().Get("X-Rift-Config-Url"))
	}

	payload := rifttest.OpenSealedPayload(t, rec.Body.Bytes(), priv, nonce, ts, ed25519.PublicKey(pubBytes))
	for _, n := range payload.Nodes {
		if strings.TrimSpace(n) == "" {
			t.Fatalf("sealed payload.Nodes contains blank entry: %v", payload.Nodes)
		}
	}
	if len(payload.Nodes) != 1 {
		t.Fatalf("expected 1 URI node (TCP), got %d: %v", len(payload.Nodes), payload.Nodes)
	}
	if len(payload.XrayConfigs) != 2 {
		t.Fatalf("expected 2 XrayConfigs (TCP + XDRIVE), got %d", len(payload.XrayConfigs))
	}
	rawXray, _ := json.Marshal(payload.XrayConfigs)
	if !strings.Contains(string(rawXray), `"xdrive"`) {
		t.Fatalf("sealed XrayConfigs missing xdrive outbound")
	}
	if payload.DNS == nil || payload.DNS.Remote != "https://1.1.1.1/dns-query" || payload.DNS.Direct != "77.88.8.8" || payload.DNS.FakeDNS == nil || !*payload.DNS.FakeDNS {
		t.Fatalf("sealed payload.DNS dropped remote/direct/fake_dns: %+v", payload.DNS)
	}
	if len(payload.DNSRules) != 1 {
		t.Fatalf("expected 1 DNSRule, got %d", len(payload.DNSRules))
	}
	if payload.PingConcurrency != 4 || payload.PingConcurrencyScope != "mobile_only" {
		t.Fatalf("sealed payload dropped pingConcurrency from Raw JSON: %+v", payload)
	}
}

func TestRiftLiveConfigLoaderReflectsSecretRotationWithoutRestart(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "rift-live-sub", "de-live", 443, 1, `{"network":"tcp","security":"none"}`)

	sec1B64, _ := rift.GenerateAuthSecret()
	sec2B64, _ := rift.GenerateAuthSecret()
	sec1, _ := rift.DecodeBase64Flexible(sec1B64)
	sec2, _ := rift.DecodeBase64Flexible(sec2B64)
	_, privB64, _ := rift.GenerateEd25519Keypair()

	var mu sync.RWMutex
	liveCfg := RiftConfig{
		AutoDetect:     true,
		SealedEnable:   true,
		Ed25519PrivKey: privB64,
		AuthSecret:     sec1B64,
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewSUBController(
		r.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBRiftConfigLoader(func(context.Context) (RiftConfig, error) {
			mu.RLock()
			defer mu.RUnlock()
			return liveCfg, nil
		}),
	)
	defer ctrl.Close()

	// Secret 1 works before rotation.
	req1, _, _, _ := makeSealedTestRequest(t, "/sub/rift-live-sub", sec1)
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("before rotation sec1 status = %d, want 200", rec1.Code)
	}

	// Rotate secret live without rebuilding router.
	mu.Lock()
	liveCfg.AuthSecret = sec2B64
	mu.Unlock()

	reqOld, _, _, _ := makeSealedTestRequest(t, "/sub/rift-live-sub", sec1)
	recOld := httptest.NewRecorder()
	r.ServeHTTP(recOld, reqOld)
	if recOld.Code != http.StatusForbidden {
		t.Fatalf("after rotation old sec1 status = %d, want 403", recOld.Code)
	}

	reqNew, _, _, _ := makeSealedTestRequest(t, "/sub/rift-live-sub", sec2)
	recNew := httptest.NewRecorder()
	r.ServeHTTP(recNew, reqNew)
	if recNew.Code != http.StatusOK {
		t.Fatalf("after rotation new sec2 status = %d, want 200", recNew.Code)
	}

	// Replaying the exact same sealed request nonce/ts must be rejected with 403.
	recReplay := httptest.NewRecorder()
	r.ServeHTTP(recReplay, reqNew.Clone(reqNew.Context()))
	if recReplay.Code != http.StatusForbidden {
		t.Fatalf("replayed sealed request status = %d, want 403", recReplay.Code)
	}
}

func TestRiftCustomUserAgentRegexAndConfigEndpointGates(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "rift-ua-sub", "nl-ua", 443, 1, `{"network":"tcp","security":"none"}`)

	var mu sync.RWMutex
	cfg := RiftConfig{
		AutoDetect:     true,
		UserAgentRegex: `(?i)^(rift|customrift)/`,
		HideConfig:     true,
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewSUBController(
		r.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBRiftConfigLoader(func(context.Context) (RiftConfig, error) {
			mu.RLock()
			defer mu.RUnlock()
			return cfg, nil
		}),
	)
	defer ctrl.Close()

	// Custom UA regex matches on /sub/:subid and emits Rift headers.
	reqCustom := httptest.NewRequest(http.MethodGet, "/sub/rift-ua-sub", nil)
	reqCustom.Host = "sub.example.invalid"
	reqCustom.Header.Set("User-Agent", "CustomRift/2.0")
	recCustom := httptest.NewRecorder()
	r.ServeHTTP(recCustom, reqCustom)
	if recCustom.Code != http.StatusOK || recCustom.Header().Get("X-Rift-Hide-Config") != "true" {
		t.Fatalf("custom UA regex failed: status=%d hdr=%q", recCustom.Code, recCustom.Header().Get("X-Rift-Hide-Config"))
	}

	// /rift-config rejects non-Rift UA with 404 and allows matching Rift UA with 200.
	reqCfgBad := httptest.NewRequest(http.MethodGet, "/sub/rift-ua-sub/rift-config", nil)
	reqCfgBad.Header.Set("User-Agent", "Mozilla/5.0")
	recCfgBad := httptest.NewRecorder()
	r.ServeHTTP(recCfgBad, reqCfgBad)
	if recCfgBad.Code != http.StatusNotFound {
		t.Fatalf("non-Rift /rift-config status = %d, want 404", recCfgBad.Code)
	}

	reqCfgOk := httptest.NewRequest(http.MethodGet, "/sub/rift-ua-sub/rift-config", nil)
	reqCfgOk.Header.Set("User-Agent", "CustomRift/2.0")
	recCfgOk := httptest.NewRecorder()
	r.ServeHTTP(recCfgOk, reqCfgOk)
	if recCfgOk.Code != http.StatusOK {
		t.Fatalf("matching Rift /rift-config status = %d, want 200", recCfgOk.Code)
	}

	// When AuthSecret is configured, /rift-config MUST enforce X-Rift-Key-Auth.
	secB64, err := rift.GenerateAuthSecret()
	if err != nil {
		t.Fatal(err)
	}
	secBytes, _ := rift.DecodeBase64Flexible(secB64)
	mu.Lock()
	cfg.AuthSecret = secB64
	mu.Unlock()

	reqCfgNoAuth := httptest.NewRequest(http.MethodGet, "/sub/rift-ua-sub/rift-config", nil)
	reqCfgNoAuth.Header.Set("User-Agent", "CustomRift/2.0")
	recCfgNoAuth := httptest.NewRecorder()
	r.ServeHTTP(recCfgNoAuth, reqCfgNoAuth)
	if recCfgNoAuth.Code != http.StatusForbidden {
		t.Fatalf("/rift-config without AuthSecret status = %d, want 403", recCfgNoAuth.Code)
	}

	nowTS := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	reqCfgAuth := httptest.NewRequest(http.MethodGet, "/sub/rift-ua-sub/rift-config", nil)
	reqCfgAuth.Header.Set("User-Agent", "CustomRift/2.0")
	reqCfgAuth.Header.Set(rift.HeaderTS, nowTS)
	reqCfgAuth.Header.Set(rift.HeaderNonce, "cfg-nonce-123456")
	reqCfgAuth.Header.Set(rift.HeaderKeyAuth, rift.ComputeKeyAuth(secBytes, nowTS, "cfg-nonce-123456", "/sub/rift-ua-sub/rift-config"))
	recCfgAuth := httptest.NewRecorder()
	r.ServeHTTP(recCfgAuth, reqCfgAuth)
	if recCfgAuth.Code != http.StatusOK {
		t.Fatalf("/rift-config with valid AuthSecret status = %d, want 200", recCfgAuth.Code)
	}

	// When RequireSealed is enabled, /rift-config returns 426 Upgrade Required.
	mu.Lock()
	cfg.SealedEnable = true
	cfg.SealedRequire = true
	mu.Unlock()

	reqCfgReq := httptest.NewRequest(http.MethodGet, "/sub/rift-ua-sub/rift-config", nil)
	reqCfgReq.Header.Set("User-Agent", "CustomRift/2.0")
	recCfgReq := httptest.NewRecorder()
	r.ServeHTTP(recCfgReq, reqCfgReq)
	if recCfgReq.Code != http.StatusUpgradeRequired {
		t.Fatalf("RequireSealed /rift-config status = %d, want 426", recCfgReq.Code)
	}
}

func TestRiftReplayCacheIsolationAndCanonicalNonce(t *testing.T) {
	cache := newRiftReplayCache()
	now := time.Now().UTC()
	ttl := 10 * time.Minute

	sub1, key1 := riftReplayHashes("sub1", "1798640000", []byte("nonce-raw-000001"))
	if got := cache.checkAndMark(sub1, key1, now, ttl); got != replayOK {
		t.Fatalf("first insert = %v, want replayOK", got)
	}
	for i := 1; i < maxRiftReplayPerSub; i++ {
		s, k := riftReplayHashes("sub1", "1798640000", []byte("nonce-fill-"+strconv.Itoa(i)))
		if got := cache.checkAndMark(s, k, now, ttl); got != replayOK {
			t.Fatalf("fill %d = %v, want replayOK", i, got)
		}
	}
	// Per-sub quota reached: further distinct nonces for sub1 fail-closed with replaySaturated.
	_, overflowKey := riftReplayHashes("sub1", "1798640000", []byte("nonce-overflow-1"))
	if got := cache.checkAndMark(sub1, overflowKey, now, ttl); got != replaySaturated {
		t.Fatalf("per-sub overflow = %v, want replaySaturated", got)
	}
	// Different subscriber is NOT starved by sub1 flooding its quota.
	sub2, key2 := riftReplayHashes("sub2", "1798640000", []byte("nonce-other-sub"))
	if got := cache.checkAndMark(sub2, key2, now, ttl); got != replayOK {
		t.Fatalf("other sub after sub1 saturation = %v, want replayOK", got)
	}
	// Original nonce MUST still be rejected as duplicate (not wiped).
	if got := cache.checkAndMark(sub1, key1, now, ttl); got != replayDuplicate {
		t.Fatalf("existing nonce after saturation = %v, want replayDuplicate", got)
	}
	// Unmark frees the slot immediately so failed/rejected requests cannot pin capacity.
	cache.unmark(key1)
	if got := cache.checkAndMark(sub1, overflowKey, now, ttl); got != replayOK {
		t.Fatalf("after unmark = %v, want replayOK", got)
	}
	// After TTL elapses, expired entries are pruned and new nonces succeed again.
	_, afterKey := riftReplayHashes("sub1", "1798640999", []byte("nonce-after-ttl"))
	if got := cache.checkAndMark(sub1, afterKey, now.Add(ttl+time.Second), ttl); got != replayOK {
		t.Fatalf("after TTL = %v, want replayOK", got)
	}
}

func TestRiftSealedUnknownSubCannotSaturateReplayCache(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "rift-real-sub", "nl-edge", 443, 1, `{"network":"tcp","security":"none"}`)
	_, privB64, err := rift.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewSUBController(
		r.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{
			AutoDetect:     true,
			SealedEnable:   true,
			Ed25519PrivKey: privB64,
		})),
	)
	defer ctrl.Close()

	for i := 0; i < 100; i++ {
		req, _, _, _ := makeSealedTestRequest(t, "/sub/nonexistent-"+strconv.Itoa(i), nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unknown sub %d status = %d, want 404", i, rec.Code)
		}
	}
	ctrl.riftReplay.mu.Lock()
	cacheLen := len(ctrl.riftReplay.entries)
	ctrl.riftReplay.mu.Unlock()
	if cacheLen != 0 {
		t.Fatalf("unknown subIDs polluted replay cache: len=%d, want 0", cacheLen)
	}

	// Oversized subID fails 404 without allocating cache entries.
	reqBig, _, _, _ := makeSealedTestRequest(t, "/sub/"+strings.Repeat("a", 256), nil)
	recBig := httptest.NewRecorder()
	r.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusNotFound {
		t.Fatalf("oversized subID status = %d, want 404", recBig.Code)
	}

	// Genuine subscriber still succeeds.
	reqReal, _, _, _ := makeSealedTestRequest(t, "/sub/rift-real-sub", nil)
	recReal := httptest.NewRecorder()
	r.ServeHTTP(recReal, reqReal)
	if recReal.Code != http.StatusOK {
		t.Fatalf("genuine sealed sub status = %d, want 200", recReal.Code)
	}
}

func TestRiftSealedPlainParityExternalProxyAndCalendarExpiry(t *testing.T) {
	seedSubDB(t)
	db := database.GetDB()
	expiryMs := time.Date(2028, 6, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	stream := `{"network":"tcp","security":"none","externalProxy":[{"forceTls":"same","dest":"ext1.example.invalid","port":443,"remark":"Ext-1"},{"forceTls":"same","dest":"ext2.example.invalid","port":8443,"remark":"Ext-2"}]}`
	seedSubInbound(t, "rift-parity-sub", "nl-ext", 443, 1, stream)
	if err := db.Model(&model.ClientRecord{}).Where("sub_id = ?", "rift-parity-sub").Updates(map[string]any{
		"expiry_time": expiryMs,
		"reset_day":   1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: "nl-ext@e", Enable: true, Up: 11, Down: 22, ResetDay: 1, ExpiryTime: expiryMs}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "subCalendarExpireInclusive", Value: "true"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "timeLocation", Value: "UTC"}).Error; err != nil {
		t.Fatal(err)
	}

	pubB64, privB64, err := rift.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	pubBytes, _ := rift.DecodeBase64Flexible(pubB64)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewSUBController(
		r.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBEncryption(false),
		WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{
			AutoDetect:     true,
			SealedEnable:   true,
			Ed25519PrivKey: privB64,
		})),
	)
	defer ctrl.Close()

	// Plain Rift request
	reqPlain := httptest.NewRequest(http.MethodGet, "/sub/rift-parity-sub", nil)
	reqPlain.Host = "sub.example.invalid"
	reqPlain.Header.Set("User-Agent", "Rift/1.1.3")
	recPlain := httptest.NewRecorder()
	r.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK {
		t.Fatalf("plain status = %d, want 200", recPlain.Code)
	}
	plainLines := normalizeSealedNodes([]string{recPlain.Body.String()})
	if len(plainLines) != 2 {
		t.Fatalf("plain externalProxy lines = %d, want 2: %v", len(plainLines), plainLines)
	}
	userinfo := recPlain.Header().Get("Subscription-Userinfo")
	var plainExpire int64
	for _, part := range strings.Split(userinfo, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 && kv[0] == "expire" {
			plainExpire, _ = strconv.ParseInt(kv[1], 10, 64)
		}
	}
	wantInclusive := expiryMs/1000 - 1
	if plainExpire != wantInclusive {
		t.Fatalf("expected calendar-inclusive expire = %d, got %d (header=%q)", wantInclusive, plainExpire, userinfo)
	}

	// Sealed Rift request
	reqSealed, priv, nonce, ts := makeSealedTestRequest(t, "/sub/rift-parity-sub", nil)
	recSealed := httptest.NewRecorder()
	r.ServeHTTP(recSealed, reqSealed)
	if recSealed.Code != http.StatusOK {
		t.Fatalf("sealed status = %d, want 200", recSealed.Code)
	}
	payload := rifttest.OpenSealedPayload(t, recSealed.Body.Bytes(), priv, nonce, ts, ed25519.PublicKey(pubBytes))
	if len(payload.Nodes) != len(plainLines) {
		t.Fatalf("sealed nodes (%d) != plain lines (%d): %v vs %v", len(payload.Nodes), len(plainLines), payload.Nodes, plainLines)
	}
	for i := range plainLines {
		if payload.Nodes[i] != plainLines[i] {
			t.Fatalf("node[%d] mismatch: sealed=%q plain=%q", i, payload.Nodes[i], plainLines[i])
		}
	}
	if payload.Meta.Expire != plainExpire {
		t.Fatalf("sealed Meta.Expire (%d) != plain Subscription-Userinfo expire (%d)", payload.Meta.Expire, plainExpire)
	}
}

func TestNonRiftClientsUnchangedWithRiftDisabled(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "nonrift-sub", "nl-std", 443, 1, `{"network":"tcp","security":"none"}`)
	oldDistFS := distFS
	distFS = testDistFS
	t.Cleanup(func() { distFS = oldDistFS })

	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewSUBController(
		r.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBJsonPath("/json/"),
		WithSUBClashPath("/clash/"),
		WithSUBJsonEnabled(true),
		WithSUBJsonAutoDetect(true),
		WithSUBJsonUserAgentRegex(`(?i)happ|incy`),
		WithSUBClashEnabled(true),
		WithSUBClashAutoDetect(true),
		WithSUBClashUserAgentRegex(`(?i)clash|mihomo`),
		WithSUBEncryption(false),
		WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{AutoDetect: false})),
	)
	defer ctrl.Close()

	cases := []struct {
		name     string
		path     string
		ua       string
		accept   string
		wantCT   string
		wantBody string
	}{
		{"v2rayNG raw", "/sub/nonrift-sub", "v2rayNG/1.8.5", "", "text/plain", "vless://"},
		{"Shadowrocket raw", "/sub/nonrift-sub", "Shadowrocket/2.2", "", "text/plain", "vless://"},
		{"Loon format", "/sub/nonrift-sub", "Loon/3.2", "", "text/plain", "vless://"},
		{"Happ JSON auto", "/sub/nonrift-sub", "Happ/3.0", "", "application/json", `"outbounds"`},
		{"Incy JSON auto", "/sub/nonrift-sub", "Incy/2.0", "", "application/json", `"outbounds"`},
		{"Clash YAML auto", "/sub/nonrift-sub", "Clash/1.18", "", "application/yaml", "proxies:"},
		{"Explicit JSON", "/json/nonrift-sub", "curl/8.0", "", "text/plain", `"outbounds"`},
		{"Browser HTML", "/sub/nonrift-sub", "Mozilla/5.0", "text/html", "text/html", "window.__SUB_PAGE_DATA__"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = "sub.example.invalid"
			req.Header.Set("User-Agent", tc.ua)
			if tc.accept != "" {
				req.Header.Set("Accept", tc.accept)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if !strings.Contains(rec.Header().Get("Content-Type"), tc.wantCT) {
				t.Fatalf("Content-Type = %q, want substring %q", rec.Header().Get("Content-Type"), tc.wantCT)
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("body missing %q", tc.wantBody)
			}
			for h := range rec.Header() {
				if strings.HasPrefix(strings.ToLower(h), "x-rift-") {
					t.Fatalf("unexpected Rift header %q leaked to %s", h, tc.name)
				}
			}
		})
	}
}

func TestRiftConfigLoadedOncePerRequest(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "rift-once-sub", "nl-once", 443, 1, `{"network":"tcp","security":"none"}`)

	var calls atomic.Int32
	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewSUBController(
		r.Group("/"),
		WithSUBPath("/sub/"),
		WithSUBRiftConfigLoader(func(context.Context) (RiftConfig, error) {
			calls.Add(1)
			return RiftConfig{AutoDetect: true, HideConfig: true}, nil
		}),
	)
	defer ctrl.Close()

	// Non-Rift request calls loader only once across enforceRiftAccessGate + ApplyCommonHeaders.
	reqPlain := httptest.NewRequest(http.MethodGet, "/sub/rift-once-sub", nil)
	reqPlain.Host = "sub.example.invalid"
	reqPlain.Header.Set("User-Agent", "v2rayNG/1.8.5")
	recPlain := httptest.NewRecorder()
	r.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("non-Rift request: status=%d loaderCalls=%d, want 200 and 1", recPlain.Code, calls.Load())
	}

	// Rift request also calls loader only once across enforceRiftAccessGate + ApplyCommonHeaders.
	calls.Store(0)
	reqRift := httptest.NewRequest(http.MethodGet, "/sub/rift-once-sub", nil)
	reqRift.Host = "sub.example.invalid"
	reqRift.Header.Set("User-Agent", "Rift/1.1.3")
	recRift := httptest.NewRecorder()
	r.ServeHTTP(recRift, reqRift)
	if recRift.Code != http.StatusOK || recRift.Header().Get("X-Rift-Hide-Config") != "true" || calls.Load() != 1 {
		t.Fatalf("Rift request: status=%d hdr=%q loaderCalls=%d, want 200/true/1", recRift.Code, recRift.Header().Get("X-Rift-Hide-Config"), calls.Load())
	}
}

func TestRiftSealedReplayRejectedBeforeHwidConsumption(t *testing.T) {
	_, privB64, err := rift.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	r, subID := initHwidSubRouter(t, 2, WithSUBRiftConfigLoader(staticRiftLoader(RiftConfig{
		AutoDetect:     true,
		SealedEnable:   true,
		Ed25519PrivKey: privB64,
	})))

	req1, _, _, _ := makeSealedTestRequest(t, "/sub/"+subID, nil)
	req1.Header.Set("X-HWID", "device-1")
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("initial sealed request status = %d, want 200", rec1.Code)
	}

	// Replaying the exact same sealed request with a forged X-HWID must fail 403 before consuming an HWID slot.
	reqReplay := req1.Clone(req1.Context())
	reqReplay.Header.Set("X-HWID", "attacker-device-2")
	recReplay := httptest.NewRecorder()
	r.ServeHTTP(recReplay, reqReplay)
	if recReplay.Code != http.StatusForbidden {
		t.Fatalf("replayed request with forged X-HWID status = %d, want 403", recReplay.Code)
	}

	var count int64
	if err := database.GetDB().Model(&model.ClientHwid{}).Where("sub_id = ?", subID).Count(&count).Error; err != nil {
		t.Fatalf("count client_hwids: %v", err)
	}
	if count != 1 {
		t.Fatalf("client_hwids rows after replay = %d, want 1 (replay must not register attacker device)", count)
	}
}
