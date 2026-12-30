package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/util/version"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/panel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/proto"
)

var oversizedNodePresenceReports atomic.Uint64

var filenameRegex = regexp.MustCompile(`^[a-zA-Z0-9_\-.]+$`)

// ServerController handles server management and status-related operations.
type ServerController struct {
	BaseController

	serverService      service.ServerService
	settingService     service.SettingService
	panelService       panel.PanelService
	xrayMetricsService service.XrayMetricsService
}

// NewServerController creates a new ServerController, initializes routes, and starts background tasks.
func NewServerController(g *gin.RouterGroup) *ServerController {
	a := &ServerController{}
	service.RestoreSystemMetrics()
	a.initRouter(g)
	a.startTask()
	return a
}

// initRouter sets up the routes for server status, Xray management, and utility endpoints.
func (a *ServerController) initRouter(g *gin.RouterGroup) {
	g.GET("/status", a.status)
	g.GET("/cpuHistory/:bucket", a.getCpuHistoryBucket)
	g.GET("/history/:metric/:bucket", a.getMetricHistoryBucket)
	g.GET("/overviewHistory/:bucket", a.getOverviewHistoryBucket)
	g.GET("/xrayMetricsState", a.getXrayMetricsState)
	g.GET("/xrayMetricsHistory/:metric/:bucket", a.getXrayMetricsHistoryBucket)
	g.GET("/xrayObservatory", a.getXrayObservatory)
	g.GET("/xrayObservatoryHistory/:tag/:bucket", a.getXrayObservatoryHistoryBucket)
	g.GET("/getXrayVersion", a.getXrayVersion)
	g.GET("/getPanelUpdateInfo", a.getPanelUpdateInfo)
	g.GET("/getUpdateStatus", a.getUpdateStatus)
	g.GET("/getConfigJson", a.getConfigJson)
	g.GET("/getDb", a.getDb)
	g.GET("/getMigration", a.getMigration)
	g.GET("/getNewUUID", a.getNewUUID)
	g.GET("/getWebCertFiles", a.getWebCertFiles)
	g.GET("/descendants", a.descendants)
	g.GET("/getNewX25519Cert", a.getNewX25519Cert)
	g.GET("/getNewmldsa65", a.getNewmldsa65)
	g.GET("/getNewmlkem768", a.getNewmlkem768)
	g.GET("/getNewVlessEnc", a.getNewVlessEnc)
	g.GET("/clientIps", a.getClientIps)
	g.GET("/fail2banStatus", a.getFail2banStatus)
	g.GET("/networkInterfaces", a.getNetworkInterfaces)

	g.POST("/stopXrayService", a.stopXrayService)
	g.POST("/restartXrayService", a.restartXrayService)
	g.POST("/dropDepletedSessions", a.dropDepletedSessions)
	g.POST("/installXray/:version", a.installXray)
	g.POST("/updatePanel", a.updatePanel)
	g.POST("/setUpdateChannel", a.setUpdateChannel)
	g.POST("/updateGeofile", a.updateGeofile)
	g.POST("/updateGeofile/:fileName", a.updateGeofile)
	g.POST("/logs/:count", a.getLogs)
	g.POST("/xraylogs/:count", a.getXrayLogs)
	g.POST("/amneziawglogs/:count", a.getAmneziaWGLogs)
	g.POST("/importDB", a.importDB)
	g.POST("/getNewEchCert", a.getNewEchCert)
	g.POST("/getCertHash", a.getCertHash)
	g.POST("/getRemoteCertHash", a.getRemoteCertHash)
	g.POST("/scanRealityTarget", a.scanRealityTarget)
	g.POST("/scanRealityTargets", a.scanRealityTargets)
	g.POST("/clientIps", a.setClientIps)
}

// startTask registers the @2s ticker that refreshes server status, samples
// xray metrics, and pushes the new snapshot to all websocket subscribers.
// State + sampling live in ServerService; the controller only orchestrates
// the cross-service side effects (xrayMetrics sample + websocket broadcast).
func (a *ServerController) startTask() {
	c := global.GetWebServer().GetCron()
	_, _ = c.AddFunc("@every 2s", func() {
		status := a.serverService.RefreshStatus()
		if status == nil {
			return
		}
		a.xrayMetricsService.Sample(time.Now())
		websocket.BroadcastStatus(status)
	})
	_, _ = c.AddFunc("@every 1m", func() {
		if err := service.PersistSystemMetrics(); err != nil {
			logger.Warning("persist system metrics failed:", err)
		}
	})
}

