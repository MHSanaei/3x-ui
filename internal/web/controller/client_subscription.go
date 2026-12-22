package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

var errSubscriptionUnavailable = errors.New("subscription server is unavailable")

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

// downloadSubscription renders a subscription through the panel origin on the
// active subscription server, avoiding cross-origin and mixed-content blocks.
func (a *ClientController) downloadSubscription(c *gin.Context) {
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")

	subId := c.Param("subId")
	if !service.SubIDValid(subId) {
		jsonMsg(c, "", errors.New("invalid subscription id"))
		return
	}

	format, err := parseSubscriptionFormat(c.DefaultQuery("format", string(subscriptionFormatStandard)))
	if err != nil {
		jsonMsg(c, "", err)
		return
	}

	subEnable, err := a.settingService.GetSubEnable()
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	if !subEnable {
		jsonMsg(c, "", errSubscriptionUnavailable)
		return
	}

	renderer, ok := global.GetSubServer().(subscriptionDownloadRenderer)
	if !ok || renderer == nil {
		jsonMsg(c, "", errSubscriptionUnavailable)
		return
	}

	publicOrigin, err := a.subscriptionPublicOrigin(c, format)
	if err != nil {
		jsonMsg(c, "", err)
		return
	}

	content, err := renderer.RenderSubscriptionDownload(c.Request.Context(), subId, string(format), publicOrigin)
	if err != nil {
		jsonMsg(c, "", err)
		return
	}

	jsonObj(c, subscriptionPayload{Content: content}, nil)
}

func parseSubscriptionFormat(raw string) (subscriptionFormat, error) {
	format := subscriptionFormat(strings.ToLower(strings.TrimSpace(raw)))
	switch format {
	case subscriptionFormatStandard, subscriptionFormatJSON, subscriptionFormatClash:
		return format, nil
	default:
		return "", fmt.Errorf("unsupported subscription format: %s", format)
	}
}

// subscriptionConfiguredURI returns the operator's advertised URI for format.
func (a *ClientController) subscriptionConfiguredURI(format subscriptionFormat) (string, error) {
	switch format {
	case subscriptionFormatJSON:
		return a.settingService.GetSubJsonURI()
	case subscriptionFormatClash:
		return a.settingService.GetSubClashURI()
	default:
		return a.settingService.GetSubURI()
	}
}

// subscriptionPublicOrigin resolves the advertised origin used to render links;
// it is never dialed.
func (a *ClientController) subscriptionPublicOrigin(c *gin.Context, format subscriptionFormat) (string, error) {
	configuredURI, err := a.subscriptionConfiguredURI(format)
	if err != nil {
		return "", err
	}
	if configuredURI = strings.TrimSpace(configuredURI); configuredURI != "" {
		if parsed, parseErr := url.Parse(configuredURI); parseErr == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
			return parsed.String(), nil
		}
	}
	return a.settingService.BuildSubURIBase(resolveHost(c)), nil
}
