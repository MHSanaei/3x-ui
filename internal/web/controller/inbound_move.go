package controller

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

type InboundMoveInput struct {
	DestinationID *int   `json:"destinationId" binding:"required" example:"2"`
	Digest        string `json:"snapshotDigest,omitempty"`
}

func (a *InboundController) registerMoveRoutes(g *gin.RouterGroup) {
	g.POST("/move/:id/preview", a.previewMove)
	g.POST("/move/:id/reserve", a.reserveMove)
	g.GET("/move/:id/status", a.moveStatus)
	g.GET("/move/held", a.heldInbounds)
	g.POST("/move/operation/:operation/start", a.startMove)
	g.POST("/move/operation/:operation/cancel", a.cancelMove)
	g.POST("/move/operation/:operation/recover", a.recoverMove)
	g.POST("/move/operation/:operation/abandon", a.abandonMove)
	g.POST("/move/enroll/:id", a.enrollMoveNode)
}

func (a *InboundController) previewMove(c *gin.Context) {
	a.prepareMove(c, false)
}

func (a *InboundController) reserveMove(c *gin.Context) {
	a.prepareMove(c, true)
}

func (a *InboundController) prepareMove(c *gin.Context, reserve bool) {
	user := session.GetLoginUser(c)
	id, err := strconv.Atoi(c.Param("id"))
	var input InboundMoveInput
	if user == nil || err != nil || id <= 0 || c.ShouldBindJSON(&input) != nil || input.DestinationID == nil {
		writeMoveRequestError(c, inboundmove.ErrInvalidPlan)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
	defer cancel()
	if !reserve {
		result, err := a.inboundService.PreviewDisabledInboundMove(ctx, user.Id, id, *input.DestinationID)
		if err != nil {
			writeMoveRequestError(c, err)
			return
		}
		jsonObj(c, result, nil)
		return
	}
	result, err := a.inboundService.ReserveDisabledInboundMove(ctx, user.Id, id, *input.DestinationID, input.Digest)
	if err != nil {
		writeMoveRequestError(c, err)
		return
	}
	jsonObj(c, service.InboundMoveStatus{
		OperationID: result.OperationID, InboundID: id, SourceNodeID: result.SourceNodeID,
		TargetNodeID: result.DestinationNodeID, Phase: result.Phase,
	}, nil)
}

func (a *InboundController) moveStatus(c *gin.Context) {
	user := session.GetLoginUser(c)
	id, err := strconv.Atoi(c.Param("id"))
	if user == nil || err != nil || id <= 0 {
		writeMoveRequestError(c, inboundmove.ErrInvalidPlan)
		return
	}
	status, err := service.ReadDisabledInboundMove(c.Request.Context(), user.Id, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		jsonObj(c, nil, nil)
		return
	}
	if err != nil {
		writeMoveRequestError(c, err)
		return
	}
	jsonObj(c, status, nil)
}

func (a *InboundController) startMove(c *gin.Context)   { changeMove(c, "start") }
func (a *InboundController) cancelMove(c *gin.Context)  { changeMove(c, "cancel") }
func (a *InboundController) recoverMove(c *gin.Context) { changeMove(c, "recover") }
func (a *InboundController) abandonMove(c *gin.Context) { changeMove(c, "abandon") }

func (a *InboundController) heldInbounds(c *gin.Context) {
	user := session.GetLoginUser(c)
	if user == nil {
		writeMoveRequestError(c, inboundmove.ErrInvalidPlan)
		return
	}
	held, err := service.InboundsHeldByOtherPanels(c.Request.Context(), user.Id)
	if err != nil {
		writeMoveRequestError(c, err)
		return
	}
	jsonObj(c, held, nil)
}

func changeMove(c *gin.Context, action string) {
	user := session.GetLoginUser(c)
	if user == nil {
		writeMoveRequestError(c, inboundmove.ErrInvalidPlan)
		return
	}
	if err := service.ChangeDisabledInboundMove(c.Request.Context(), user.Id, c.Param("operation"), action); err != nil {
		writeMoveRequestError(c, err)
		return
	}
	jsonObj(c, nil, nil)
}

func (a *InboundController) enrollMoveNode(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 || session.GetLoginUser(c) == nil {
		writeMoveRequestError(c, inboundmove.ErrInvalidPlan)
		return
	}
	if err := service.EnrollInboundMoveNode(c.Request.Context(), id); err != nil {
		writeMoveRequestError(c, err)
		return
	}
	jsonObj(c, nil, nil)
}

func writeMoveRequestError(c *gin.Context, err error) {
	code, key := http.StatusConflict, "pages.inbounds.move.unavailable"
	switch {
	case errors.Is(err, service.ErrMoveReservationExpired):
		key = "pages.inbounds.move.reservationExpired"
	case errors.Is(err, runtime.ErrInboundMovePeerTLS):
		key = "pages.inbounds.move.needsHttps"
	case errors.Is(err, runtime.ErrInboundMovePeerUnsupported), errors.Is(err, service.ErrNodeHoldsOnePassword):
		key = "pages.inbounds.move.nodeOutdated"
	case errors.Is(err, inboundmove.ErrHostBoundSetting):
		key = "pages.inbounds.move.hostBound"
	case errors.Is(err, inboundmove.ErrInvalidPlan):
		code, key = http.StatusBadRequest, "pages.inbounds.move.invalid"
	case errors.Is(err, gorm.ErrRecordNotFound):
		code = http.StatusNotFound
	case errors.Is(err, service.ErrMoveDependencies), errors.Is(err, service.ErrMoveDestinationConflict):
		key = "pages.inbounds.move.conflict"
	case errors.Is(err, inboundmove.ErrReserved), errors.Is(err, inboundmove.ErrIdentityMismatch), errors.Is(err, inboundmove.ErrSourceStateChanged):
		key = "pages.inbounds.move.changed"
	}
	c.JSON(code, gin.H{"success": false, "msg": I18nWeb(c, key)})
}
