package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

type TsubasaMeshController struct {
	mesh *service.TsubasaMeshService
}

// registerTsubasaMeshRoutes mounts only typed operations on an injected owning service.
// Keep unmounted until the operator-provisioned lifecycle and network isolation are verified.
func registerTsubasaMeshRoutes(g *gin.RouterGroup, mesh *service.TsubasaMeshService) {
	a := &TsubasaMeshController{mesh: mesh}
	g.Use(requireLocalMeshAdmin)
	g.GET("/status", a.status)
	g.POST("/inviteRelay", a.inviteRelay)
	g.POST("/shareTCP", a.shareTCP)
	g.POST("/revoke", a.revoke)
}

func requireLocalMeshAdmin(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	// The parent API authenticates session/admin tokens and denies restricted scopes.
	scope, bearer := c.Get("api_token_scope")
	admin := (bearer && c.GetBool("api_authed") && scope == model.ApiScopeAdmin) || (!bearer && session.IsLogin(c))
	if !admin || isMasterPush(c) || (c.Request.TLS != nil && len(c.Request.TLS.VerifiedChains) != 0) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"success": false, "msg": "isolated mesh requires a local administrator"})
		return
	}
	c.Next()
}

// decodeMeshField requires one exact non-null field (or an empty object for invite).
// Reject unknown, duplicate, trailing and oversized input before any operation.
func decodeMeshField(c *gin.Context, field string, value any) error {
	body := http.MaxBytesReader(c.Writer, c.Request.Body, 256)
	defer body.Close()
	d := json.NewDecoder(body)
	open, err := d.Token()
	if err != nil || open != json.Delim('{') {
		return service.ErrTsubasaMeshRequest
	}
	if field != "" {
		k, err := d.Token()
		if err != nil || k != field {
			return service.ErrTsubasaMeshRequest
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, value) != nil {
			return service.ErrTsubasaMeshRequest
		}
	}
	close, err := d.Token()
	if err != nil || close != json.Delim('}') {
		return service.ErrTsubasaMeshRequest
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return service.ErrTsubasaMeshRequest
	}
	return nil
}

func (a *TsubasaMeshController) status(c *gin.Context) {
	status, err := a.mesh.Status(c.Request.Context())
	jsonObj(c, status, err)
}

func (a *TsubasaMeshController) inviteRelay(c *gin.Context) {
	if err := decodeMeshField(c, "", nil); err != nil {
		jsonObj(c, nil, err)
		return
	}
	invite, err := a.mesh.InviteRelay(c.Request.Context())
	if err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, invite, nil)
}

func (a *TsubasaMeshController) shareTCP(c *gin.Context) {
	var port int
	if err := decodeMeshField(c, "port", &port); err != nil {
		jsonObj(c, nil, err)
		return
	}
	invite, err := a.mesh.ShareTCP(c.Request.Context(), port)
	if err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, invite, nil)
}

func (a *TsubasaMeshController) revoke(c *gin.Context) {
	var id string
	if err := decodeMeshField(c, "nodeId", &id); err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, nil, a.mesh.Revoke(c.Request.Context(), id))
}
