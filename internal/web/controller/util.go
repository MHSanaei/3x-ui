package controller

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/clientip"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"

	"github.com/gin-gonic/gin"
)

// getRemoteIp is the request's client address, the identity the login limiter keys on.
func getRemoteIp(c *gin.Context) string {
	return clientip.Resolve(c.Request.RemoteAddr, c.GetHeader("X-Real-IP"), c.GetHeader("X-Forwarded-For"), trustedProxyCIDRs())
}

func isTrustedForwardedRequest(c *gin.Context) bool {
	remoteIP, ok := clientip.Parse(c.Request.RemoteAddr)
	return ok && clientip.Trusted(remoteIP, trustedProxyCIDRs())
}

func isTrustedForwardedRequestWithContext(c *gin.Context, ctx context.Context) bool {
	remoteIP, ok := clientip.Parse(c.Request.RemoteAddr)
	if !ok {
		return false
	}
	trusted, err := trustedProxyCIDRsWithContext(ctx)
	if err != nil {
		return false
	}
	return clientip.Trusted(remoteIP, trusted)
}

func trustedProxyCIDRs() (trusted string) {
	trusted = service.DefaultTrustedProxyCIDRs
	defer func() {
		_ = recover()
	}()
	settingService := service.SettingService{}
	if value, err := settingService.GetTrustedProxyCIDRs(); err == nil && strings.TrimSpace(value) != "" {
		trusted = value
	}
	return trusted
}

func trustedProxyCIDRsWithContext(ctx context.Context) (string, error) {
	if ctx == nil {
		return trustedProxyCIDRs(), nil
	}
	settingService := service.SettingService{}
	value, err := settingService.GetTrustedProxyCIDRsWithContext(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(value) != "" {
		return value, nil
	}
	return service.DefaultTrustedProxyCIDRs, nil
}

// jsonMsg sends a JSON response with a message and error status.
func jsonMsg(c *gin.Context, msg string, err error) {
	jsonMsgObj(c, msg, nil, err)
}

// jsonObj sends a JSON response with an object and error status.
func jsonObj(c *gin.Context, obj any, err error) {
	jsonMsgObj(c, "", obj, err)
}

func requestErrorContext(c *gin.Context) string {
	handler, loc := callerOutsideUtil()
	return fmt.Sprintf("[%s %s handler=%s %s]", c.Request.Method, c.Request.URL.Path, handler, loc)
}

func callerOutsideUtil() (string, string) {
	var pcs [12]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		base := filepath.Base(frame.File)
		if base != "util.go" && base != "node_pb.go" {
			name := frame.Function
			if idx := strings.LastIndex(name, "/"); idx >= 0 {
				name = name[idx+1:]
			}
			return name, fmt.Sprintf("%s:%d", base, frame.Line)
		}
		if !more {
			break
		}
	}
	return "unknown", "unknown"
}

func formatMsgEnvelope(c *gin.Context, msg string, err error) (bool, string) {
	if err == nil {
		return true, msg
	}
	ctx := requestErrorContext(c)
	fail := I18nWeb(c, "fail")
	errStr := err.Error()
	if errStr != "" {
		logger.Warningf("%s %s %s: %v", ctx, msg, fail, err)
		return false, msg + " (" + errStr + ")"
	}
	if msg != "" {
		logger.Warningf("%s %s %s", ctx, msg, fail)
		return false, msg
	}
	out := I18nWeb(c, "somethingWentWrong")
	logger.Warningf("%s %s %s", ctx, out, fail)
	return false, out
}

// jsonMsgObj sends a JSON response with a message, object, and error status.
func jsonMsgObj(c *gin.Context, msg string, obj any, err error) {
	success, outMsg := formatMsgEnvelope(c, msg, err)
	if obj == nil && wantsProtobufResponse(c) {
		writeProtoEnvelope(c, http.StatusOK, &nodepb.Envelope{
			Success: success,
			Msg:     outMsg,
		})
		return
	}
	c.JSON(http.StatusOK, entity.Msg{
		Success: success,
		Msg:     outMsg,
		Obj:     obj,
	})
}

// pureJsonMsg sends a pure JSON message response with custom status code.
func pureJsonMsg(c *gin.Context, statusCode int, success bool, msg string) {
	c.JSON(statusCode, entity.Msg{
		Success: success,
		Msg:     msg,
	})
}

// isAjax checks if the request is an AJAX request.
func isAjax(c *gin.Context) bool {
	return c.GetHeader("X-Requested-With") == "XMLHttpRequest"
}
