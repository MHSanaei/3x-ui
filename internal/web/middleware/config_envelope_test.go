package middleware

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

func envelopeTestEngine(t *testing.T, onHandler func()) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(ConfigEnvelopeMiddleware())
	engine.POST("/echo", func(c *gin.Context) {
		if onHandler != nil {
			onHandler()
		}
		b, _ := io.ReadAll(c.Request.Body)
		c.String(http.StatusOK, "%s", string(b))
	})
	return engine
}

func TestConfigEnvelope_DecompressesAndVerifies(t *testing.T) {
	engine := envelopeTestEngine(t, nil)

	orig := []byte(strings.Repeat("payload-", 200))
	packed := wirecodec.Compress(orig)
	req := httptest.NewRequest(http.MethodPost, "/echo", bytes.NewReader(packed))
	req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
	req.Header.Set(wirecodec.HashHeader, wirecodec.Sha256Hex(orig))
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if w.Body.String() != string(orig) {
		t.Fatal("handler did not receive the decompressed body")
	}
	if !strings.Contains(w.Header().Get(wirecodec.CapsHeader), wirecodec.CapZstd) {
		t.Fatal("response must advertise the zstd capability")
	}
}

func TestConfigEnvelope_RejectsInvalidEnvelope(t *testing.T) {
	raw := []byte("the-real-config")
	for _, tc := range []struct {
		name, code     string
		body           []byte
		encoding, hash string
	}{
		{"raw wrong hash", "CONFIG_HASH_MISMATCH", raw, "", wirecodec.Sha256Hex([]byte("different"))},
		{"zstd wrong hash", "CONFIG_HASH_MISMATCH", wirecodec.Compress(raw), wirecodec.EncodingZstd, wirecodec.Sha256Hex([]byte("different"))},
		{"malformed frame", "CONFIG_DECODE_FAILED", raw, wirecodec.EncodingZstd, wirecodec.Sha256Hex(raw)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			router := envelopeTestEngine(t, func() { called = true })
			req := httptest.NewRequest(http.MethodPost, "/echo", bytes.NewReader(tc.body))
			req.Header.Set("Content-Encoding", tc.encoding)
			req.Header.Set(wirecodec.HashHeader, tc.hash)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest || called || !strings.Contains(w.Body.String(), tc.code) {
				t.Fatalf("invalid envelope status=%d called=%t body=%s", w.Code, called, w.Body)
			}
		})
	}
}

func TestConfigEnvelope_PlainPassesThrough(t *testing.T) {
	engine := envelopeTestEngine(t, nil)

	req := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader("plain=body"))
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusOK || w.Body.String() != "plain=body" {
		t.Fatalf("a request with no envelope headers must pass through unchanged: code=%d body=%q", w.Code, w.Body.String())
	}
}

// A read-only (monitor) token reaches GET routes only; an envelope never rides on one, so
// it must not make the panel buffer and decode a body there.
func TestConfigEnvelope_RefusesAnEnvelopeOnASafeMethod(t *testing.T) {
	called := false
	engine := envelopeTestEngine(t, nil)
	engine.GET("/status", func(c *gin.Context) { called = true })
	body := bytes.Repeat([]byte("A"), 1<<20)
	req := httptest.NewRequest(http.MethodGet, "/status", bytes.NewReader(wirecodec.Compress(body)))
	req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || called {
		t.Fatalf("GET with an envelope = %d (handler called %v), want 400 before the handler", w.Code, called)
	}
}

// The router-wide body cap does not cover every route, so the envelope reads at most
// what it would accept once decoded.
func TestConfigEnvelope_CapsTheRawBody(t *testing.T) {
	called := false
	engine := envelopeTestEngine(t, func() { called = true })
	body := bytes.Repeat([]byte("A"), maxDecodedConfigBytes+1)
	req := httptest.NewRequest(http.MethodPost, "/echo", bytes.NewReader(body))
	req.Header.Set(wirecodec.HashHeader, wirecodec.Sha256Hex(body))
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge || called {
		t.Fatalf("oversized envelope body = %d (handler called %v), want 413", w.Code, called)
	}
}

