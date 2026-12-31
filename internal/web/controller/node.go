package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/panel"

	"github.com/gin-gonic/gin"
)

type NodeController struct {
	nodeService  service.NodeService
	panelService panel.PanelService
	xrayService  service.XrayService
	localStatus  func() *service.Status
}

func NewNodeController(g *gin.RouterGroup) *NodeController {
	a := &NodeController{}
	a.initRouter(g)
	return a
}

func (a *NodeController) initRouter(g *gin.RouterGroup) {
	g.GET("/list", a.list)
	g.GET("/overview", a.overview)
	g.GET("/get/:id", a.get)
	g.GET("/webCert/:id", a.webCert)
	g.POST("/certHash/:id", a.certHash)

	g.POST("/add", a.add)
	g.POST("/update/:id", a.update)
	g.POST("/del/:id", a.del)
	g.POST("/setEnable/:id", a.setEnable)

	g.POST("/test", a.test)
	g.POST("/certFingerprint", a.certFingerprint)
	g.POST("/inbounds", a.inbounds)
	g.POST("/probe/:id", a.probe)
	g.POST("/updatePanel", a.updatePanel)
	g.POST("/restartXray/:id", a.restartXray)
	g.POST("/restartPanel/:id", a.restartPanel)
	g.GET("/history/:id/:metric/:bucket", a.history)
	g.POST("/pendingDeletes/:id", a.pendingDeletes)
	g.GET("/routing", a.sharedRouting)
	g.POST("/routing", a.saveSharedRouting)
	g.POST("/mtls/ca", a.mtlsCa)
	g.GET("/mtls/trustCA", a.mtlsTrustCA)
	g.POST("/mtls/trustCA", a.setMtlsTrustCA)
	g.POST("/mtls/reloadClient", a.reloadMtlsClient)
}

// reloadMtlsClient validates the credential currently stored by the master and
// closes cached mTLS pools so subsequent node requests present the new leaf.
func (a *NodeController) reloadMtlsClient(c *gin.Context) {
	if err := a.nodeService.ReloadMasterMtlsClient(); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.reloadMtls"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.reloadMtls"), nil)
}

// mtlsCa returns this panel's node-auth CA certificate (public) to paste into a
// node's mTLS trust setting. It lazily mints the CA + master client cert on
// first call.
func (a *NodeController) mtlsCa(c *gin.Context) {
	caCert, err := a.nodeService.NodeMtlsCaCert()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), err)
		return
	}
	jsonObj(c, gin.H{"caCert": caCert}, nil)
}

// mtlsTrustCA returns the stored CA bundle, so an editor starts from it and not from an
// empty field whose save would switch client certificates off.
func (a *NodeController) mtlsTrustCA(c *gin.Context) {
	caCert, err := a.nodeService.NodeMtlsTrustCA()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), err)
		return
	}
	jsonObj(c, gin.H{"caCert": caCert}, nil)
}

// setMtlsTrustCA stores the CA this panel trusts for incoming node-API client
// certificates (this panel acting as a node). An empty value disables it.
// Applied on the next panel restart.
func (a *NodeController) setMtlsTrustCA(c *gin.Context) {
	var req struct {
		CaCert string `json:"caCert" form:"caCert"`
	}
	if err := c.ShouldBind(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.saveMtls"), err)
		return
	}
	if err := a.nodeService.SetNodeMtlsTrustCA(req.CaCert); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.saveMtls"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.saveMtls"), nil)
}

func (a *NodeController) list(c *gin.Context) {
	nodes, err := a.nodeService.GetNodeTreeView()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.list"), err)
		return
	}
	jsonObj(c, nodes, nil)
}

func (a *NodeController) get(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	n, err := a.nodeService.GetViewById(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), err)
		return
	}
	jsonObj(c, n, nil)
}

func (a *NodeController) overview(c *gin.Context) {
	var local *service.Status
	if a.localStatus != nil {
		local = a.localStatus()
	}
	view, err := a.nodeService.GetNodeOverview(local)
	jsonMsgObj(c, I18nWeb(c, "pages.nodes.toasts.list"), view, err)
}

// webCert returns the node's own web TLS certificate/key file paths so the
// inbound form's "Set Cert from Panel" can fill paths that exist on the node.
func (a *NodeController) webCert(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	files, err := a.nodeService.GetWebCertFiles(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), err)
		return
	}
	jsonObj(c, files, nil)
}

