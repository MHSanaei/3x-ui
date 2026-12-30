package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgkern"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"github.com/gin-gonic/gin"
)

// InboundController handles HTTP requests related to Xray inbounds management.
type InboundController struct {
	inboundService  service.InboundService
	clientService   service.ClientService
	xrayService     service.XrayService
	fallbackService service.FallbackService
}

// NewInboundController creates a new InboundController and sets up its routes.
func NewInboundController(g *gin.RouterGroup) *InboundController {
	a := &InboundController{}
	a.initRouter(g)
	return a
}

// broadcastInboundsUpdateClientLimit is the threshold past which we skip the
// full-list push over WebSocket and signal the frontend to re-fetch via REST.
// Mirrors the same heuristic used by the periodic traffic job.
const broadcastInboundsUpdateClientLimit = 5000

// broadcastInboundsUpdate sends either a small snapshot or an invalidate.
// Skip all snapshot work when no WebSocket clients are connected.
func (a *InboundController) broadcastInboundsUpdate(userId int) {
	if !websocket.HasClients() {
		return
	}
	overLimit, err := a.inboundService.InboundClientStatsOverLimit(userId, broadcastInboundsUpdateClientLimit)
	if err != nil || overLimit {
		websocket.BroadcastInvalidate(websocket.MessageTypeInbounds)
		return
	}
	inbounds, err := a.inboundService.GetInbounds(userId)
	if err != nil {
		return
	}
	// Stats can grow between the probe and the snapshot read.
	totalClients := 0
	for _, ib := range inbounds {
		totalClients += len(ib.ClientStats)
	}
	if totalClients > broadcastInboundsUpdateClientLimit {
		websocket.BroadcastInvalidate(websocket.MessageTypeInbounds)
		return
	}
	websocket.BroadcastInbounds(inbounds)
}

// inboundServiceFor tells the service whether this request is a master's
// node-sync push, so the node stores the row instead of re-judging it.
func (a *InboundController) inboundServiceFor(c *gin.Context) *service.InboundService {
	svc := a.inboundService
	svc.FromNodeSync = isMasterPush(c)
	svc.MasterGuid = masterPushGuid(c)
	svc.NamesSwitches = c.GetHeader(wirecodec.NamesSwitchesHeader) != ""
	if !svc.FromNodeSync {
		svc.WriteOrigin = service.ClientWriteOriginLocalOperator
	}
	return &svc
}

// A master enrolled with an admin token (the -getApiToken default) has no
// node-sync scope, so it marks every request it sends instead.
func isMasterPush(c *gin.Context) bool {
	scopeValue, _ := c.Get("api_token_scope")
	scope, _ := scopeValue.(string)
	return model.IsNodeSyncApiScope(scope) || c.GetHeader(wirecodec.MasterPushHeader) != ""
}

func masterPushGuid(c *gin.Context) string {
	if !isMasterPush(c) {
		return ""
	}
	return strings.TrimSpace(c.GetHeader(wirecodec.MasterGuidHeader))
}