// status returns the current server status information.
func (a *ServerController) status(c *gin.Context) {
	status := service.StatusWithSampleAge(a.serverService.CurrentStatus())
	c.Writer.Header().Add("Vary", xray.NodeOnlineHeader)
	scope := c.GetString("api_token_scope")
	writePlainStatus := func() {
		writeNodeObj(c, status, nil, func() *nodepb.Envelope {
			return &nodepb.Envelope{
				Obj: &nodepb.Envelope_ServerStatus{
					ServerStatus: &nodepb.ServerStatusResponse{
						Status: service.ServerStatusToProto(status),
					},
				},
			}
		})
	}
	if scope != model.ApiScopeAdmin && scope != model.ApiScopeNodeSync && scope != model.ApiScopeNodeAdmin {
		writePlainStatus()
		return
	}
	c.Header(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
	if status == nil || c.GetHeader(xray.NodeOnlineHeader) != xray.NodeOnlineVersion {
		writePlainStatus()
		return
	}
	c.Header("Cache-Control", "no-store")
	if wantsProtobufResponse(c) {
		report := (&service.InboundService{}).HeartbeatOnlineReport(status.PanelGuid, time.Now())
		pbReport := runtime.NodeOnlineReportToProto(&report)
		if reportBytes := proto.Size(pbReport); reportBytes > xray.NodeOnlineMaxReportBytes {
			if n := oversizedNodePresenceReports.Add(1); snapshotdiag.Milestone(n) {
				logger.Warningf("node presence source outcome=report_too_large report_bytes=%d limit_bytes=%d total=%d", reportBytes, xray.NodeOnlineMaxReportBytes, n)
			}
			pbReport = nil
		}
		writeProtoEnvelope(c, http.StatusOK, &nodepb.Envelope{
			Success: true,
			Obj: &nodepb.Envelope_ServerStatus{
				ServerStatus: &nodepb.ServerStatusResponse{
					Status:     service.ServerStatusToProto(status),
					NodeOnline: pbReport,
				},
			},
		})
		return
	}
	report, err := json.Marshal((&service.InboundService{}).HeartbeatOnlineReport(status.PanelGuid, time.Now()))
	if len(report) > xray.NodeOnlineMaxReportBytes {
		if n := oversizedNodePresenceReports.Add(1); snapshotdiag.Milestone(n) {
			logger.Warningf("node presence source outcome=report_too_large report_bytes=%d limit_bytes=%d total=%d", len(report), xray.NodeOnlineMaxReportBytes, n)
		}
	}
	if err != nil || len(report) > xray.NodeOnlineMaxReportBytes {
		report = []byte("null")
	}
	c.JSON(http.StatusOK, struct {
		entity.Msg
		Online json.RawMessage `json:"nodeOnline"`
	}{entity.Msg{Success: true, Obj: status}, report})
}

func (a *ServerController) getFail2banStatus(c *gin.Context) {
	jsonObj(c, a.serverService.GetFail2banStatus(), nil)
}

func (a *ServerController) getNetworkInterfaces(c *gin.Context) {
	interfaces, err := a.serverService.GetNetworkInterfaces()
	jsonObj(c, interfaces, err)
}

func parseHistoryBucket(c *gin.Context) (int, bool) {
	bucket, err := strconv.Atoi(c.Param("bucket"))
	if err != nil || bucket <= 0 || !service.IsAllowedHistoryBucket(bucket) {
		jsonMsg(c, "invalid bucket", fmt.Errorf("unsupported bucket"))
		return 0, false
	}
	return bucket, true
}

// getCpuHistoryBucket retrieves aggregated CPU usage history based on the specified time bucket.
// Kept for back-compat; new callers should use /history/cpu/:bucket which
// returns {"t","v"} (uniform across all metrics) instead of {"t","cpu"}.
func (a *ServerController) getCpuHistoryBucket(c *gin.Context) {
	bucket, ok := parseHistoryBucket(c)
	if !ok {
		return
	}
	jsonObj(c, a.serverService.AggregateCpuHistory(bucket, 60), nil)
}

// getMetricHistoryBucket returns up to 60 buckets of history for a single
// system metric (cpu, mem, netUp, netDown, online, load1/5/15). The
// SystemHistoryModal calls one endpoint per active tab.
func (a *ServerController) getMetricHistoryBucket(c *gin.Context) {
	metric := c.Param("metric")
	if !slices.Contains(service.SystemMetricKeys, metric) {
		jsonMsg(c, "invalid metric", fmt.Errorf("unknown metric"))
		return
	}
	bucket, ok := parseHistoryBucket(c)
	if !ok {
		return
	}
	jsonObj(c, a.serverService.AggregateSystemMetric(metric, bucket, 60), nil)
}

func (a *ServerController) getOverviewHistoryBucket(c *gin.Context) {
	bucket, ok := parseHistoryBucket(c)
	if !ok {
		return
	}
	jsonObj(c, a.serverService.AggregateOverviewHistory(bucket, 60), nil)
}

func (a *ServerController) getXrayMetricsState(c *gin.Context) {
	jsonObj(c, a.xrayMetricsService.State(), nil)
}

func (a *ServerController) getXrayMetricsHistoryBucket(c *gin.Context) {
	metric := c.Param("metric")
	if !slices.Contains(service.XrayMetricKeys, metric) {
		jsonMsg(c, "invalid metric", fmt.Errorf("unknown metric"))
		return
	}
	bucket, ok := parseHistoryBucket(c)
	if !ok {
		return
	}
	jsonObj(c, a.xrayMetricsService.AggregateMetric(metric, bucket, 60), nil)
}

func (a *ServerController) getXrayObservatory(c *gin.Context) {
	jsonObj(c, a.xrayMetricsService.ObservatorySnapshot(), nil)
}

func (a *ServerController) getXrayObservatoryHistoryBucket(c *gin.Context) {
	tag := c.Param("tag")
	if !a.xrayMetricsService.HasObservatoryTag(tag) {
		jsonMsg(c, "invalid tag", fmt.Errorf("unknown observatory tag"))
		return
	}
	bucket, ok := parseHistoryBucket(c)
	if !ok {
		return
	}
	jsonObj(c, a.xrayMetricsService.AggregateObservatory(tag, bucket, 60), nil)
}

func (a *ServerController) getXrayVersion(c *gin.Context) {
	versions, err := a.serverService.GetXrayVersionsCached()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "getVersion"), err)
		return
	}
	jsonObj(c, versions, nil)
}

