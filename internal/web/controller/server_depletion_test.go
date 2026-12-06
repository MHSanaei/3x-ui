package controller

import (
	"bytes"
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
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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

	binDir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binDir)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	script := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n  echo \"Xray 26.10.21 (Xray, Penetrates Everything.)\"\n  exit 0\nfi\ntrap 'exit 0' TERM INT\nwhile :; do sleep 1; done\n"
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

func postClientDepletionRestart(t *testing.T, body []byte) hostEnvelope {
	t.Helper()
	a := &ServerController{}
	engine := gin.New()
	engine.Use(middleware.DatabaseWork(service.BeginDatabaseWork))
	engine.POST("/panel/api/server/restartXrayService", a.restartXrayService)

	req := httptest.NewRequest(http.MethodPost, "/panel/api/server/restartXrayService?reason=client_depletion", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var env hostEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v body=%s", err, w.Body.String())
	}
	if !env.Success {
		t.Fatalf("restartXrayService failed: %s", env.Msg)
	}
	return env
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
}
