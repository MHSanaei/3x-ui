package middleware

import (
	"bytes"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

// maxDecodedConfigBytes caps a decompressed request body (defense in depth on
// top of wirecodec's own ceiling).
const maxDecodedConfigBytes = wirecodec.MaxDecodedConfigBytes

// ConfigEnvelopeMiddleware advertises node envelope support on every response
// and, for requests that opt into the envelope, decompresses (zstd) and verifies
// the X-Config-Sha256 integrity hash before the body reaches the handler. A
// request carrying neither envelope header passes through untouched, so old
// panels and plain calls keep working (mixed-version safe).
func ConfigEnvelopeMiddleware(caps ...func() string) gin.HandlerFunc {
	return ConfigEnvelopeMiddlewareWithLimit(maxDecodedConfigBytes, caps...)
}

// ConfigEnvelopeMiddlewareWithLimit enforces a custom decoded body ceiling
// for node endpoints that accept payloads larger than MaxDecodedConfigBytes.
func ConfigEnvelopeMiddlewareWithLimit(maxBytes int, caps ...func() string) gin.HandlerFunc {
	if maxBytes <= 0 {
		maxBytes = maxDecodedConfigBytes
	}
	limitHeader := strconv.Itoa(maxBytes)
	return func(c *gin.Context) {
		advertised := wirecodec.NodeCaps
		if len(caps) > 0 && caps[0] != nil {
			advertised = caps[0]()
		}
		c.Header(wirecodec.CapsHeader, advertised)
		c.Header(wirecodec.ConfigLimitHeader, limitHeader)

		enc := c.GetHeader("Content-Encoding")
		sum := c.GetHeader(wirecodec.HashHeader)
		if enc != wirecodec.EncodingZstd && sum == "" {
			c.Next()
			return
		}

		// On the envelope path, zstd is the only encoding we understand. Reject any
		// other Content-Encoding rather than hashing/forwarding a still-encoded body
		// the downstream handler can't read.
		if enc != "" && enc != wirecodec.EncodingZstd {
			rejectConfigEnvelope(c, http.StatusUnsupportedMediaType, "CONFIG_UNSUPPORTED_ENCODING", maxBytes)
			return
		}

		// Safe methods carry no config: an envelope there is never legitimate, and read-only
		// (monitor) callers must not reach the decoder.
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
			rejectConfigEnvelope(c, http.StatusBadRequest, "CONFIG_UNSUPPORTED_METHOD", maxBytes)
			return
		}

		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, int64(maxBytes)+1))
		if err != nil {
			rejectConfigEnvelope(c, http.StatusBadRequest, "CONFIG_READ_FAILED", maxBytes)
			return
		}
		if len(raw) > maxBytes {
			rejectConfigEnvelope(c, http.StatusRequestEntityTooLarge, wirecodec.ConfigTooLargeCode, maxBytes)
			return
		}
		_ = c.Request.Body.Close()

		if enc == wirecodec.EncodingZstd {
			decoded, derr := wirecodec.Decompress(raw, maxBytes)
			if errors.Is(derr, wirecodec.ErrDecodedTooLarge) || (derr == nil && len(decoded) > maxBytes) {
				rejectConfigEnvelope(c, http.StatusRequestEntityTooLarge, wirecodec.ConfigTooLargeCode, maxBytes)
				return
			}
			if derr != nil {
				rejectConfigEnvelope(c, http.StatusBadRequest, "CONFIG_DECODE_FAILED", maxBytes)
				return
			}
			raw = decoded
			c.Request.Header.Del("Content-Encoding")
		}

		if sum != "" {
			got := wirecodec.Sha256Hex(raw)
			if subtle.ConstantTimeCompare([]byte(got), []byte(sum)) != 1 {
				rejectConfigEnvelope(c, http.StatusBadRequest, "CONFIG_HASH_MISMATCH", maxBytes)
				return
			}
		}

		c.Request.Body = io.NopCloser(bytes.NewReader(raw))
		c.Request.ContentLength = int64(len(raw))
		c.Next()
	}
}

func rejectConfigEnvelope(c *gin.Context, status int, code string, limitBytes int) {
	failure, _ := wirecodec.LookupConfigError(code, status)
	if c.GetBool("api_authed") && wirecodec.AcceptsProtobuf(c.GetHeader("Accept")) {
		env := &nodepb.Envelope{
			Success: false,
			Code:    code,
			Msg:     failure.Message,
		}
		if code == wirecodec.ConfigTooLargeCode {
			env.Obj = &nodepb.Envelope_ConfigTooLarge{
				ConfigTooLarge: &nodepb.ConfigTooLargeRejection{
					LimitBytes: int64(limitBytes),
				},
			}
		}
		if wire, err := proto.Marshal(env); err == nil {
			c.Writer.Header().Add("Vary", "Accept")
			c.Data(status, wirecodec.MediaTypeProtobuf, wire)
			c.Abort()
			return
		}
	}
	response := gin.H{"success": false, "code": code, "msg": failure.Message}
	if code == wirecodec.ConfigTooLargeCode {
		response["limitBytes"] = limitBytes
	}
	c.AbortWithStatusJSON(status, response)
}