// getPanelUpdateInfo retrieves the current and latest panel version.
func (a *ServerController) getPanelUpdateInfo(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	channel := strings.TrimSpace(c.Query("channel"))
	if channel != "" {
		var (
			info *panel.PanelUpdateInfo
			err  error
		)
		switch channel {
		case string(version.ChannelStable):
			info, err = a.panelService.GetUpdateInfoForChannel(version.ChannelStable)
		case string(version.ChannelDev):
			info, err = a.panelService.GetUpdateInfoForChannel(version.ChannelDev)
		default:
			jsonMsg(c, "invalid data", fmt.Errorf("invalid update channel %q", channel))
			return
		}
		if err != nil {
			logger.Debug("panel update check failed:", err)
			c.JSON(http.StatusOK, entity.Msg{Success: false})
			return
		}
		jsonObj(c, info, nil)
		return
	}

	info := &panel.PanelUpdateInfo{
		Channel:        "stable",
		CurrentVersion: config.GetBaseVersion(),
		LatestVersion:  config.GetBaseVersion(),
	}
	type officialResult struct {
		info *panel.PanelUpdateInfo
		err  error
	}
	deadline := time.Now().Add(6 * time.Second)
	branch := c.Query("branch")
	type repoResult struct {
		info *panel.RepoUpdateInfo
		err  error
	}
	repoCh := make(chan repoResult, 1)
	go func() {
		got, err := a.panelService.GetRepoUpdateInfo(branch)
		repoCh <- repoResult{info: got, err: err}
	}()
	officialCh := make(chan officialResult, 1)
	go func() {
		got, err := a.panelService.GetUpdateInfo()
		officialCh <- officialResult{info: got, err: err}
	}()
	select {
	case result := <-officialCh:
		if result.err != nil {
			logger.Debug("panel update check failed:", result.err)
		} else if result.info != nil {
			info = result.info
		}
	case <-time.After(2 * time.Second):
		logger.Warning("panel update check timed out; returning cached/local version")
	}

	repoWait := time.Until(deadline)
	if repoWait < 0 {
		repoWait = 0
	}
	select {
	case result := <-repoCh:
		if result.err != nil {
			logger.Warning("repo update info failed:", result.err)
			info.RepoError = result.err.Error()
		} else {
			info.Repo = result.info
			for _, warning := range result.info.Warnings {
				logger.Warning("repo update warning:", warning)
			}
		}
	case <-time.After(repoWait):
		logger.Warning("repo update info timed out; check the panel outbound/network")
		info.RepoError = "update repository request timed out; check the panel outbound and network access"
	}
	jsonObj(c, info, nil)
}

