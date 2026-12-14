package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestDecodeDepletionEmails(t *testing.T) {
	t.Run("nil or empty body falls back without error", func(t *testing.T) {
		for _, body := range []struct {
			name string
			r    *bytes.Reader
		}{
			{"empty", bytes.NewReader(nil)},
			{"whitespace", bytes.NewReader([]byte("  \n\t "))},
		} {
			emails, fallback, reason := decodeDepletionEmails(body.r, maxDepletionPayloadBytes)
			if fallback || reason != "" || len(emails) != 0 {
				t.Fatalf("%s: got emails=%v fallback=%t reason=%q, want empty without fallback", body.name, emails, fallback, reason)
			}
		}
		emails, fallback, reason := decodeDepletionEmails(nil, maxDepletionPayloadBytes)
		if fallback || reason != "" || len(emails) != 0 {
			t.Fatalf("nil body: got emails=%v fallback=%t reason=%q", emails, fallback, reason)
		}
	})

	t.Run("valid json within limit returns exact email list", func(t *testing.T) {
		emails, fallback, reason := decodeDepletionEmails(strings.NewReader(`{"emails":["a@test","b@test"]}`), maxDepletionPayloadBytes)
		if fallback || reason != "" {
			t.Fatalf("unexpected fallback=%t reason=%q", fallback, reason)
		}
		if want := []string{"a@test", "b@test"}; !slices.Equal(emails, want) {
			t.Fatalf("emails = %v, want %v", emails, want)
		}
	})

	t.Run("oversized body discards partial emails and requests fallback", func(t *testing.T) {
		body := buildOversizedDepletionPayload(maxDepletionPayloadBytes, "served-in-tail@test")
		if int64(len(body)) <= maxDepletionPayloadBytes {
			t.Fatalf("test fixture size %d did not exceed limit %d", len(body), maxDepletionPayloadBytes)
		}
		emails, fallback, reason := decodeDepletionEmails(bytes.NewReader(body), maxDepletionPayloadBytes)
		if !fallback || !strings.Contains(reason, "exceeds") {
			t.Fatalf("oversized body: fallback=%t reason=%q, want fallback=true with exceeds reason", fallback, reason)
		}
		if len(emails) != 0 {
			t.Fatalf("oversized body returned partial email list of length %d, want nil/empty", len(emails))
		}
	})

	t.Run("malformed and truncated json discard partial list and request fallback", func(t *testing.T) {
		cases := []string{
			`{"emails":["unserved@test"`,
			`{"emails":123}`,
			`{"emails":["a@test"]} trailing`,
			`not-json`,
		}
		for _, tc := range cases {
			emails, fallback, reason := decodeDepletionEmails(strings.NewReader(tc), maxDepletionPayloadBytes)
			if !fallback || !strings.Contains(reason, "invalid json") {
				t.Fatalf("input %q: fallback=%t reason=%q, want fallback=true invalid json", tc, fallback, reason)
			}
			if len(emails) != 0 {
				t.Fatalf("input %q: returned partial emails %v, want nil/empty", tc, emails)
			}
		}
	})

	t.Run("read error requests fallback", func(t *testing.T) {
		emails, fallback, reason := decodeDepletionEmails(errReader{err: errors.New("boom")}, maxDepletionPayloadBytes)
		if !fallback || !strings.Contains(reason, "read body") || len(emails) != 0 {
			t.Fatalf("read error: emails=%v fallback=%t reason=%q", emails, fallback, reason)
		}
	})
}