// certHash returns the pins of a certificate file on the node, for an inbound that runs there.
func (a *NodeController) certHash(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	hashes, err := a.nodeService.GetCertHash(c.Request.Context(), id, c.PostForm("certFile"))
	if err != nil {
		jsonMsg(c, "get cert hash", err)
		return
	}
	jsonObj(c, hashes, nil)
}

const nodeProbeTimeout = 6 * time.Second

// probeNode asks a node for its status as n describes it, over a temporary bridge when its outbound
// has none in the running core yet.
func (a *NodeController) probeNode(c *gin.Context, n *model.Node) (service.HeartbeatPatch, error) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), nodeProbeTimeout)
	defer cancel()
	patch, err := a.nodeService.ProbeCandidate(ctx, n)
	patch.Status = "online"
	if err != nil {
		patch.Status = "offline"
		if friendly := service.FriendlyProbeError(err.Error()); friendly != err.Error() {
			err = errors.New(friendly)
		}
	}
	return patch, err
}

// recordProbe stores what the server answered before the save, so the node need not wait for a
// heartbeat to be identified. A concurrent edit wins: the next heartbeat then settles it.
func (a *NodeController) recordProbe(c *gin.Context, id int, patch service.HeartbeatPatch) {
	saved, err := a.nodeService.GetById(id)
	if err == nil {
		_, err = a.nodeService.UpdateHeartbeatForEnrollment(c.Request.Context(), saved, patch)
	}
	if err != nil {
		logger.Warningf("node %d: store the probe result: %v", id, err)
	}
}

func (a *NodeController) applyNodeEgress(before, after *model.Node) {
	if !service.NodeEgressChanged(before, after) {
		return
	}
	if err := a.xrayService.RestartXray(false); err != nil {
		logger.Warning("apply node outbound bridge change failed:", err)
	}
}

func (a *NodeController) add(c *gin.Context) {
	req, ok := middleware.BindAndValidate[service.NodeMutationRequest](c)
	if !ok {
		return
	}
	candidate, err := a.nodeService.RuntimeNodeFromRequest(0, req)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.add"), err)
		return
	}
	var patch service.HeartbeatPatch
	if candidate.Enable {
		if patch, err = a.probeNode(c, candidate); err != nil {
			jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.add"), err)
			return
		}
	}
	view, err := a.nodeService.CreateFromRequest(req)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.add"), err)
		return
	}
	a.applyNodeEgress(nil, candidate)
	if candidate.Enable {
		a.recordProbe(c, view.Id, patch)
		if stored, err := a.nodeService.GetViewById(view.Id); err == nil {
			view = stored
		}
	}
	jsonMsgObj(c, I18nWeb(c, "pages.nodes.toasts.add"), view, nil)
}

func (a *NodeController) update(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	req, ok := middleware.BindAndValidate[service.NodeMutationRequest](c)
	if !ok {
		return
	}
	old, err := a.nodeService.GetById(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), err)
		return
	}
	next, err := a.nodeService.RuntimeNodeFromRequest(id, req)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.update"), err)
		return
	}
	next.CreatedAt = old.CreatedAt
	// A rename or another selection says nothing new about the server, so an offline node can take it.
	reconnects := next.Enable && !runtime.SameNodeEnrollment(old, next)
	var patch service.HeartbeatPatch
	if reconnects {
		if patch, err = a.probeNode(c, next); err != nil {
			jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.update"), err)
			return
		}
	}
	if err := a.nodeService.UpdateFromRequest(id, req); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.update"), err)
		return
	}
	a.applyNodeEgress(old, next)
	if reconnects {
		a.recordProbe(c, id, patch)
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.update"), nil)
}

func (a *NodeController) del(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	n, err := a.nodeService.GetById(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), err)
		return
	}
	if err := a.nodeService.Delete(id); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.delete"), err)
		return
	}
	a.applyNodeEgress(n, nil)
	jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.delete"), nil)
}