func writeInboundConfigFailure(c *gin.Context, fromNode bool, err error) {
	if !fromNode {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	reason := wirecodec.InboundConfigReason(err)
	refused, named := errors.AsType[wirecodec.RefusedFallbacks](err)
	if wantsProtobufResponse(c) {
		env := &nodepb.Envelope{
			Success: false,
			Msg:     reason.Error(),
			Code:    string(reason),
		}
		if named {
			env.Obj = &nodepb.Envelope_StringList{StringList: &nodepb.StringList{Values: refused}}
		}
		writeProtoEnvelope(c, http.StatusOK, env)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": false, "msg": reason.Error(), "obj": refused, "code": reason})
}

func bindInboundConfig(c *gin.Context, inbound *model.Inbound, fromNode bool) bool {
	if !fromNode {
		return middleware.BindAndValidateInto(c, inbound)
	}
	if isProtobufRequest(c) {
		var pbReq nodepb.InboundConfigPushRequest
		if err := readProtoBody(c, wirecodec.MaxDecodedConfigBytes, &pbReq, nil); err != nil {
			writeInboundConfigFailure(c, true, wirecodec.InboundValidationFailed)
			return false
		}
		runtime.InboundConfigPushFromProto(&pbReq, inbound)
		if err := middleware.ValidateStruct(inbound); err != nil {
			writeInboundConfigFailure(c, true, wirecodec.InboundValidationFailed)
			return false
		}
		return true
	}
	if err := middleware.BindAndValidateRequest(c, inbound); err != nil {
		writeInboundConfigFailure(c, true, wirecodec.InboundValidationFailed)
		return false
	}
	return true
}

// initRouter initializes the routes for inbound-related operations.
func (a *InboundController) initRouter(g *gin.RouterGroup) {
	a.registerMoveRoutes(g)
	g.GET("/list", a.getInbounds)
	g.GET("/trafficSnapshot", a.getTrafficSnapshot)
	g.GET("/list/slim", a.getInboundsSlim)
	g.GET("/summary", a.getInboundSummaries)
	g.GET("/options", a.getInboundOptions)
	g.GET("/catalog", a.getInboundCatalog)
	g.GET("/allLinks", a.getAllInboundLinks)
	g.GET("/get/:id", a.getInbound)
	g.GET("/:id/info", a.getInboundInfo)
	g.GET("/:id/clients", a.getInboundBadgeClients)
	g.GET("/:id/mixedLinks", a.getMixedProxyLinks)
	g.POST("/:id/guardedRemark", a.reconcileInboundRemark)
	g.GET(inboundPeerExportRoute, a.exportInboundPeers)
	g.GET("/:id/fallbacks", a.getFallbacks)
	g.GET("/amneziawgKernelReadiness", a.getAmneziaWGKernelReadiness)

	g.POST("/add", a.addInbound)
	g.POST("/del/:id", a.delInbound)
	g.POST("/bulkDel", a.bulkDelInbounds)
	g.POST("/update/:id", a.updateInbound)
	g.POST("/checkTag", a.checkTag)
	g.POST("/setEnable/:id", a.setInboundEnable)
	g.POST("/:id/subSortIndex", a.setInboundSubSortIndex)
	g.POST("/:id/resetTraffic", a.resetInboundTraffic)
	g.POST("/:id/delAllClients", a.delAllInboundClients)
	g.POST("/resetAllTraffics", a.resetAllTraffics)
	g.POST("/import", a.importInbound)
	g.POST("/:id/fallbacks", a.setFallbacks)
	g.POST("/pushClientTraffics", a.pushClientTraffics)
}

func (a *InboundController) reconcileInboundRemark(c *gin.Context) {
	if c.GetHeader(wirecodec.MasterPushHeader) != "1" {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	var tag, remark string
	var emails []string
	if isProtobufRequest(c) {
		var pbReq nodepb.GuardedRemarkRequest
		if err := readProtoBody(c, maxSmallProtoBodyBytes, &pbReq, func(raw []byte) error {
			return nodepb.ValidateRepeatedCount(raw, 3, wirecodec.MaxDeleteFenceEmails)
		}); err != nil || pbReq.Tag == "" || len(pbReq.DeleteFenceEmails) == 0 || len(pbReq.DeleteFenceEmails) > wirecodec.MaxDeleteFenceEmails {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		tag = pbReq.Tag
		remark = pbReq.Remark
		emails = pbReq.DeleteFenceEmails
	} else {
		var form struct {
			Tag    string   `form:"tag" binding:"required"`
			Remark string   `form:"remark"`
			Emails []string `form:"deleteFenceEmail"`
		}
		if err := c.ShouldBind(&form); err != nil || len(form.Emails) == 0 || len(form.Emails) > wirecodec.MaxDeleteFenceEmails {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		tag = form.Tag
		remark = form.Remark
		emails = form.Emails
	}
	err = a.inboundService.ReconcileInboundRemark(session.GetLoginUser(c).Id, id, tag, remark, emails)
	if errors.Is(err, service.ErrInboundDeleteFence) {
		writeNodeMsgObj(c, I18nWeb(c, "somethingWentWrong"), gin.H{"deleteFenceBlocked": true}, err, func() *nodepb.Envelope {
			return &nodepb.Envelope{
				Obj: &nodepb.Envelope_GuardedRemark{
					GuardedRemark: &nodepb.GuardedRemarkResult{DeleteFenceBlocked: true},
				},
			}
		})
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
}

// getInbounds retrieves the list of inbounds for the logged-in user.
func (a *InboundController) getInbounds(c *gin.Context) {
	user := session.GetLoginUser(c)
	inbounds, err := a.inboundService.GetInbounds(user.Id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), err)
		return
	}
	writeNodeObj(c, inbounds, nil, func() *nodepb.Envelope {
		return &nodepb.Envelope{
			Obj: &nodepb.Envelope_Inbounds{
				Inbounds: runtime.InboundListToProto(inbounds),
			},
		}
	})
}

// getInboundsSlim is the list-page variant that strips full client
// payloads from settings.clients[]. Detail-view flows still use /get/:id.
func (a *InboundController) getInboundsSlim(c *gin.Context) {
	user := session.GetLoginUser(c)
	inbounds, err := a.inboundService.GetInboundsSlim(user.Id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), err)
		return
	}
	jsonObj(c, inbounds, nil)
}

func (a *InboundController) getInboundSummaries(c *gin.Context) {
	user := session.GetLoginUser(c)
	if user == nil {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	c.Header("Cache-Control", "no-store")
	rows, err := a.inboundService.GetInboundSummaries(c.Request.Context(), user.Id)
	jsonObj(c, rows, err)
}

// getAllInboundLinks returns every inbound's share links across all clients,
// rendered through the same subscription engine the client pages use so the
// remark template (name-only display part) is applied consistently.
func (a *InboundController) getAllInboundLinks(c *gin.Context) {
	user := session.GetLoginUser(c)
	inboundId, ok := inboundIdQuery(c)
	if !ok {
		return
	}
	var links []string
	var err error
	if inboundId > 0 {
		links, err = a.inboundService.GetInboundLinks(resolveHost(c), user.Id, inboundId)
	} else {
		links, err = a.inboundService.GetAllInboundLinks(resolveHost(c), user.Id)
	}
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), err)
		return
	}
	jsonObj(c, links, nil)
}

