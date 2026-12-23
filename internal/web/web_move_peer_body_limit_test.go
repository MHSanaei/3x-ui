package web

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/controller"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestInboundMovePeerAuthenticatedValidPayloadBoundary16MiB(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("move_peer_boundary")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	node := startContractNode(t)
	const token = "move-boundary-test"
	db := database.GetDB()
	if err := db.Create(&model.ApiToken{Name: token, Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: model.ApiScopeNodeAdmin}).Error; err != nil {
		t.Fatal(err)
	}
	r := node.srv.Config.Handler
	call := func(method, suffix, media string, raw []byte, compressed, enveloped bool) *httptest.ResponseRecorder {
		t.Helper()
		wire := raw
		if compressed {
			wire = wirecodec.Compress(raw)
		}
		req := httptest.NewRequest(method, runtime.InboundMovePeerPath+suffix, bytes.NewReader(wire))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", media)
		req.Header.Set("Accept", "application/json")
		if enveloped {
			req.Header.Set(wirecodec.HashHeader, wirecodec.Sha256Hex(raw))
		}
		if compressed {
			req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	identity := call(http.MethodGet, "/identity", "application/json", nil, false, false)
	var peer struct {
		Obj runtime.InboundMovePeerIdentity
	}
	if err := json.Unmarshal(identity.Body.Bytes(), &peer); err != nil || identity.Code != http.StatusOK || peer.Obj.GUID == "" {
		t.Fatalf("identity: %d %s (%v)", identity.Code, identity.Body, err)
	}
	coordinator := uuid.NewString()
	enrollment, err := json.Marshal(runtime.InboundMovePeerRequest{
		Peer: peer.Obj, CoordinatorGUID: coordinator, CoordinatorIncarnation: strings.Repeat("a", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := call(http.MethodPost, "/enroll", "application/json", enrollment, false, false); rec.Code != http.StatusOK {
		t.Fatalf("enrollment: %d %s", rec.Code, rec.Body)
	}
	for i, protobuf := range []bool{false, true} {
		name := "JSON"
		media := "application/json"
		if protobuf {
			name, media = "Protobuf", wirecodec.MediaTypeProtobuf
		}
		t.Run(name, func(t *testing.T) {
			tag := "move-boundary-" + uuid.NewString()
			request := runtime.InboundMovePeerRequest{
				Peer: peer.Obj, CoordinatorGUID: coordinator, CoordinatorIncarnation: strings.Repeat("a", 64),
				OperationID: uuid.NewString(), InboundID: i + 1, Epoch: 1, Role: inboundmove.Destination,
				Resource: "tag:" + tag, SnapshotDigest: strings.Repeat("b", 64), KeepDisabled: true,
			}
			initial, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			if rec := call(http.MethodPost, "/reserve", "application/json", initial, false, false); rec.Code != http.StatusOK {
				t.Fatalf("reserve: %d %s", rec.Code, rec.Body)
			}
			request.Step = string(inboundmove.StageDestination)
			payload := service.MoveStagePayload{Inbound: model.Inbound{
				Tag: tag, Port: 24500 + i, Protocol: model.VLESS, Settings: `{"decryption":"none","clients":[]}`, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: "{}",
			}}
			body := func(size int) []byte {
				t.Helper()
				pad := 0
				for range 4 {
					payload.Inbound.Remark = strings.Repeat("x", pad)
					stage, err := json.Marshal(payload)
					if err != nil {
						t.Fatal(err)
					}
					request.Stage, request.RequestDigest = stage, wirecodec.Sha256Hex(stage)
					var raw []byte
					if protobuf {
						raw, err = proto.Marshal(runtime.MovePeerRequestToProto(request))
					} else {
						raw, err = json.Marshal(request)
					}
					if err != nil {
						t.Fatal(err)
					}
					if len(raw) == size {
						return raw
					}
					pad += size - len(raw)
				}
				t.Fatalf("could not construct a valid stage of exactly %d bytes", size)
				return nil
			}
			limit := controller.MaxMovePeerBodyBytes
			oversized := body(limit + 1)
			for _, suffix := range []string{"/apply", "/preflight"} {
				rec := call(http.MethodPost, suffix, media, oversized, protobuf, true)
				if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), wirecodec.ConfigTooLargeCode) {
					t.Fatalf("%s >16 MiB: status=%d body=%s", suffix, rec.Code, rec.Body)
				}
			}
			exact := body(limit)
			rec := call(http.MethodPost, "/apply", media, exact, protobuf, true)
			var result struct{ Obj runtime.InboundMovePeerStatus }
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != http.StatusOK || result.Obj.LocalInboundID == 0 {
				t.Fatalf("valid exact-limit stage failed: %d %s (%v)", rec.Code, rec.Body, err)
			}
			var stored model.Inbound
			if err := db.First(&stored, result.Obj.LocalInboundID).Error; err != nil || stored.Enable || stored.Tag != tag || len(stored.Remark) != len(payload.Inbound.Remark) {
				t.Fatalf("valid stage did not persist a disabled inbound: %q, %t, %v", stored.Tag, stored.Enable, err)
			}
		})
	}
}

func TestPanelMaxBodyBytesExemptsMovePeerApplyAndPreflight(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.Use(panelMaxBodyBytesMiddleware())

	readAll := func(c *gin.Context) {
		n, err := io.Copy(io.Discard, c.Request.Body)
		if err != nil {
			c.String(http.StatusRequestEntityTooLarge, "body too large")
			return
		}
		c.String(http.StatusOK, "%d", n)
	}

	movePeerStagingPaths := []string{
		"/panel/api/inboundMovePeer/apply",
		"/custom/base/panel/api/inboundMovePeer/apply",
		"/panel/api/inboundMovePeer/preflight",
		"/custom/base/panel/api/inboundMovePeer/preflight",
	}
	otherExemptPaths := []string{
		"/panel/api/server/importDB",
		"/custom/base/panel/api/server/importDB",
	}
	cappedPaths := []string{
		"/panel/api/inboundMovePeer/reserve",
		"/panel/api/inboundMovePeer/status",
		"/panel/api/inboundMovePeer/apply/extra",
		"/panel/api/inboundMovePeer/preflight/extra",
		"/panel/api/inbounds/add",
	}

	largeEnvelope := middleware.ConfigEnvelopeMiddlewareWithLimit(controller.MaxMovePeerBodyBytes)
	for _, p := range movePeerStagingPaths {
		r.POST(p, largeEnvelope, readAll)
	}
	for _, p := range otherExemptPaths {
		r.POST(p, readAll)
	}
	standardEnvelope := middleware.ConfigEnvelopeMiddleware()
	for _, p := range cappedPaths {
		r.POST(p, standardEnvelope, readAll)
	}

	// 11 MiB exceeds the 10 MiB global cap and 8 MiB default envelope cap,
	// while staying below the 16 MiB move-peer staging limit.
	overGlobalCap := bytes.Repeat([]byte("a"), maxRequestBodyBytes+(1<<20))
	overGlobalHash := wirecodec.Sha256Hex(overGlobalCap)
	overGlobalZstd := wirecodec.Compress(overGlobalCap)

	for _, p := range append(append([]string{}, movePeerStagingPaths...), otherExemptPaths...) {
		t.Run("plain exempt "+p, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, p, bytes.NewReader(overGlobalCap))
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK || w.Body.String() != strconv.Itoa(len(overGlobalCap)) {
				t.Fatalf("POST %s got status=%d body=%q, want 200 with %d bytes", p, w.Code, w.Body.String(), len(overGlobalCap))
			}
		})
	}

	for _, p := range movePeerStagingPaths {
		t.Run("enveloped sha256 "+p, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, p, bytes.NewReader(overGlobalCap))
			req.Header.Set(wirecodec.HashHeader, overGlobalHash)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK || w.Body.String() != strconv.Itoa(len(overGlobalCap)) {
				t.Fatalf("POST %s with %s got status=%d body=%q, want 200 with %d bytes", p, wirecodec.HashHeader, w.Code, w.Body.String(), len(overGlobalCap))
			}
			if got := w.Header().Get(wirecodec.ConfigLimitHeader); got != strconv.Itoa(controller.MaxMovePeerBodyBytes) {
				t.Fatalf("%s = %q, want %d", wirecodec.ConfigLimitHeader, got, controller.MaxMovePeerBodyBytes)
			}
		})

		t.Run("enveloped zstd "+p, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, p, bytes.NewReader(overGlobalZstd))
			req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
			req.Header.Set(wirecodec.HashHeader, overGlobalHash)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK || w.Body.String() != strconv.Itoa(len(overGlobalCap)) {
				t.Fatalf("zstd POST %s got status=%d body=%q, want 200 with %d bytes", p, w.Code, w.Body.String(), len(overGlobalCap))
			}
		})
	}

	overMovePeerCap := bytes.Repeat([]byte("b"), controller.MaxMovePeerBodyBytes+1)
	overMovePeerHash := wirecodec.Sha256Hex(overMovePeerCap)
	overMovePeerZstd := wirecodec.Compress(overMovePeerCap)

	for _, tc := range []struct {
		name     string
		body     []byte
		encoding string
	}{
		{name: "raw over 16 MiB", body: overMovePeerCap},
		{name: "zstd over 16 MiB", body: overMovePeerZstd, encoding: wirecodec.EncodingZstd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/panel/api/inboundMovePeer/apply", bytes.NewReader(tc.body))
			if tc.encoding != "" {
				req.Header.Set("Content-Encoding", tc.encoding)
			}
			req.Header.Set(wirecodec.HashHeader, overMovePeerHash)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("POST > 16 MiB got status=%d body=%s, want 413", w.Code, w.Body.String())
			}
			var resp struct {
				Code       string `json:"code"`
				LimitBytes int    `json:"limitBytes"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode 413 response: %v (%s)", err, w.Body.String())
			}
			if resp.Code != wirecodec.ConfigTooLargeCode || resp.LimitBytes != controller.MaxMovePeerBodyBytes {
				t.Fatalf("413 body = %+v, want code=%q limitBytes=%d", resp, wirecodec.ConfigTooLargeCode, controller.MaxMovePeerBodyBytes)
			}
		})
	}

	for _, p := range cappedPaths {
		t.Run("capped "+p, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, p, bytes.NewReader(overGlobalCap))
			r.ServeHTTP(w, req)
			if w.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("POST %s with %d-byte body got status %d, want 413", p, len(overGlobalCap), w.Code)
			}
		})
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/inboundMovePeer/reserve", bytes.NewReader([]byte(`{"ok":true}`)))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("under-cap POST got status %d, want 200", w.Code)
	}
}
