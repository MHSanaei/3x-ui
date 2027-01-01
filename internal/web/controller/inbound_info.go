package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inbounddetails"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

const (
	inboundPeerExportRoute = "/:id/peerExport"
	peerExportWriterKey    = "inboundPeerExportResponseController"
	peerExportWriteTimeout = 30 * time.Second
)

// CaptureInboundPeerExportWriter preserves access to the transport's deadlines.
// Register it before gzip, whose writer does not expose the underlying writer.
func CaptureInboundPeerExportWriter(basePath string) gin.HandlerFunc {
	route := strings.TrimRight(basePath, "/") + "/panel/api/inbounds" + inboundPeerExportRoute
	return func(c *gin.Context) {
		if c.FullPath() == route {
			c.Set(peerExportWriterKey, http.NewResponseController(c.Writer))
		}
	}
}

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
	result, err := a.inboundService.GetInboundInfo(c.Request.Context(), resolveHost(c), user.Id, id, page)
	jsonObj(c, result, err)
}

func (a *InboundController) getInboundBadgeClients(c *gin.Context) {
	user := session.GetLoginUser(c)
	if user == nil {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	c.Header("Cache-Control", "no-store")
	id, idErr := strconv.Atoi(c.Param("id"))
	query, err := inbounddetails.Parse(c.Query("category"), c.Query("page"), c.Query("pageSize"), c.Query("revision"))
	if idErr != nil || id <= 0 || err != nil {
		jsonObj(c, nil, fmt.Errorf("invalid inbound badge query"))
		return
	}
	result, err := a.inboundService.GetInboundBadgeClients(c.Request.Context(), user.Id, id, query)
	jsonObj(c, result, err)
}

func (a *InboundController) getMixedProxyLinks(c *gin.Context) {
	// The links carry every account's password; a refusal is not cached either.
	c.Header("Cache-Control", "no-store")
	user := session.GetLoginUser(c)
	if user == nil {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), fmt.Errorf("invalid inbound id"))
		return
	}
	links, err := a.inboundService.GetMixedProxyLinks(resolveHost(c), user.Id, id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), err)
		return
	}
	jsonObj(c, links, nil)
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
	response, _ := c.Get(peerExportWriterKey)
	deadlines, _ := response.(*http.ResponseController)
	if deadlines == nil {
		deadlines = http.NewResponseController(c.Writer)
	}
	enc := json.NewEncoder(c.Writer)
	err = a.inboundService.WalkInboundPeerPages(c.Request.Context(), resolveHost(c), user.Id, id, func(page *service.InboundInfoPage) error {
		// A slow but progressing export can exceed the server's whole-response
		// deadline. Refresh the budget for each page, including its flush.
		if err := deadlines.SetWriteDeadline(time.Now().Add(peerExportWriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		c.Header("Content-Type", "application/x-ndjson")
		if err := enc.Encode(page); err != nil {
			return err
		}
		c.Writer.Flush()
		return c.Request.Context().Err()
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