const (
	installXrayRoute     = "/panel/api/server/installXray/:version"
	installXrayWriterKey = "installXrayResponseController"
)

// Transport write deadline leaves headroom past the 12m pre-swap budget for swap
// and reply delivery; upstream reverse proxies may enforce a shorter limit.
var (
	installXrayWriteTimeout = 15 * time.Minute
	installXrayReplyTimeout = 30 * time.Second
)

var updateXrayForInstall = func(s *service.ServerService, ctx context.Context, version string) error {
	return s.UpdateXrayContext(ctx, version)
}

// CaptureInstallXrayWriter preserves access to the transport's write deadline.
// Register it before gzip, whose writer does not expose the underlying writer.
func CaptureInstallXrayWriter(basePath string) gin.HandlerFunc {
	route := strings.TrimRight(basePath, "/") + installXrayRoute
	return func(c *gin.Context) {
		if c.FullPath() == route {
			c.Set(installXrayWriterKey, http.NewResponseController(c.Writer))
		}
	}
}

// installXray installs or updates Xray to the specified version.
func (a *ServerController) installXray(c *gin.Context) {
	var deadlines *http.ResponseController
	if response, ok := c.Get(installXrayWriterKey); ok {
		deadlines, _ = response.(*http.ResponseController)
	}
	if deadlines == nil {
		deadlines = http.NewResponseController(c.Writer)
	}
	_ = deadlines.SetWriteDeadline(time.Now().Add(installXrayWriteTimeout))

	version := c.Param("version")
	err := updateXrayForInstall(&a.serverService, c.Request.Context(), version)
	_ = deadlines.SetWriteDeadline(time.Now().Add(installXrayReplyTimeout))
	jsonMsg(c, I18nWeb(c, "pages.index.xraySwitchVersionPopover"), err)
}

// updatePanel starts a panel self-update. With no "dev" form value it follows
// this panel's own channel setting; an explicit "dev" (sent by the master node
// updater) overrides it for this run. The response's runId identifies this
// update for a later getUpdateStatus poll.
func (a *ServerController) updatePanel(c *gin.Context) {
	var runID int64
	var err error
	if isProtobufRequest(c) {
		var pbReq nodepb.UpdatePanelRequest
		if perr := readProtoBody(c, 4096, &pbReq, nil); perr != nil {
			jsonMsg(c, "invalid data", perr)
			return
		}
		if pbReq.Dev == nil {
			runID, err = a.panelService.StartUpdate()
		} else {
			runID, err = a.panelService.StartUpdateChannel(*pbReq.Dev)
		}
	} else {
		devParam := c.PostForm("dev")
		switch {
		case c.PostForm("action") == "rollback":
			runID, err = a.panelService.StartRepoRollback()
		case c.PostForm("branch") != "" || c.PostForm("commit") != "":
			runID, err = a.panelService.StartRepoUpdate(c.PostForm("branch"), c.PostForm("commit"))
		case devParam == "":
			runID, err = a.panelService.StartUpdate()
		default:
			dev, perr := strconv.ParseBool(devParam)
			if perr != nil {
				jsonMsg(c, "invalid data", perr)
				return
			}
			runID, err = a.panelService.StartUpdateChannel(dev)
		}
	}
	var obj any
	msgKey := "pages.index.panelUpdateFailedTitle"
	if err == nil {
		msgKey = "pages.index.panelUpdateStartedPopover"
		obj = gin.H{"runId": strconv.FormatInt(runID, 10)}
	}
	writeNodeMsgObj(c, I18nWeb(c, msgKey), obj, err, func() *nodepb.Envelope {
		if err != nil {
			return &nodepb.Envelope{}
		}
		return &nodepb.Envelope{
			Obj: &nodepb.Envelope_UpdatePanel{
				UpdatePanel: &nodepb.UpdatePanelResult{RunId: strconv.FormatInt(runID, 10)},
			},
		}
	})
}