// getInboundOptions returns a lightweight projection of the user's inbounds
// (id, remark, protocol, port, tlsFlowCapable) for pickers in the clients UI.
// Avoids shipping per-client settings and traffic stats just to fill a dropdown.
func (a *InboundController) getInboundOptions(c *gin.Context) {
	user := session.GetLoginUser(c)
	options, err := a.inboundService.GetInboundOptions(user.Id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), err)
		return
	}
	jsonObj(c, options, nil)
}

func (a *InboundController) getInboundCatalog(c *gin.Context) {
	mark, err := a.inboundService.ConfigMark()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), err)
		return
	}
	options, err := a.inboundService.GetInboundCatalog(session.GetLoginUser(c).Id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), err)
		return
	}
	c.Header(wirecodec.ConfigSequenceHeader, strconv.FormatInt(mark.Sequence, 10))
	c.Header(wirecodec.ConfigRunHeader, mark.Run)
	writeNodeObj(c, options, nil, func() *nodepb.Envelope {
		return &nodepb.Envelope{
			Obj: &nodepb.Envelope_InboundCatalog{
				InboundCatalog: runtime.RemoteInboundOptionsToProto(options),
			},
		}
	})
}

// getAmneziaWGKernelReadiness reports whether this host can run an AmneziaWG
// inbound on the kernel module, so the form can disable the toggle and say why.
func (a *InboundController) getAmneziaWGKernelReadiness(c *gin.Context) {
	jsonObj(c, amneziawgkern.HostReadiness(), nil)
}

// getInbound retrieves a specific inbound by its ID.
func (a *InboundController) getInbound(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	inbound, err := a.inboundService.GetInboundDetail(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), err)
		return
	}
	jsonObj(c, inbound, nil)
}

// addInbound creates a new inbound configuration.
func (a *InboundController) addInbound(c *gin.Context) {
	svc := a.inboundServiceFor(c)
	inbound := &model.Inbound{}
	if !bindInboundConfig(c, inbound, svc.FromNodeSync) {
		return
	}
	user := session.GetLoginUser(c)
	inbound.UserId = user.Id
	// Treat NodeID=0 as "no node" — gin's *int form binding can land on
	// 0 when the field is absent or empty, and 0 is never a valid Node
	// row id. Without this normalization the runtime layer would try to
	// load Node id=0 and surface "record not found".
	if inbound.NodeID != nil && *inbound.NodeID == 0 {
		inbound.NodeID = nil
	}
	if virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
		a.addVirtualInbound(c, inbound, user.Id)
		return
	}

	inbound, needRestart, err := svc.AddInboundContext(c.Request.Context(), inbound)
	if err != nil {
		writeInboundConfigFailure(c, svc.FromNodeSync, err)
		return
	}
	writeNodeMsgObj(c, I18nWeb(c, "pages.inbounds.toasts.inboundCreateSuccess"), inbound, nil, func() *nodepb.Envelope {
		return &nodepb.Envelope{
			Obj: &nodepb.Envelope_Inbound{
				Inbound: runtime.InboundToProto(inbound),
			},
		}
	})
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
	a.broadcastInboundsUpdate(user.Id)
	notifyClientsChanged()
}