func buildOversizedDepletionPayload(limit int64, tailEmail string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"emails":[`)
	for i := 0; int64(buf.Len()) <= limit+1024; i++ {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, `"unserved-padding-user-%06d@example.invalid"`, i)
	}
	fmt.Fprintf(&buf, `,%q]}`, tailEmail)
	return buf.Bytes()
}

func freeControllerTestPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func startControllerTestFakeXrayCore(t *testing.T, servedEmail string) *xray.Process {
	t.Helper()
	newHostTestDB(t)
	if tpl, err := (&service.SettingService{}).GetXrayConfigTemplate(); err == nil && strings.Contains(tpl, "62789") {
		updated := strings.Replace(tpl, "62789", strconv.Itoa(freeControllerTestPort(t)), 1)
		if err := database.GetDB().Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").Update("value", updated).Error; err != nil {
			t.Fatalf("set isolated API port: %v", err)
		}
		service.InvalidateSettingKey("xrayTemplateConfig")
	}

	binDir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binDir)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	script := testxray.CoreScript("26.10.21", true)
	if err := os.WriteFile(filepath.Join(binDir, xray.GetBinaryName()), []byte(script), 0o755); err != nil {
		t.Fatalf("write stub xray: %v", err)
	}

	client := model.Client{Email: servedEmail, Enable: true, ID: "00000000-0000-4000-8000-000000000099"}
	rawSettings, err := json.Marshal(map[string]any{"clients": []model.Client{client}, "decryption": "none"})
	if err != nil {
		t.Fatal(err)
	}
	inbound := &model.Inbound{
		UserId:         1,
		Tag:            "ctrl-depletion-vless",
		Port:           freeControllerTestPort(t),
		Enable:         true,
		Protocol:       model.VLESS,
		Settings:       string(rawSettings),
		StreamSettings: `{"network":"tcp"}`,
	}
	db := database.GetDB()
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&service.ClientService{}).SyncInbound(nil, inbound.Id, []model.Client{client}); err != nil {
		t.Fatal(err)
	}
	// Configure an ephemeral Xray API port so the fake core doesn't clash with default ports.
	apiPort := freeControllerTestPort(t)
	if err := db.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	tpl := fmt.Sprintf(`{"api":{"services":["HandlerService","LoggerService","StatsService"],"tag":"api"},"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"dokodemo-door","settings":{"address":"127.0.0.1"},"tag":"api"}],"outbounds":[{"protocol":"freedom","tag":"direct"}],"policy":{"levels":{"0":{"statsUserDownlink":true,"statsUserUplink":true}},"system":{"statsInboundDownlink":true,"statsInboundUplink":true}},"routing":{"rules":[{"inboundTag":["api"],"outboundTag":"api","type":"field"}]},"stats":{}}`, apiPort)
	if err := db.Create(&model.Setting{Key: "xrayTemplateConfig", Value: tpl}).Error; err != nil {
		t.Fatal(err)
	}

	xraySvc := &service.XrayService{}
	if err := xraySvc.RestartXray(true); err != nil {
		t.Fatalf("start fake core: %v", err)
	}
	t.Cleanup(func() {
		_ = xraySvc.StopXray()
	})
	proc := service.XrayProcess()
	if proc == nil || !proc.IsRunning() {
		t.Fatal("fake core did not start")
	}

	// Mark the client disabled in DB so a fresh core won't serve it.
	disabled := model.Client{Email: servedEmail, Enable: false, ID: client.ID}
	disabledSettings, err := json.Marshal(map[string]any{"clients": []model.Client{disabled}, "decryption": "none"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(inbound).Update("settings", string(disabledSettings)).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", servedEmail).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	return proc
}

const depletionRestartPath = "/panel/api/server/restartXrayService?reason=client_depletion"

func clientDepletionHandler() http.Handler {
	a := &ServerController{}
	engine := gin.New()
	engine.Use(middleware.DatabaseWork(service.BeginDatabaseWork))
	engine.POST("/panel/api/server/restartXrayService", a.restartXrayService)
	return engine
}

func requestClientDepletion(t *testing.T, body []byte) hostEnvelope {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, depletionRestartPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	clientDepletionHandler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var env hostEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v body=%s", err, w.Body.String())
	}
	return env
}

func postClientDepletionRestart(t *testing.T, body []byte) {
	t.Helper()
	env := requestClientDepletion(t, body)
	if !env.Success {
		t.Fatalf("restartXrayService failed: %s", env.Msg)
	}
}

func TestRestartXrayServiceClientDepletionPayloadBoundaries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stub xray binary is a shell script")
	}

	t.Run("valid json with only unserved email coalesces without restart", func(t *testing.T) {
		before := startControllerTestFakeXrayCore(t, "served-valid@test")
		postClientDepletionRestart(t, []byte(`{"emails":["never-served@test"]}`))
		if service.XrayProcess() != before {
			t.Fatal("valid depletion payload with only unserved email unexpectedly restarted core")
		}
	})

	t.Run("oversized payload above 1 MiB preserves session cutoff when served email is in truncated tail", func(t *testing.T) {
		const tailEmail = "served-tail-user@test"
		before := startControllerTestFakeXrayCore(t, tailEmail)
		oversized := buildOversizedDepletionPayload(maxDepletionPayloadBytes, tailEmail)

		postClientDepletionRestart(t, oversized)

		after := service.XrayProcess()
		if after == before || after == nil || !after.IsRunning() {
			t.Fatal("oversized depletion payload failed to replace running core and preserve session cutoff")
		}
	})

	t.Run("malformed truncated json preserves session cutoff instead of trusting partial prefix", func(t *testing.T) {
		before := startControllerTestFakeXrayCore(t, "served-malformed@test")
		postClientDepletionRestart(t, []byte(`{"emails":["unserved-prefix@test"`))

		after := service.XrayProcess()
		if after == before || after == nil || !after.IsRunning() {
			t.Fatal("malformed depletion payload failed to replace running core and preserve session cutoff")
		}
	})

	for _, name := range []string{"oversized", "malformed"} {
		t.Run("local restart covers "+name+" request", func(t *testing.T) {
			const email = "already-covered@test"
			before := startControllerTestFakeXrayCore(t, email)
			if err := (&service.XrayService{}).RestartXray(true); err != nil {
				t.Fatal(err)
			}
			after := service.XrayProcess()
			if after == before || after == nil || !after.IsRunning() {
				t.Fatal("local restart did not replace the old core")
			}
			body := []byte(`{"emails":["truncated"`)
			if name == "oversized" {
				body = buildOversizedDepletionPayload(maxDepletionPayloadBytes, email)
			}
			postClientDepletionRestart(t, body)
			if service.XrayProcess() != after {
				t.Fatal("fallback repeated a cutoff already covered by the local restart")
			}
		})
	}
}

