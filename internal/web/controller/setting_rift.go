package controller

import (
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/util/rift"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func (a *SettingController) regenerateRiftKey(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	pub, err := a.settingService.RegenerateRiftEd25519Keypair()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.settings.toasts.modifySettings"), err)
		return
	}
	jsonObj(c, service.RiftRegenerateKeyResult{PublicKey: pub}, nil)
}

func (a *SettingController) regenerateRiftAuthSecret(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if _, err := a.settingService.RegenerateRiftAuthSecret(); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.settings.toasts.modifySettings"), err)
		return
	}
	jsonObj(c, service.RiftRegenerateAuthSecretResult{HasAuthSecret: true}, nil)
}

type riftPreviewRequest struct {
	entity.AllSetting
}

func (a *SettingController) previewRiftHeaders(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req riftPreviewRequest
	if err := c.ShouldBind(&req); err != nil {
		pureJsonMsg(c, http.StatusOK, false, err.Error())
		return
	}

	if err := service.ValidateRiftPreviewFields(&req.AllSetting); err != nil {
		jsonObj(c, service.RiftPreviewResult{
			Valid:            false,
			Error:            err.Error(),
			Headers:          map[string]string{},
			DeliveryResolved: "error",
		}, nil)
		return
	}

	subPath := req.SubPath
	if subPath == "" {
		subPath = "/sub/"
	}
	sampleURL := "https://example.invalid" + strings.TrimRight(subPath, "/") + "/<subId>/rift-config"

	headers, compact, resolved, err := rift.ComputeHeaders(rift.HeaderSettings{
		ConfigDelivery:       req.SubRiftConfigDelivery,
		ConfigExternalURL:    req.SubRiftConfigExternalUrl,
		HideConfig:           req.SubRiftHideConfig,
		PingConcurrency:      req.SubRiftPingConcurrency,
		PingConcurrencyScope: req.SubRiftPingConcurrencyScope,
		Announce:             req.SubRiftAnnounce,
		AnnounceURL:          req.SubRiftAnnounceUrl,
		SupportURL:           req.SubRiftSupportUrl,
		WebPageURL:           req.SubRiftWebPageUrl,
		UpdateInterval:       req.SubRiftUpdateInterval,
		DefaultMode:          req.SubRiftDefaultMode,
		RoutingEnable:        req.SubRiftRoutingEnable,
		ConfigJSON:           req.SubRiftConfigJson,
		EmojiTriggers:        req.SubRiftEmojiTriggers,
	}, sampleURL)
	if err != nil {
		jsonObj(c, service.RiftPreviewResult{
			Valid:            false,
			Error:            err.Error(),
			Headers:          headers,
			DeliveryResolved: "error",
		}, nil)
		return
	}

	resp := service.RiftPreviewResult{
		Valid:            true,
		Headers:          headers,
		DeliveryResolved: resolved,
	}
	if len(compact) > 0 {
		resp.ConfigBytes = len(compact)
		resp.ConfigBase64Len = len("base64:" + base64.StdEncoding.EncodeToString(compact))
		resp.ConfigJSON = string(compact)
	}
	jsonObj(c, resp, nil)
}

type riftImportRoutingForm struct {
	Source string `json:"source" form:"source"`
}

func (a *SettingController) importRiftRouting(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var form riftImportRoutingForm
	if err := c.ShouldBind(&form); err != nil {
		pureJsonMsg(c, http.StatusOK, false, err.Error())
		return
	}
	res, err := rift.ImportRoutingSource(c.Request.Context(), form.Source)
	if err != nil {
		pureJsonMsg(c, http.StatusOK, false, err.Error())
		return
	}
	jsonObj(c, res, nil)
}

func (a *SettingController) getRiftNodeSuggestions(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	out, err := a.settingService.GetRiftNodeSuggestions()
	if err != nil {
		pureJsonMsg(c, http.StatusOK, false, err.Error())
		return
	}
	jsonObj(c, out, nil)
}