// delInbound deletes an inbound configuration by its ID.
func (a *InboundController) delInbound(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundDeleteSuccess"), err)
		return
	}
	if a.delVirtualInbound(c, id) {
		return
	}
	needRestart, err := a.inboundService.DelInbound(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	writeNodeMsgObj(c, I18nWeb(c, "pages.inbounds.toasts.inboundDeleteSuccess"), id, nil, func() *nodepb.Envelope {
		return &nodepb.Envelope{
			Obj: &nodepb.Envelope_DeletedId{
				DeletedId: int64(id),
			},
		}
	})
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
	user := session.GetLoginUser(c)
	a.broadcastInboundsUpdate(user.Id)
	notifyClientsChanged()
}

type bulkDelInboundsRequest struct {
	Ids []int `json:"ids"`
}

// bulkDelInbounds deletes several inbounds in one call. Failures are
// reported per id and the rest still proceed; xray restarts at most once.
func (a *InboundController) bulkDelInbounds(c *gin.Context) {
	var req bulkDelInboundsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	result, needRestart, err := a.inboundService.DelInbounds(req.Ids)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, result, nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
	user := session.GetLoginUser(c)
	a.broadcastInboundsUpdate(user.Id)
	notifyClientsChanged()
}

// updateInbound updates an existing inbound configuration.
func (a *InboundController) updateInbound(c *gin.Context) {
	svc := a.inboundServiceFor(c)
	svc.ClearIncompatibleFallbacks = !svc.FromNodeSync && c.Query("clearFallbacks") == "true"
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		if svc.FromNodeSync {
			writeInboundConfigFailure(c, true, wirecodec.InboundValidationFailed)
			return
		}
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	inbound := &model.Inbound{
		Id: id,
	}
	if !bindInboundConfig(c, inbound, svc.FromNodeSync) {
		return
	}
	// Same NodeID=0 → nil normalisation as addInbound. UpdateInbound
	// loads the existing row's NodeID from DB anyway (Phase 1 doesn't
	// support migrating an inbound between nodes), but normalising here
	// keeps the wire shape consistent.
	if inbound.NodeID != nil && *inbound.NodeID == 0 {
		inbound.NodeID = nil
	}
	if virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
		a.updateVirtualInbound(c, id, inbound)
		return
	}
	svc.ArmRestart = a.xrayService.SetToNeedRestart
	inbound, needRestart, err := svc.UpdateInboundContext(c.Request.Context(), inbound)
	if err != nil {
		writeInboundConfigFailure(c, svc.FromNodeSync, err)
		return
	}
	writeNodeMsgObj(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), inbound, nil, func() *nodepb.Envelope {
		return &nodepb.Envelope{
			Obj: &nodepb.Envelope_Inbound{
				Inbound: runtime.InboundToProto(inbound),
			},
		}
	})
	if needRestart && svc.ArmRestart == nil {
		a.xrayService.SetToNeedRestart()
	}
	user := session.GetLoginUser(c)
	a.broadcastInboundsUpdate(user.Id)
	notifyClientsChanged()
}

// checkTag reports an advisory ID preview without committing anything.
func (a *InboundController) checkTag(c *gin.Context) {
	user := session.GetLoginUser(c)
	var req struct {
		InboundId int    `json:"inboundId" form:"inboundId"`
		NewTag    string `json:"newTag" form:"newTag"`
	}
	if err := c.ShouldBind(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	result, err := a.inboundService.CheckTagChange(user.Id, req.InboundId, req.NewTag)
	jsonObj(c, result, err)
}

// setInboundSubSortIndex changes only subscription ordering without sending
// the inbound's settings/client payload.
func (a *InboundController) setInboundSubSortIndex(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	var subSortIndex int
	if isProtobufRequest(c) {
		var pbReq nodepb.SubSortIndexRequest
		if err := readProtoBody(c, 4096, &pbReq, nil); err != nil || pbReq.SubSortIndex == 0 {
			if err == nil {
				err = errors.New("subSortIndex is required")
			}
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
			return
		}
		subSortIndex = int(pbReq.SubSortIndex)
	} else {
		type form struct {
			SubSortIndex int `json:"subSortIndex" form:"subSortIndex" binding:"required"`
		}
		var f form
		if err := c.ShouldBind(&f); err != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
			return
		}
		subSortIndex = f.SubSortIndex
	}
	if err := a.inboundService.SetInboundSubSortIndex(id, subSortIndex); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), nil)
	websocket.BroadcastInvalidate(websocket.MessageTypeInbounds)
}