func TestClientDepletionRetriesWithoutAcknowledgement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stub xray binary is a shell script")
	}

	for _, mode := range []string{"timeout", "lost acknowledgement"} {
		t.Run(mode, func(t *testing.T) {
			before := startControllerTestFakeXrayCore(t, "retry-depletion@test")
			db := database.GetDB()
			var template model.Setting
			if err := db.Where("key = ?", "xrayTemplateConfig").First(&template).Error; err != nil {
				t.Fatal(err)
			}
			validTemplate := template.Value
			if err := db.Model(&template).Update("value", "{").Error; err != nil {
				t.Fatal(err)
			}

			handler := clientDepletionHandler()
			response := make(chan *httptest.ResponseRecorder, 1)
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				response <- w
				if mode == "timeout" {
					<-r.Context().Done()
				}
				panic(http.ErrAbortHandler)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			body := []byte(`{"emails":["retry-depletion@test"]}`)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+depletionRestartPath, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			res, err := server.Client().Do(req)
			if err == nil {
				_ = res.Body.Close()
				t.Fatal("caller unexpectedly received a response")
			}
			if mode == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("caller error = %v, want deadline exceeded", err)
			}
			select {
			case w := <-response:
				var env hostEnvelope
				if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || env.Success {
					t.Fatalf("receiver should report a config-build failure: %s", w.Body.String())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("receiver did not finish handling the request")
			}
			if service.XrayProcess() != before {
				t.Fatal("failed config build replaced the running core")
			}

			if err := db.Model(&template).Update("value", validTemplate).Error; err != nil {
				t.Fatal(err)
			}
			(&service.XrayService{}).ApplyPendingRestart()
			after := service.XrayProcess()
			if after == before || after == nil || !after.IsRunning() {
				t.Fatal("receiver did not retry the cutoff after config recovery")
			}
			postClientDepletionRestart(t, body)
			(&service.XrayService{}).ApplyPendingRestart()
			if service.XrayProcess() != after {
				t.Fatal("caller retry or later tick repeated the cutoff")
			}
		})
	}
}