// getUpdateStatus reports the outcome of the most recently launched panel
// self-update (see updatePanel). Compare the returned runId against the one
// updatePanel returned to tell this run's result apart from a stale one.
func (a *ServerController) getUpdateStatus(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	jsonObj(c, a.panelService.GetUpdateStatus(), nil)
}

// setUpdateChannel toggles whether self-update tracks the rolling dev release.
func (a *ServerController) setUpdateChannel(c *gin.Context) {
	dev, err := strconv.ParseBool(c.PostForm("dev"))
	if err != nil {
		jsonMsg(c, "invalid data", err)
		return
	}
	err = a.settingService.SetDevChannelEnable(dev)
	jsonMsg(c, I18nWeb(c, "pages.index.updateChannelChanged"), err)
}

// updateGeofile updates the specified geo file for Xray.
func (a *ServerController) updateGeofile(c *gin.Context) {
	fileName := c.Param("fileName")

	if fileName != "" && !a.serverService.IsValidGeofileName(fileName) {
		jsonMsg(c, I18nWeb(c, "pages.index.geofileUpdatePopover"),
			fmt.Errorf("invalid filename: contains unsafe characters or path traversal patterns"))
		return
	}

	err := a.serverService.UpdateGeofile(fileName)
	jsonMsg(c, I18nWeb(c, "pages.index.geofileUpdatePopover"), err)
}

// stopXrayService stops the Xray service.
func (a *ServerController) stopXrayService(c *gin.Context) {
	err := a.serverService.StopXrayService()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.xray.stopError"), err)
		websocket.BroadcastXrayState("error", err.Error())
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.xray.stopSuccess"), err)
	websocket.BroadcastXrayState("stop", "")
	websocket.BroadcastNotification(
		I18nWeb(c, "pages.xray.stopSuccess"),
		"Xray service has been stopped",
		"warning",
	)
}

const maxDepletionPayloadBytes = 1 << 20 // 1 MiB