func (a *InboundController) setInboundEnable(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	type form struct {
		Enable bool `json:"enable" form:"enable"`
	}
	var f form
	if err := c.ShouldBind(&f); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if a.setVirtualInboundEnabled(c, id, f.Enable) {
		return
	}
	needRestart, err := a.inboundService.SetInboundEnable(id, f.Enable)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
	// Cross-admin sync: lightweight invalidate signal (a few hundred bytes)
	// instead of fetching + serialising the whole inbound list. Other open
	// sessions re-fetch via REST. The toggling admin's own UI already
	// updated optimistically.
	websocket.BroadcastInvalidate(websocket.MessageTypeInbounds)
}

// resetReason knows a reset of the cycle that a master passes on: the nodes of this panel make it by
// themselves too, so one that was away must not have it repeated over what it counted since.
func resetReason(c *gin.Context) service.ResetReason {
	if c.GetHeader(wirecodec.ScheduledResetHeader) == "1" {
		return service.ResetOnSchedule
	}
	return service.ResetByHand
}

// resetInboundTraffic resets traffic counters for a specific inbound.
func (a *InboundController) resetInboundTraffic(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}

	needRestart, err := a.inboundService.ResetInboundTrafficFor(id, resetReason(c))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.resetInboundTrafficSuccess"), nil)
}