func TestIncidentEnvelopeSizes(t *testing.T) {
	for _, n := range []int{7405037, maxDecodedConfigBytes, maxDecodedConfigBytes + 1, 8830738} {
		for _, compressed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/zstd=%t", n, compressed), func(t *testing.T) {
				raw := []byte("settings=" + strings.Repeat("a", n-len("settings=")))
				body := raw
				if compressed {
					body = wirecodec.Compress(raw)
				}
				req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
				req.Header.Set(wirecodec.HashHeader, wirecodec.Sha256Hex(raw))
				if compressed {
					req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
				}
				called := false
				router := gin.New()
				router.Use(ConfigEnvelopeMiddleware())
				router.POST("/", func(c *gin.Context) {
					called = true
					if c.Request.ContentLength != int64(n) {
						t.Errorf("handler decoded length = %d, want %d", c.Request.ContentLength, n)
					}
					c.Status(http.StatusOK)
				})
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				want := http.StatusOK
				if n > maxDecodedConfigBytes {
					want = http.StatusRequestEntityTooLarge
				}
				if w.Code != want || called != (want == http.StatusOK) {
					t.Fatalf("status=%d, handler called=%t, want status=%d", w.Code, called, want)
				}
				if got := w.Header().Get(wirecodec.ConfigLimitHeader); got != strconv.Itoa(maxDecodedConfigBytes) {
					t.Fatalf("advertised limit = %q, want %d", got, maxDecodedConfigBytes)
				}
				if want == http.StatusRequestEntityTooLarge {
					var rejection struct {
						Success *bool  `json:"success"`
						Code    string `json:"code"`
						Limit   int    `json:"limitBytes"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &rejection); err != nil || rejection.Success == nil ||
						*rejection.Success || rejection.Code != wirecodec.ConfigTooLargeCode || rejection.Limit != maxDecodedConfigBytes {
						t.Fatalf("unexpected rejection: %s (%v)", w.Body.String(), err)
					}
				}
			})
		}
	}
}

func TestConfigEnvelopeWithLimit(t *testing.T) {
	const customLimit = 16 << 20
	for _, n := range []int{11 << 20, customLimit, customLimit + 1} {
		for _, compressed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/zstd=%t", n, compressed), func(t *testing.T) {
				raw := bytes.Repeat([]byte("m"), n)
				body := raw
				if compressed {
					body = wirecodec.Compress(raw)
				}
				req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
				req.Header.Set(wirecodec.HashHeader, wirecodec.Sha256Hex(raw))
				if compressed {
					req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
				}
				called := false
				router := gin.New()
				router.Use(ConfigEnvelopeMiddlewareWithLimit(customLimit))
				router.POST("/", func(c *gin.Context) {
					called = true
					if c.Request.ContentLength != int64(n) {
						t.Errorf("handler decoded length = %d, want %d", c.Request.ContentLength, n)
					}
					c.Status(http.StatusOK)
				})
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				want := http.StatusOK
				if n > customLimit {
					want = http.StatusRequestEntityTooLarge
				}
				if w.Code != want || called != (want == http.StatusOK) {
					t.Fatalf("status=%d, handler called=%t, want status=%d", w.Code, called, want)
				}
				if got := w.Header().Get(wirecodec.ConfigLimitHeader); got != strconv.Itoa(customLimit) {
					t.Fatalf("advertised limit = %q, want %d", got, customLimit)
				}
				if want == http.StatusRequestEntityTooLarge {
					var rejection struct {
						Code  string `json:"code"`
						Limit int    `json:"limitBytes"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &rejection); err != nil ||
						rejection.Code != wirecodec.ConfigTooLargeCode || rejection.Limit != customLimit {
						t.Fatalf("unexpected rejection: %s (%v)", w.Body.String(), err)
					}
				}
			})
		}
	}
}