func (a *NodeController) setEnable(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	body := struct {
		Enable bool `json:"enable" form:"enable"`
	}{}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.update"), err)
		return
	}
	n, err := a.nodeService.GetById(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), err)
		return
	}
	next := *n
	next.Enable = body.Enable
	var patch service.HeartbeatPatch
	switchesOn, answered := body.Enable && !n.Enable, false
	if switchesOn {
		patch, err = a.probeNode(c, &next)
		// A server that is down may be switched on and is waited for; one in use elsewhere may not.
		if conflict := (*service.NodeConflictError)(nil); errors.As(err, &conflict) {
			jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.update"), err)
			return
		}
		answered = err == nil
	}
	if answered {
		err = a.nodeService.SwitchOnAnswering(id, patch)
	} else {
		err = a.nodeService.SetEnable(id, body.Enable)
	}
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.update"), err)
		return
	}
	a.applyNodeEgress(n, &next)
	if answered {
		a.recordProbe(c, id, patch)
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.update"), nil)
}

func (a *NodeController) inbounds(c *gin.Context) {
	n, ok := middleware.BindAndValidate[service.NodeMutationRequest](c)
	if !ok {
		return
	}
	runtimeNode, err := a.nodeService.RuntimeNodeFromRequest(n.Id, n)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	options, err := a.nodeService.GetRemoteInboundOptions(ctx, runtimeNode)
	jsonObj(c, options, err)
}

func (a *NodeController) test(c *gin.Context) {
	n, ok := middleware.BindAndValidate[service.NodeMutationRequest](c)
	if !ok {
		return
	}
	runtimeNode, err := a.nodeService.RuntimeNodeFromRequest(n.Id, n)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.test"), err)
		return
	}

	patch, err := a.probeNode(c, runtimeNode)
	jsonObj(c, patch.ToUI(err == nil), nil)
}

func (a *NodeController) certFingerprint(c *gin.Context) {
	n, ok := middleware.BindAndValidate[service.NodeMutationRequest](c)
	if !ok {
		return
	}
	runtimeNode, err := a.nodeService.NodeFromRequestForCertificate(n)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.test"), err)
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 6*time.Second)
	defer cancel()
	fp, err := a.nodeService.FetchCertFingerprint(ctx, runtimeNode)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.test"), err)
		return
	}
	jsonObj(c, fp, nil)
}

func (a *NodeController) probe(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	n, err := a.nodeService.GetById(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 6*time.Second)
	defer cancel()
	patch, probeErr := a.nodeService.Probe(ctx, n)
	if probeErr != nil {
		patch.Status = "offline"
	} else {
		patch.Status = "online"
	}
	updated, err := a.nodeService.UpdateHeartbeatForManualProbe(c.Request.Context(), n, patch)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.test"), err)
		return
	}
	if !updated {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.test"), service.ErrStaleNodeHeartbeat)
		return
	}
	jsonObj(c, patch.ToUI(probeErr == nil), nil)
}

