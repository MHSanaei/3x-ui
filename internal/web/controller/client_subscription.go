package controller

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/sub"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// subscriptionFormat names the payload variants the panel offers for download.
type subscriptionFormat string

const (
	subscriptionFormatStandard subscriptionFormat = "standard"
	subscriptionFormatJSON     subscriptionFormat = "json"
	subscriptionFormatClash    subscriptionFormat = "clash"
)

// subscriptionPayload carries the rendered body back to the browser.
type subscriptionPayload struct {
	Content string `json:"content" example:"c3Vic2NyaXB0aW9u"`
}

// subscriptionDownloadRenderer matches the active sub.Server download method.
type subscriptionDownloadRenderer interface {
	RenderSubscriptionDownload(ctx context.Context, subID, format, publicOrigin string) (string, error)
}

type subscriptionRequestDownloadRenderer interface {
	RenderSubscriptionDownloadForRequest(ctx context.Context, subID, format, configuredURI, requestHost string) (string, error)
}

// downloadSubscription renders a subscription through the panel origin on the
// active subscription server, avoiding cross-origin and mixed-content blocks.
func (a *ClientController) downloadSubscription(c *gin.Context) {
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")

	ctx := c.Request.Context()
	subId := c.Param("subId")
	if !service.SubIDValid(subId) {
		writeSubscriptionDownloadError(c, sub.ErrSubscriptionInvalidID)
		return
	}

	format, err := parseSubscriptionFormat(c.DefaultQuery("format", string(subscriptionFormatStandard)))
	if err != nil {
		writeSubscriptionDownloadError(c, err)
		return
	}

	subEnable, err := a.settingService.GetSubEnableWithContext(ctx)
	if err != nil {
		writeSubscriptionDownloadError(c, err)
		return
	}
	if !subEnable {
		writeSubscriptionDownloadError(c, sub.ErrSubscriptionUnavailable)
		return
	}

	renderer, ok := global.GetSubServer().(subscriptionDownloadRenderer)
	if !ok || renderer == nil {
		writeSubscriptionDownloadError(c, sub.ErrSubscriptionUnavailable)
		return
	}

	configuredURI, requestHost, err := a.subscriptionDownloadTarget(ctx, c, format)
	if err != nil {
		writeSubscriptionDownloadError(c, err)
		return
	}

	var content string
	if direct, ok := renderer.(subscriptionRequestDownloadRenderer); ok {
		content, err = direct.RenderSubscriptionDownloadForRequest(ctx, subId, string(format), configuredURI, requestHost)
	} else {
		publicOrigin := configuredURI
		if strings.TrimSpace(publicOrigin) == "" {
			publicOrigin = a.settingService.BuildSubURIBase(requestHost)
		}
		content, err = renderer.RenderSubscriptionDownload(ctx, subId, string(format), publicOrigin)
	}
	if err != nil {
		writeSubscriptionDownloadError(c, err)
		return
	}

	c.JSON(http.StatusOK, entity.Msg{Success: true, Msg: "", Obj: subscriptionPayload{Content: content}})
}

func writeSubscriptionDownloadError(c *gin.Context, err error) {
	if msg, expected := safeSubscriptionDownloadError(err); expected {
		c.JSON(http.StatusOK, entity.Msg{Success: false, Msg: msg, Obj: nil})
		return
	}
	logger.Warningf("subscription download failed: %T", err)
	c.JSON(http.StatusOK, entity.Msg{Success: false, Msg: I18nWeb(c, "somethingWentWrong"), Obj: nil})
}

func safeSubscriptionDownloadError(err error) (string, bool) {
	switch {
	case errors.Is(err, sub.ErrSubscriptionUnavailable):
		return sub.ErrSubscriptionUnavailable.Error(), true
	case errors.Is(err, sub.ErrSubscriptionJSONDisabled):
		return sub.ErrSubscriptionJSONDisabled.Error(), true
	case errors.Is(err, sub.ErrSubscriptionClashDisabled):
		return sub.ErrSubscriptionClashDisabled.Error(), true
	case errors.Is(err, sub.ErrSubscriptionNotFound):
		return sub.ErrSubscriptionNotFound.Error(), true
	case errors.Is(err, sub.ErrSubscriptionPayloadTooLarge):
		return sub.ErrSubscriptionPayloadTooLarge.Error(), true
	case errors.Is(err, sub.ErrSubscriptionHWIDBlocked):
		return sub.ErrSubscriptionHWIDBlocked.Error(), true
	case errors.Is(err, sub.ErrSubscriptionHWIDRequired):
		return sub.ErrSubscriptionHWIDRequired.Error(), true
	case errors.Is(err, sub.ErrSubscriptionHWIDLimit):
		return sub.ErrSubscriptionHWIDLimit.Error(), true
	case errors.Is(err, sub.ErrSubscriptionHWIDDenied):
		return sub.ErrSubscriptionHWIDDenied.Error(), true
	case errors.Is(err, sub.ErrSubscriptionInvalidID):
		return "invalid subscription id", true
	case errors.Is(err, sub.ErrSubscriptionInvalidFormat):
		return "unsupported subscription format", true
	case errors.Is(err, sub.ErrSubscriptionInvalidOrigin):
		return "subscription download configuration is invalid", true
	default:
		return "", false
	}
}

func parseSubscriptionFormat(raw string) (subscriptionFormat, error) {
	format := subscriptionFormat(strings.ToLower(strings.TrimSpace(raw)))
	switch format {
	case subscriptionFormatStandard, subscriptionFormatJSON, subscriptionFormatClash:
		return format, nil
	default:
		return "", sub.ErrSubscriptionInvalidFormat
	}
}

// subscriptionConfiguredURI returns the operator's advertised URI for format.
func (a *ClientController) subscriptionConfiguredURI(ctx context.Context, format subscriptionFormat) (string, error) {
	switch format {
	case subscriptionFormatJSON:
		return a.settingService.GetSubJsonURIWithContext(ctx)
	case subscriptionFormatClash:
		return a.settingService.GetSubClashURIWithContext(ctx)
	default:
		return a.settingService.GetSubURIWithContext(ctx)
	}
}

// subscriptionDownloadTarget keeps an explicit configured per-format URI separate
// from the request-derived host used by ordinary subscription rendering.
func (a *ClientController) subscriptionDownloadTarget(ctx context.Context, c *gin.Context, format subscriptionFormat) (configuredURI, requestHost string, err error) {
	configuredURI, err = a.subscriptionConfiguredURI(ctx, format)
	if err != nil {
		return "", "", err
	}
	if configuredURI = strings.TrimSpace(configuredURI); configuredURI != "" {
		parsed, parseErr := url.Parse(configuredURI)
		if parseErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil {
			return "", "", sub.ErrSubscriptionInvalidOrigin
		}
		return parsed.String(), "", nil
	}
	requestHost, err = resolveHostWithContext(c, ctx)
	if err != nil {
		return "", "", err
	}
	return "", requestHost, nil
}