// delAllInboundClients removes every client attached to a specific inbound
// while keeping the inbound itself. Internally collects the current email
// list from settings.clients[] and feeds it into ClientService.BulkDelete,
// which handles per-inbound JSON rewriting, runtime user removal, traffic
// row cleanup, and the SyncInbound mapping pass in one optimized cycle.
func (a *InboundController) delAllInboundClients(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	emails, err := a.inboundService.EmailsByInbound(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if len(emails) == 0 {
		jsonObj(c, service.BulkDeleteResult{}, nil)
		return
	}
	result, needRestart, err := a.clientService.BulkDelete(&a.inboundService, emails, false)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, result, nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
	user := session.GetLoginUser(c)
	a.broadcastInboundsUpdate(user.Id)
	notifyClientsChanged()
}

// resetAllTraffics resets all traffic counters across all inbounds.
func (a *InboundController) resetAllTraffics(c *gin.Context) {
	needRestart, err := a.inboundService.ResetAllTraffics()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.resetAllTrafficSuccess"), nil)
}

// maxPushedClientTraffics bounds one push: each entry decodes into a whole traffic row.
const maxPushedClientTraffics = 1 << 18

// pushClientTraffics receives a master panel's aggregated per-client usage
// (see InboundService.AcceptGlobalTraffic for the storage semantics).
func (a *InboundController) pushClientTraffics(c *gin.Context) {
	var masterGuid string
	var traffics []*xray.ClientTraffic
	var judgesByEpoch bool
	if isProtobufRequest(c) {
		var pbReq nodepb.PushClientTrafficsRequest
		if err := readProtoBody(c, wirecodec.MaxDecodedConfigBytes, &pbReq, func(raw []byte) error {
			return nodepb.ValidateRepeatedCount(raw, 2, maxPushedClientTraffics)
		}); err != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
			return
		}
		masterGuid, judgesByEpoch = pbReq.MasterGuid, pbReq.JudgesByEpoch
		if len(pbReq.Traffics) > 0 {
			traffics = make([]*xray.ClientTraffic, len(pbReq.Traffics))
			for i, item := range pbReq.Traffics {
				ct := runtime.ClientTrafficFromProto(item)
				traffics[i] = &ct
			}
		}
	} else {
		var req struct {
			MasterGuid    string          `json:"masterGuid"`
			Traffics      json.RawMessage `json:"traffics"`
			JudgesByEpoch bool            `json:"judgesByEpoch"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
			return
		}
		var err error
		traffics, err = json_util.DecodeCappedList[*xray.ClientTraffic](req.Traffics, maxPushedClientTraffics)
		if err != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
			return
		}
		masterGuid, judgesByEpoch = req.MasterGuid, req.JudgesByEpoch
	}
	if !judgesByEpoch {
		// Up to v3.13.0 a master takes a higher count for a renewal this node made by itself.
		for _, traffic := range traffics {
			if traffic != nil {
				traffic.ResetCount = 0
			}
		}
	}
	if err := a.inboundService.AcceptGlobalTraffic(masterGuid, traffics); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, "success", nil)
}

// importInbound imports an inbound configuration from provided data.
func (a *InboundController) importInbound(c *gin.Context) {
	inbound := &model.Inbound{}
	err := json.Unmarshal([]byte(c.PostForm("data")), inbound)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	user := session.GetLoginUser(c)
	inbound.Id = 0
	inbound.UserId = user.Id
	if inbound.NodeID, err = (&service.NodeService{}).NodeForImport(inbound); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}

	for index := range inbound.ClientStats {
		inbound.ClientStats[index].Id = 0
		inbound.ClientStats[index].Enable = true
	}

	inbound, needRestart, err := a.inboundService.AddInbound(inbound)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.inbounds.toasts.inboundCreateSuccess"), inbound, nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
	a.broadcastInboundsUpdate(user.Id)
	notifyClientsChanged()
}

// resolveHost mirrors SubService.ResolveRequest's host: trusted X-Forwarded-Host,
// else the dialed request Host. X-Real-IP names the visitor, not the panel (#6589).
func resolveHost(c *gin.Context) string {
	return resolveRequestHost(c, isTrustedForwardedRequest(c))
}

func resolveHostWithContext(c *gin.Context, ctx context.Context) (string, error) {
	if ctx == nil {
		return resolveHost(c), nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	host := resolveRequestHost(c, isTrustedForwardedRequestWithContext(c, ctx))
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return host, nil
}

func resolveRequestHost(c *gin.Context, trustedForwarded bool) string {
	if trustedForwarded {
		if h := strings.TrimSpace(c.GetHeader("X-Forwarded-Host")); h != "" {
			if i := strings.Index(h, ","); i >= 0 {
				h = strings.TrimSpace(h[:i])
			}
			if hp, _, err := net.SplitHostPort(h); err == nil {
				return hp
			}
			return h
		}
	}
	if h, _, err := net.SplitHostPort(c.Request.Host); err == nil {
		return h
	}
	return c.Request.Host
}

// inboundIdQuery reads the optional inboundId that narrows a share-link export:
// 0 when absent; anything but one positive decimal id is answered with a 400.
func inboundIdQuery(c *gin.Context) (int, bool) {
	values, present := c.GetQueryArray("inboundId")
	if !present {
		return 0, true
	}
	var id int
	var err error
	if len(values) != 1 {
		err = fmt.Errorf("inboundId given %d times", len(values))
	} else if id, err = strconv.Atoi(values[0]); err != nil || id < 1 || strconv.Itoa(id) != values[0] {
		err = fmt.Errorf("invalid inboundId %q", values[0])
	}
	if err != nil {
		pureJsonMsg(c, http.StatusBadRequest, false, I18nWeb(c, "pages.inbounds.toasts.obtain")+" ("+err.Error()+")")
		return 0, false
	}
	return id, true
}

// getFallbacks returns the fallback rules attached to the master inbound.
func (a *InboundController) getFallbacks(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	rows, err := a.fallbackService.GetByMaster(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	jsonObj(c, rows, nil)
}

// setFallbacks atomically replaces the master inbound's fallback list
// and triggers an Xray restart so the new settings.fallbacks take effect.
func (a *InboundController) setFallbacks(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	type body struct {
		Fallbacks []service.FallbackInput `json:"fallbacks"`
	}
	var b body
	if err := c.ShouldBindJSON(&b); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := a.fallbackService.SetByMaster(id, b.Fallbacks); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	a.xrayService.SetToNeedRestart()
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), nil)
}

func (a *InboundController) getTrafficSnapshot(c *gin.Context) {
	traceparent := c.GetHeader(snapshotdiag.Header)
	ctx, diagnostic := snapshotdiag.BeginServer(c.Request.Context(), traceparent)
	if diagnostic != nil {
		c.Header(snapshotdiag.Header, traceparent)
	}
	user := session.GetLoginUser(c)
	query := c.Request.URL.Query()
	if query.Has("structurePart") || query.Has("partToken") {
		a.getTrafficSnapshotPart(c, ctx, diagnostic, user.Id)
		return
	}
	structureMode := c.Query("structureMode")
	if structureMode != "" && structureMode != runtime.SnapshotStructureModePartsV1 {
		writeSnapshotError(c, http.StatusBadRequest, "", "invalid snapshot structure mode")
		return
	}
	snapshot, err := a.inboundService.GetNodeTrafficSnapshotWithMode(ctx, user.Id, c.Query("revision"), c.Query("structureRevision"), c.Query("omitLastOnline") == "1", structureMode)
	if err != nil {
		if diagnostic != nil {
			logSnapshotResponse(diagnostic, "build", snapshotServerOutcome(ctx, "database"), false, false, nil, 0)
		}
		if errors.Is(err, service.ErrSnapshotInvalidRequest) {
			writeSnapshotError(c, http.StatusBadRequest, "", err.Error())
			return
		}
		if errors.Is(err, service.ErrSnapshotPartStale) {
			writeSnapshotError(c, http.StatusConflict, wirecodec.SnapshotPartStaleCode, err.Error())
			return
		}
		if errors.Is(err, service.ErrSnapshotRevisionInvalid) {
			writeSnapshotError(c, http.StatusInternalServerError, "", err.Error())
			return
		}
		jsonObj(c, nil, err)
		return
	}
	var onlineStarted time.Time
	if diagnostic != nil {
		onlineStarted = time.Now()
	}
	snapshot.OnlineTree = a.inboundService.GetOnlineClientsByGuid()
	if len(snapshot.OnlineTree) == 0 {
		if a.inboundService.HasFreshXrayOnlineSample() {
			snapshot.OnlineEmails = a.inboundService.GetOnlineClients()
		} else if kernelOnline := a.inboundService.GetKernelOnlineClients(); len(kernelOnline) > 0 {
			snapshot.OnlineEmails = kernelOnline
		}
	}
	snapshot.ActiveInboundTree = a.inboundService.GetActiveInboundsByGuid()
	writeSnapshot := func() {
		writeNodeObj(c, snapshot, nil, func() *nodepb.Envelope {
			return &nodepb.Envelope{
				Obj: &nodepb.Envelope_TrafficSnapshot{
					TrafficSnapshot: runtime.TrafficSnapshotToProto(snapshot),
				},
			}
		})
	}
	if diagnostic == nil {
		writeSnapshot()
		return
	}
	diagnostic.Online = snapshotdiag.Measure(time.Since(onlineStarted))
	writer := &snapshotResponseWriter{ResponseWriter: c.Writer}
	c.Writer = writer
	defer func() { c.Writer = writer.ResponseWriter }()
	builtAt, errorCount := time.Now(), len(c.Errors)
	writeSnapshot()
	result := "success"
	if writer.failed {
		result = "write_error"
	} else if len(c.Errors) > errorCount {
		result = "encode_error"
	}
	logSnapshotResponse(diagnostic, "response", snapshotServerOutcome(ctx, result), snapshot.Structure != nil,
		writer.Header().Get("Content-Encoding") == "gzip", writer, snapshotdiag.Measure(time.Since(builtAt)-writer.write))
}

func (a *InboundController) getTrafficSnapshotPart(c *gin.Context, ctx context.Context, diagnostic *snapshotdiag.ServerAttempt, userID int) {
	c.Header("Cache-Control", "no-store")
	query := c.Request.URL.Query()
	if query.Has("structureMode") || query.Has("revision") || query.Has("structureRevision") || query.Has("omitLastOnline") {
		writeSnapshotError(c, http.StatusBadRequest, "", "invalid snapshot part parameters")
		return
	}
	rawID := c.Query("structurePart")
	partToken := c.Query("partToken")
	inboundID, parseErr := strconv.Atoi(rawID)
	if parseErr != nil || inboundID <= 0 || strconv.Itoa(inboundID) != rawID || !service.IsValidSnapshotPartToken(partToken) {
		writeSnapshotError(c, http.StatusBadRequest, "", "invalid snapshot part parameters")
		return
	}
	part, err := a.inboundService.GetNodeTrafficSnapshotPart(ctx, userID, inboundID, partToken)
	if err != nil {
		if diagnostic != nil {
			outcome := "database"
			if errors.Is(err, service.ErrSnapshotPartStale) {
				outcome = "stale_part"
			}
			logSnapshotResponse(diagnostic, "part", snapshotServerOutcome(ctx, outcome), true, false, nil, 0)
		}
		switch {
		case errors.Is(err, service.ErrSnapshotInvalidRequest):
			writeSnapshotError(c, http.StatusBadRequest, "", err.Error())
		case errors.Is(err, service.ErrSnapshotPartStale):
			writeSnapshotError(c, http.StatusConflict, wirecodec.SnapshotPartStaleCode, err.Error())
		case errors.Is(err, service.ErrSnapshotRevisionInvalid):
			writeSnapshotError(c, http.StatusInternalServerError, "", err.Error())
		default:
			writeSnapshotError(c, http.StatusInternalServerError, "", "failed to load snapshot structure part")
		}
		return
	}
	c.Header(wirecodec.SnapshotPartTokenHeader, partToken)
	writePart := func() {
		writeNodeObj(c, part, nil, func() *nodepb.Envelope {
			return &nodepb.Envelope{
				Obj: &nodepb.Envelope_Inbound{
					Inbound: runtime.InboundPartToProto(part),
				},
			}
		})
	}
	if diagnostic == nil {
		writePart()
		return
	}
	writer := &snapshotResponseWriter{ResponseWriter: c.Writer}
	c.Writer = writer
	defer func() { c.Writer = writer.ResponseWriter }()
	builtAt, errorCount := time.Now(), len(c.Errors)
	writePart()
	result := "success"
	if writer.failed {
		result = "write_error"
	} else if len(c.Errors) > errorCount {
		result = "encode_error"
	}
	logSnapshotResponse(diagnostic, "part", snapshotServerOutcome(ctx, result), true,
		writer.Header().Get("Content-Encoding") == "gzip", writer, snapshotdiag.Measure(time.Since(builtAt)-writer.write))
}

func writeSnapshotError(c *gin.Context, status int, code, msg string) {
	if wantsProtobufResponse(c) {
		writeProtoEnvelope(c, status, &nodepb.Envelope{Success: false, Code: code, Msg: msg})
		return
	}
	c.JSON(status, struct {
		Success bool   `json:"success"`
		Code    string `json:"code,omitempty"`
		Msg     string `json:"msg"`
	}{Success: false, Code: code, Msg: msg})
}

type snapshotResponseWriter struct {
	gin.ResponseWriter
	write           time.Duration
	inputBytes      int
	written, failed bool
}

func (w *snapshotResponseWriter) Write(data []byte) (int, error) {
	started := time.Now()
	n, err := w.ResponseWriter.Write(data)
	w.write += time.Since(started)
	w.inputBytes += len(data)
	w.written = true
	w.failed = w.failed || err != nil || n != len(data)
	return n, err
}

func snapshotServerOutcome(ctx context.Context, result string) string {
	switch ctx.Err() {
	case context.Canceled:
		return "canceled"
	case context.DeadlineExceeded:
		return "deadline"
	default:
		return result
	}
}

// SQL materialization includes non-hash builder work. Encoding excludes
// response writes. The write phase includes streaming gzip when enabled,
// without measuring the middleware's final flush or kernel transfer.
func logSnapshotResponse(a *snapshotdiag.ServerAttempt, phase, result string, full, gzip bool, writer *snapshotResponseWriter, encode snapshotdiag.Duration) {
	var write snapshotdiag.Duration
	inputBytes := "missing"
	if writer != nil && writer.written {
		write = snapshotdiag.Measure(writer.write)
		inputBytes = snapshotdiag.Count(writer.inputBytes, true)
	}
	log := logger.Debugf
	if result != "success" {
		log = logger.Warningf
	}
	log("serve node snapshot phases: trace=%s phase=%s result=%s full=%t gzip=%t json_write_input_bytes=%s sql_acquire_ms=%s sql_materialize_ms=%s revision_hash_ms=%s sql_finish_ms=%s online_tree_ms=%s encode_ms=%s compress_write_ms=%s",
		a.ID, phase, result, full, gzip, inputBytes, a.Acquire, a.Query, a.Hash, a.Finish, a.Online, encode, write)
}