// decodeDepletionEmails falls back to checking the full served roster when
// the optional client-depletion payload is unusable (#7411).
func decodeDepletionEmails(body io.Reader, limit int64) ([]string, bool, string) {
	if body == nil {
		return nil, false, ""
	}
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, true, fmt.Sprintf("read body: %v", err)
	}
	if int64(len(raw)) > limit {
		return nil, true, fmt.Sprintf("payload exceeds %d bytes", limit)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, false, ""
	}
	var payload struct {
		Emails []string `json:"emails"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, true, fmt.Sprintf("invalid json: %v", err)
	}
	return payload.Emails, false, ""
}

func decodeDepletionEmailsProto(body io.Reader, limit int64) ([]string, bool, string) {
	if body == nil {
		return nil, false, ""
	}
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, true, fmt.Sprintf("read body: %v", err)
	}
	if int64(len(raw)) > limit {
		return nil, true, fmt.Sprintf("payload exceeds %d bytes", limit)
	}
	if len(raw) == 0 {
		return nil, false, ""
	}
	if err := nodepb.ValidateRepeatedCount(raw, 1, 1<<20); err != nil {
		return nil, true, fmt.Sprintf("invalid protobuf: %v", err)
	}
	var pbReq nodepb.DepletionEmailsRequest
	if err := proto.Unmarshal(raw, &pbReq); err != nil {
		return nil, true, fmt.Sprintf("invalid protobuf: %v", err)
	}
	return pbReq.Emails, false, ""
}

func writeDepletionCodeFailure(c *gin.Context, err error, code string) {
	if wantsProtobufResponse(c) {
		writeProtoEnvelope(c, http.StatusOK, &nodepb.Envelope{
			Success: false,
			Msg:     err.Error(),
			Code:    code,
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": false,
		"msg":     err.Error(),
		"obj":     nil,
		"code":    code,
	})
}

func (a *ServerController) dropDepletedSessions(c *gin.Context) {
	var payload struct {
		Guid   string   `json:"guid"`
		Emails []string `json:"emails"`
	}
	if isProtobufRequest(c) {
		var pbReq nodepb.DropDepletedSessionsRequest
		if err := readProtoBody(c, maxDepletionPayloadBytes, &pbReq, func(raw []byte) error {
			return nodepb.ValidateRepeatedCount(raw, 2, 1<<20)
		}); err != nil || len(pbReq.Emails) == 0 {
			jsonMsg(c, "", errors.New("invalid depletion cutoff payload"))
			return
		}
		payload.Guid = pbReq.Guid
		payload.Emails = pbReq.Emails
	} else {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxDepletionPayloadBytes)
		raw, err := io.ReadAll(c.Request.Body)
		if err != nil || json.Unmarshal(raw, &payload) != nil || len(payload.Emails) == 0 {
			jsonMsg(c, "", errors.New("invalid depletion cutoff payload"))
			return
		}
	}
	guid, err := (&service.SettingService{}).GetPanelGuid()
	if err != nil || payload.Guid == "" || payload.Guid != guid {
		jsonMsg(c, "", errors.New("depletion cutoff receiver identity mismatch"))
		return
	}
	err = a.serverService.ConfirmDepletionCutoffContext(c.Request.Context(), payload.Emails)
	switch {
	case errors.Is(err, service.ErrDepletionDesiredStatePending):
		writeDepletionCodeFailure(c, err, wirecodec.DepletionDesiredStatePendingCode)
		return
	case errors.Is(err, service.ErrDepletionReceiverBusy):
		writeDepletionCodeFailure(c, err, wirecodec.DepletionReceiverBusyCode)
		return
	}
	jsonMsg(c, "", err)
}

// restartXrayService restarts the Xray service, or coalesces a remote depletion drop.
func (a *ServerController) restartXrayService(c *gin.Context) {
	if c.Query("reason") == string(service.XrayOriginClientDepletion) {
		var body io.Reader
		if c.Request != nil {
			body = c.Request.Body
		}
		var emails []string
		var fallback bool
		var reason string
		if isProtobufRequest(c) {
			emails, fallback, reason = decodeDepletionEmailsProto(body, maxDepletionPayloadBytes)
		} else {
			emails, fallback, reason = decodeDepletionEmails(body, maxDepletionPayloadBytes)
		}
		if fallback {
			logger.Warningf("drop depleted xray sessions: %s; checking the full served roster", reason)
		}
		err := a.serverService.DropDepletedSessionsContext(c.Request.Context(), emails)
		if errors.Is(err, service.ErrDepletionReceiverBusy) {
			writeDepletionCodeFailure(c, err, wirecodec.DepletionReceiverBusyCode)
			return
		}
		if err != nil {
			jsonMsg(c, I18nWeb(c, "pages.xray.restartError"), err)
			websocket.BroadcastXrayState("error", err.Error())
			return
		}
		jsonMsg(c, I18nWeb(c, "pages.xray.restartSuccess"), nil)
		if (&service.XrayService{}).IsXrayRunning() {
			websocket.BroadcastXrayState("running", "")
		}
		return
	}
	err := a.serverService.RestartXrayService()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.xray.restartError"), err)
		websocket.BroadcastXrayState("error", err.Error())
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.xray.restartSuccess"), err)
	websocket.BroadcastXrayState("running", "")
	websocket.BroadcastNotification(
		I18nWeb(c, "pages.xray.restartSuccess"),
		"Xray service has been restarted successfully",
		"success",
	)
}

// getLogs retrieves the application logs based on count, level, and syslog filters.
func (a *ServerController) getLogs(c *gin.Context) {
	logs := a.serverService.GetLogs(c.Param("count"), c.PostForm("level"), c.PostForm("syslog"))
	jsonObj(c, logs, nil)
}

// getXrayLogs retrieves Xray logs with filtering options for direct, blocked, and proxy traffic.
func (a *ServerController) getXrayLogs(c *gin.Context) {
	freedoms, blackholes := a.serverService.GetDefaultLogOutboundTags()
	logs := a.serverService.GetXrayLogs(
		c.Param("count"),
		c.PostForm("filter"),
		c.PostForm("showDirect"),
		c.PostForm("showBlocked"),
		c.PostForm("showProxy"),
		freedoms,
		blackholes,
	)
	jsonObj(c, logs, nil)
}

// getAmneziaWGLogs retrieves the live AmneziaWG peer activity and the panel's
// own AmneziaWG event lines, optionally narrowed by a free-text filter.
func (a *ServerController) getAmneziaWGLogs(c *gin.Context) {
	logs := a.serverService.GetAmneziaWGLogs(c.Param("count"), c.PostForm("filter"))
	jsonObj(c, logs, nil)
}

// getConfigJson retrieves the Xray configuration as JSON.
func (a *ServerController) getConfigJson(c *gin.Context) {
	configJson, err := a.serverService.GetConfigJson()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.getConfigError"), err)
		return
	}
	jsonObj(c, configJson, nil)
}

// getDb downloads the database file.
func (a *ServerController) getDb(c *gin.Context) {
	db, err := a.serverService.GetDb()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.getDatabaseError"), err)
		return
	}

	filename := a.serverService.BackupFilename(c.Request.Host)
	if !filenameRegex.MatchString(filename) {
		_ = c.AbortWithError(http.StatusBadRequest, fmt.Errorf("invalid filename"))
		return
	}

	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", "attachment; filename="+filename)
	_, _ = c.Writer.Write(db)
}

// getMigration downloads a cross-engine migration file: a .dump on SQLite or a
// .db SQLite database on PostgreSQL, so the data can seed the other backend.
func (a *ServerController) getMigration(c *gin.Context) {
	data, filename, err := a.serverService.GetMigration()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.getDatabaseError"), err)
		return
	}
	if !filenameRegex.MatchString(filename) {
		_ = c.AbortWithError(http.StatusBadRequest, fmt.Errorf("invalid filename"))
		return
	}

	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", "attachment; filename="+filename)
	_, _ = c.Writer.Write(data)
}

// importDB imports a database file and restarts the Xray service.
func (a *ServerController) importDB(c *gin.Context) {
	file, _, err := c.Request.FormFile("db")
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.readDatabaseError"), err)
		return
	}
	defer file.Close()
	// Absent field keeps this machine's own listen addresses, certificates and
	// node identity: the safe default for the common case of moving a config to
	// a new host. Send keepHostSettings=false to clone a machine wholesale.
	keepHostSettings := c.Request.FormValue("keepHostSettings") != "false"
	middleware.ReleaseDatabaseWork(c)
	if err := a.serverService.ImportDBContext(c.Request.Context(), file, keepHostSettings); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.index.importDatabaseError"), err)
		return
	}
	// Startup-registered routes (subPath) must match the restored DB, and the
	// browser's restartPanel follow-up can 401 once the imported users land (#6446).
	_ = a.panelService.RestartPanel(3 * time.Second)
	jsonObj(c, I18nWeb(c, "pages.index.importDatabaseSuccess"), nil)
}

// descendants publishes read-only summaries of the nodes this panel manages so
// a parent panel can surface them as transitive sub-nodes in a chained
// topology. Called by the parent via the node's API token (#4983).
func (a *ServerController) descendants(c *gin.Context) {
	data, err := (&service.NodeService{}).LocalDescendants()
	writeNodeObj(c, data, err, func() *nodepb.Envelope {
		return &nodepb.Envelope{
			Obj: &nodepb.Envelope_Descendants{
				Descendants: runtime.NodeSummaryListToProto(data),
			},
		}
	})
}

// getWebCertFiles returns this panel's own web TLS certificate and key file
// paths. The central panel calls it on a node (via the node's API token) so
// "Set Cert from Panel" can fill a node-assigned inbound with paths that exist
// on the node's filesystem instead of the central panel's — see issue #4854.
func (a *ServerController) getWebCertFiles(c *gin.Context) {
	certFile, err := a.settingService.GetCertFile()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	keyFile, err := a.settingService.GetKeyFile()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	writeNodeObj(c, gin.H{"webCertFile": certFile, "webKeyFile": keyFile}, nil, func() *nodepb.Envelope {
		return &nodepb.Envelope{
			Obj: &nodepb.Envelope_WebCertFiles{
				WebCertFiles: &nodepb.WebCertFiles{
					WebCertFile: certFile,
					WebKeyFile:  keyFile,
				},
			},
		}
	})
}

// getNewX25519Cert generates a new X25519 certificate.
func (a *ServerController) getNewX25519Cert(c *gin.Context) {
	cert, err := a.serverService.GetNewX25519Cert()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.getNewX25519CertError"), err)
		return
	}
	jsonObj(c, cert, nil)
}

// getNewmldsa65 generates a new ML-DSA-65 key.
func (a *ServerController) getNewmldsa65(c *gin.Context) {
	cert, err := a.serverService.GetNewmldsa65()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.getNewmldsa65Error"), err)
		return
	}
	jsonObj(c, cert, nil)
}

// getNewEchCert generates a new ECH certificate for the given SNI.
func (a *ServerController) getNewEchCert(c *gin.Context) {
	cert, err := a.serverService.GetNewEchCert(c.PostForm("sni"))
	if err != nil {
		jsonMsg(c, "get ech certificate", err)
		return
	}
	jsonObj(c, cert, nil)
}

// getCertHash returns the hex SHA-256 of the given certificate (file path or
// inline content) so the panel can fill the pinned-cert field.
func (a *ServerController) getCertHash(c *gin.Context) {
	hashes, err := a.serverService.GetCertHash(c.PostForm("certFile"), c.PostForm("certContent"))
	if err != nil {
		jsonMsg(c, "get cert hash", err)
		return
	}
	jsonObj(c, hashes, nil)
}

// getRemoteCertHash runs `xray tls ping` against the given server and returns
// its live certificate SHA-256 hash(es) for pinning.
func (a *ServerController) getRemoteCertHash(c *gin.Context) {
	allowPrivate := c.PostForm("allowPrivate") == "true"
	hashes, err := a.serverService.GetRemoteCertHash(c.PostForm("server"), c.PostForm("sni"), allowPrivate)
	if errors.Is(err, netsafe.ErrPrivateAddressBlocked) {
		jsonMsgObj(c, "get remote cert hash", gin.H{"privateTarget": true}, err)
		return
	}
	if err != nil {
		jsonMsg(c, "get remote cert hash", err)
		return
	}
	jsonObj(c, hashes, nil)
}

// scanRealityTarget probes the candidate REALITY target with the given sni and
// returns a feasibility verdict; allowPrivate is the panel's confirmed opt-in.
func (a *ServerController) scanRealityTarget(c *gin.Context) {
	xver, _ := strconv.Atoi(c.PostForm("xver"))
	allowPrivate := c.PostForm("allowPrivate") == "true"
	res, err := a.serverService.ScanRealityTarget(c.PostForm("target"), c.PostForm("sni"), xver, allowPrivate)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.scanRealityTargetError"), err)
		return
	}
	jsonObj(c, res, nil)
}

// scanRealityTargets probes the supplied comma-separated targets, or the
// realityScanCandidates setting when empty, ranked by feasibility then latency.
func (a *ServerController) scanRealityTargets(c *gin.Context) {
	res, err := a.serverService.ScanRealityTargets(c.PostForm("targets"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.scanRealityTargetError"), err)
		return
	}
	jsonObj(c, res, nil)
}

// getNewVlessEnc generates a new VLESS encryption key.
func (a *ServerController) getNewVlessEnc(c *gin.Context) {
	out, err := a.serverService.GetNewVlessEnc()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.getNewVlessEncError"), err)
		return
	}
	jsonObj(c, out, nil)
}

// getNewUUID generates a new UUID.
func (a *ServerController) getNewUUID(c *gin.Context) {
	uuidResp, err := a.serverService.GetNewUUID()
	if err != nil {
		jsonMsg(c, "Failed to generate UUID", err)
		return
	}
	jsonObj(c, uuidResp, nil)
}

// getNewmlkem768 generates a new ML-KEM-768 key.
func (a *ServerController) getNewmlkem768(c *gin.Context) {
	out, err := a.serverService.GetNewmlkem768()
	if err != nil {
		jsonMsg(c, "Failed to generate mlkem768 keys", err)
		return
	}
	jsonObj(c, out, nil)
}

func (a *ServerController) getClientIps(c *gin.Context) {
	ips, err := (&service.InboundService{}).GetAllInboundClientIps()
	writeNodeObj(c, ips, err, func() *nodepb.Envelope {
		return &nodepb.Envelope{
			Obj: &nodepb.Envelope_InboundClientIps{
				InboundClientIps: runtime.InboundClientIPsToProto(ips),
			},
		}
	})
}

func (a *ServerController) setClientIps(c *gin.Context) {
	var ips []model.InboundClientIps
	if isProtobufRequest(c) {
		var pbReq nodepb.InboundClientIpsList
		if err := readProtoBody(c, wirecodec.MaxDecodedConfigBytes, &pbReq, func(raw []byte) error {
			return nodepb.ValidateRepeatedCount(raw, 1, 1<<20)
		}); err != nil {
			jsonMsg(c, "invalid data", err)
			return
		}
		ips = runtime.InboundClientIPsFromProto(&pbReq)
	} else if err := c.ShouldBindJSON(&ips); err != nil {
		jsonMsg(c, "invalid data", err)
		return
	}
	err := (&service.InboundService{}).MergeInboundClientIps(ips)
	jsonMsg(c, "Client IPs merged", err)
}
