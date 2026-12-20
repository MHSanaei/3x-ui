package web

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/controller"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
)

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
