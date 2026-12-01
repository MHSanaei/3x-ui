package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

func (a *InboundController) getInboundInfo(c *gin.Context) {
	user := session.GetLoginUser(c)
	if user == nil {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	id, idErr := strconv.Atoi(c.Param("id"))
	page, pageErr := strconv.Atoi(c.DefaultQuery("page", "1"))
	c.Header("Cache-Control", "no-store")
	if idErr != nil || pageErr != nil {
		jsonObj(c, nil, fmt.Errorf("invalid inbound info page"))
		return
	}
	result, err := a.inboundService.GetInboundInfo(c.Request.Context(), user.Id, id, page)
	jsonObj(c, result, err)
}

func (a *InboundController) exportInboundPeers(c *gin.Context) {
	user := session.GetLoginUser(c)
	if user == nil {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	c.Header("Cache-Control", "no-store")
	enc := json.NewEncoder(c.Writer)
	err = a.inboundService.WalkInboundPeerPages(c.Request.Context(), user.Id, id, func(page *service.InboundInfoPage) error {
		c.Header("Content-Type", "application/x-ndjson")
		if err := enc.Encode(page); err != nil {
			return err
		}
		c.Writer.Flush()
		return nil
	})
	if err == nil || c.Request.Context().Err() != nil {
		return
	}
	logger.Warning("inbound peer export failed:", err)
	if !c.Writer.Written() {
		c.Header("Content-Type", "")
		c.String(http.StatusBadRequest, "%s", I18nWeb(c, "somethingWentWrong"))
	}
}