func TestDropDepletedSessionsEnvelopeCodes(t *testing.T) {
	engine, _ := newAPIAuthTestEngine(t)
	engine.POST("/panel/api/server/restartXrayService", new(ServerController).restartXrayService)
	token := "depletion-code-test"
	if err := database.GetDB().Create(&model.ApiToken{
		Name: token, Token: crypto.HashTokenSHA256(token), Scope: model.ApiScopeNodeSync, Enabled: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	guid, err := (&service.SettingService{}).GetPanelGuid()
	if err != nil || guid == "" {
		t.Fatalf("panel guid = %q, err = %v", guid, err)
	}

	postCtx := func(tb *testing.T, ctx context.Context, path, body string) (int, map[string]any) {
		tb.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		var decoded map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &decoded); err != nil {
			tb.Fatalf("decode response %q: %v", w.Body.String(), err)
		}
		return w.Code, decoded
	}

	t.Run("invalid_payload_has_no_classified_code", func(t *testing.T) {
		status, env := postCtx(t, t.Context(), "/panel/api/server/dropDepletedSessions", `{"guid":"`+guid+`","emails":[]}`)
		if status != http.StatusOK || env["success"] != false || env["code"] != nil {
			t.Fatalf("unexpected envelope: status=%d body=%v", status, env)
		}
	})

	t.Run("guid_mismatch_has_no_classified_code", func(t *testing.T) {
		status, env := postCtx(t, t.Context(), "/panel/api/server/dropDepletedSessions", `{"guid":"wrong-guid","emails":["a@example.test"]}`)
		if status != http.StatusOK || env["success"] != false || env["code"] != nil {
			t.Fatalf("unexpected envelope: status=%d body=%v", status, env)
		}
	})

	t.Run("canceled_request_context_rejected_without_acknowledgement", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		status, env := postCtx(t, ctx, "/panel/api/server/dropDepletedSessions", fmt.Sprintf(`{"guid":%q,"emails":["a@example.test"]}`, guid))
		if status != http.StatusOK || env["success"] != false || env["code"] != nil {
			t.Fatalf("canceled strict cutoff envelope = status %d %v, want failure without classified code", status, env)
		}
		// Legacy client_depletion entry point also honors request cancellation without false acknowledgement.
		status, env = postCtx(t, ctx, "/panel/api/server/restartXrayService?reason=client_depletion", `{"emails":["a@example.test"]}`)
		if status != http.StatusOK || env["success"] != false || env["code"] != nil {
			t.Fatalf("canceled legacy depletion envelope = status %d %v, want failure without classified code", status, env)
		}
	})

	t.Run("old_master_parses_busy_and_pending_envelopes_as_failure", func(t *testing.T) {
		for _, code := range []string{wirecodec.DepletionDesiredStatePendingCode, wirecodec.DepletionReceiverBusyCode} {
			raw := fmt.Sprintf(`{"success":false,"msg":"retryable","obj":null,"code":%q}`, code)
			var oldMasterEnv struct {
				Success bool   `json:"success"`
				Msg     string `json:"msg"`
			}
			if err := json.Unmarshal([]byte(raw), &oldMasterEnv); err != nil || oldMasterEnv.Success {
				t.Fatalf("old master misread %s as success: %+v (%v)", code, oldMasterEnv, err)
			}
		}
	})

	t.Run("active_client_emits_pending_code_and_disabled_succeeds", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fake xray core script requires POSIX shell")
		}
		binDir := t.TempDir()
		t.Setenv("XUI_BIN_FOLDER", binDir)
		t.Setenv("XUI_LOG_FOLDER", t.TempDir())
		if err := os.WriteFile(filepath.Join(binDir, xray.GetBinaryName()), []byte(testxray.CoreScript("26.10.21", true)), 0o755); err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		apiPort := freeControllerTestPort(t)
		if err := db.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").Delete(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
		tpl := fmt.Sprintf(`{"api":{"services":["HandlerService","LoggerService","StatsService"],"tag":"api"},"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"dokodemo-door","settings":{"address":"127.0.0.1"},"tag":"api"}],"outbounds":[{"protocol":"freedom","tag":"direct"}],"policy":{"levels":{"0":{"statsUserDownlink":true,"statsUserUplink":true}},"system":{"statsInboundDownlink":true,"statsInboundUplink":true}},"routing":{"rules":[{"inboundTag":["api"],"outboundTag":"api","type":"field"}]},"stats":{}}`, apiPort)
		if err := db.Create(&model.Setting{Key: "xrayTemplateConfig", Value: tpl}).Error; err != nil {
			t.Fatal(err)
		}

		const email = "still-active@example.test"
		client := model.Client{Email: email, Enable: true, ID: "00000000-0000-4000-8000-000000000201"}
		settingsRaw, _ := json.Marshal(map[string]any{"clients": []model.Client{client}, "decryption": "none"})
		ib := &model.Inbound{
			UserId: 1, Tag: "ctrl-depletion", Port: freeControllerTestPort(t), Enable: true, Protocol: model.VLESS,
			Settings: string(settingsRaw), StreamSettings: `{"network":"tcp"}`,
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&service.ClientService{}).SyncInbound(nil, ib.Id, []model.Client{client}); err != nil {
			t.Fatal(err)
		}
		xraySvc := &service.XrayService{}
		if err := xraySvc.RestartXray(true); err != nil {
			t.Fatalf("start fake core: %v", err)
		}
		t.Cleanup(func() { _ = xraySvc.StopXray() })
		before := service.XrayProcess()
		if before == nil || !before.IsRunning() {
			t.Fatal("fake core did not start")
		}

		status, env := postCtx(t, t.Context(), "/panel/api/server/dropDepletedSessions", fmt.Sprintf(`{"guid":%q,"emails":[%q]}`, guid, email))
		if status != http.StatusOK || env["success"] != false || env["code"] != wirecodec.DepletionDesiredStatePendingCode {
			t.Fatalf("pending response = status %d %v, want code %s", status, env, wirecodec.DepletionDesiredStatePendingCode)
		}
		if service.XrayProcess() != before {
			t.Fatal("pending cutoff unexpectedly replaced running core")
		}

		client.Enable = false
		disabledRaw, _ := json.Marshal(map[string]any{"clients": []model.Client{client}, "decryption": "none"})
		if err := db.Model(ib).Update("settings", string(disabledRaw)).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}

		status, env = postCtx(t, t.Context(), "/panel/api/server/dropDepletedSessions", fmt.Sprintf(`{"guid":%q,"emails":[%q]}`, guid, email))
		if status != http.StatusOK || env["success"] != true || env["code"] != nil {
			t.Fatalf("confirmed response = status %d %v, want success without code", status, env)
		}
		after := service.XrayProcess()
		if after == before || after == nil || !after.IsRunning() {
			t.Fatal("confirmed cutoff did not replace running core")
		}
	})
}