func (a *NodeController) updatePanel(c *gin.Context) {
	var req struct {
		Ids     []int  `json:"ids"`
		Dev     *bool  `json:"dev"`
		Channel string `json:"channel"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if len(req.Ids) == 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), fmt.Errorf("no nodes selected"))
		return
	}
	channel := strings.TrimSpace(req.Channel)
	if channel != "" && req.Dev != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), fmt.Errorf("channel cannot be combined with dev"))
		return
	}
	var opts service.PanelUpdateOptions
	switch channel {
	case "":
		// Legacy contract: omitted/null/false dev omits the wire field; true requests dev.
		if req.Dev != nil && *req.Dev {
			opts = service.PanelUpdateOptions{Mode: service.PanelUpdateExplicitChannel, Dev: true}
		} else {
			opts = service.PanelUpdateOptions{Mode: service.PanelUpdateLegacy}
		}
	case "preserve":
		opts = service.PanelUpdateOptions{
			Mode:          service.PanelUpdatePreserveChannel,
			ResolveLatest: a.panelService.LatestPublishedVersion,
		}
	case "stable":
		opts = service.PanelUpdateOptions{
			Mode:                     service.PanelUpdateExplicitChannel,
			Dev:                      false,
			ValidateExplicitReceiver: true,
		}
	case "dev":
		opts = service.PanelUpdateOptions{
			Mode:                     service.PanelUpdateExplicitChannel,
			Dev:                      true,
			ValidateExplicitReceiver: true,
		}
	default:
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), fmt.Errorf("invalid update channel %q", channel))
		return
	}
	results, err := a.nodeService.UpdatePanelsWithOptions(req.Ids, opts)
	jsonMsgObj(c, I18nWeb(c, "pages.nodes.toasts.updateStarted"), results, err)
}

func (a *NodeController) restartXray(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "pages.nodes.restartXray"), fmt.Errorf("invalid node ID"))
		return
	}
	err = a.nodeService.RestartXray(c.Request.Context(), id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.restartXray"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.xrayRestarted"), nil)
}

func (a *NodeController) restartPanel(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "pages.nodes.restartPanel"), fmt.Errorf("invalid node ID"))
		return
	}
	err = a.nodeService.RestartPanel(c.Request.Context(), id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.restartPanel"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.panelRestartAccepted"), nil)
}

func (a *NodeController) history(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	metric := c.Param("metric")
	if !slices.Contains(service.NodeMetricKeys, metric) {
		jsonMsg(c, "invalid metric", fmt.Errorf("unknown metric"))
		return
	}
	bucket, err := strconv.Atoi(c.Param("bucket"))
	if err != nil || bucket <= 0 || !service.IsAllowedHistoryBucket(bucket) {
		jsonMsg(c, "invalid bucket", fmt.Errorf("unsupported bucket"))
		return
	}
	jsonObj(c, a.nodeService.AggregateNodeMetric(id, metric, bucket, 60), nil)
}

func (a *NodeController) pendingDeletes(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), service.ErrInvalidNodeID)
		return
	}
	var req service.NodePendingDeletesRequest
	if c.Request.Body != nil {
		dec := json.NewDecoder(c.Request.Body)
		if decErr := dec.Decode(&req); decErr != nil {
			if !errors.Is(decErr, io.EOF) {
				var maxErr *http.MaxBytesError
				if errors.As(decErr, &maxErr) {
					c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"success": false, "msg": "request body too large"})
					return
				}
				jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), service.ErrInvalidPendingDeletesQuery)
				return
			}
		} else {
			var extra any
			if trailErr := dec.Decode(&extra); trailErr != io.EOF {
				jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), service.ErrInvalidPendingDeletesQuery)
				return
			}
		}
	}
	params := service.NodePendingDeletesParams{
		AfterEmail: req.AfterEmail,
	}
	if req.Limit != nil {
		if *req.Limit <= 0 {
			jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), service.ErrInvalidPendingDeletesQuery)
			return
		}
		params.Limit = *req.Limit
	}
	if req.IncludeSummary != nil {
		params.IncludeSummary = *req.IncludeSummary
	} else {
		params.IncludeSummary = params.AfterEmail == ""
	}

	page, err := a.nodeService.GetNodePendingDeletes(c.Request.Context(), id, params)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.toasts.obtain"), sanitizePendingDeletesError(err))
		return
	}
	jsonObj(c, page, nil)
}

func sanitizePendingDeletesError(err error) error {
	switch {
	case errors.Is(err, service.ErrInvalidNodeID):
		return service.ErrInvalidNodeID
	case errors.Is(err, service.ErrNodeNotFound):
		return service.ErrNodeNotFound
	case errors.Is(err, service.ErrInvalidPendingDeletesQuery):
		return service.ErrInvalidPendingDeletesQuery
	case errors.Is(err, context.Canceled):
		return errors.New("request canceled")
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("request timed out")
	default:
		return errors.New("failed to load pending node deletes")
	}
}

// sharedRouting returns the routing rules this panel keeps on its selected nodes.
func (a *NodeController) sharedRouting(c *gin.Context) {
	shared, err := a.nodeService.GetSharedRouting()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	jsonObj(c, shared, nil)
}

// saveSharedRouting stores the rule list and the nodes that must hold it; the node
// sync job then delivers it and removes it from the nodes that were deselected.
func (a *NodeController) saveSharedRouting(c *gin.Context) {
	var req struct {
		Rules   json.RawMessage `json:"rules"`
		NodeIds []int           `json:"nodeIds"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, sharedRoutingBodyLimit)
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.routing.saved"), err)
		return
	}
	shared, err := a.nodeService.SaveSharedRouting(req.Rules, req.NodeIds)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.nodes.routing.saved"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.nodes.routing.saved"), shared, nil)
}
