// Package web provides the main web server implementation for the 3x-ui panel,
// including HTTP/HTTPS serving, routing, templates, and background job scheduling.
package web

import (
	"context"
	"crypto/tls"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgkern"
	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgnet"
	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/mtproto"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/cronspec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/sys"
	"github.com/mhsanaei/3x-ui/v3/internal/web/controller"
	"github.com/mhsanaei/3x-ui/v3/internal/web/job"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/network"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/discord"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/email"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/panel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/tgbot"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/wechat"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"github.com/gin-contrib/gzip"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/robfig/cron/v3"
)

//go:embed translation/*
var i18nFS embed.FS

// distFS embeds the Vite-built frontend (internal/web/dist/). Every user-facing
// HTML route is served straight out of this FS — the legacy Go
// templates and `web/assets/` tree are gone post-Phase 8.

//go:embed all:dist
var distFS embed.FS

var startTime = time.Now()

// A scheduler reload must retain the unacknowledged sample and its collector baselines.
var xrayTrafficJob = job.NewXrayTrafficJob()

func init() {
	service.SetOutgoingTrafficCollector(xrayTrafficJob.CollectOutgoingCore)
}

// cronPanicLogger adapts the package logger to cron's Printf-style logger so a
// panicking scheduled job is recovered and logged instead of crashing the panel.
type cronPanicLogger struct{}

func (cronPanicLogger) Printf(format string, args ...any) { logger.Errorf(format, args...) }

// wrapDistFS serves the embedded `dist/assets` tree (Vite's bundled JS/CSS) as the panel's
// `/assets/` route; a named field keeps embed.FS's ReadFile, rooted at `dist`, unpromoted.
type wrapDistFS struct {
	dist embed.FS
}

func (f *wrapDistFS) Open(name string) (fs.File, error) {
	file, err := f.dist.Open("dist/assets/" + name)
	if err != nil {
		return nil, err
	}
	return &wrapAssetsFile{
		File: file,
	}, nil
}

type wrapAssetsFile struct {
	fs.File
}

func (f *wrapAssetsFile) Stat() (fs.FileInfo, error) {
	info, err := f.File.Stat()
	if err != nil {
		return nil, err
	}
	return &wrapAssetsFileInfo{
		FileInfo: info,
	}, nil
}

type wrapAssetsFileInfo struct {
	fs.FileInfo
}

func (f *wrapAssetsFileInfo) ModTime() time.Time {
	return startTime
}

// EmbeddedDist returns the embedded Vite-built frontend filesystem.
// Controllers serve their HTML out of this FS via the dist-page handler
// installed in NewEngine().
func EmbeddedDist() embed.FS {
	return distFS
}

// Server represents the main web server for the 3x-ui panel with controllers, services, and scheduled jobs.
type Server struct {
	httpServer *http.Server
	listener   net.Listener

	index *controller.IndexController
	panel *controller.XUIController
	api   *controller.APIController
	ws    *controller.WebSocketController

	xrayService    service.XrayService
	settingService service.SettingService
	tgbotService   tgbot.Tgbot
	discordService *discord.DiscordService
	discordGateway *discord.GatewayClient
	wechatService  *wechat.Service

	wsHub *websocket.Hub

	bus                  *eventbus.Bus
	cron                 *cron.Cron
	cronGuard            *cronClockGuard
	nodeTrafficJob       *job.NodeTrafficSyncJob
	nodeHeartbeatJob     *job.NodeHeartbeatJob
	discordNotifyEntryID cron.EntryID
	wechatNotifyEntryID  cron.EntryID
	cpuAlarmEntryID      cron.EntryID
	memoryAlarmEntryID   cron.EntryID
	wechatScheduleMu     sync.Mutex
	wechatScheduler      *cron.Cron
	wechatReportSpec     string

	ctx    context.Context
	cancel context.CancelFunc
}

// NewServer installs the share-link provider before anything serves, so an early link request
// no longer gets "sub link provider not registered".
func NewServer(subLinkProvider service.SubLinkProvider) *Server {
	if subLinkProvider != nil {
		service.RegisterSubLinkProvider(subLinkProvider)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		ctx:    ctx,
		cancel: cancel,
	}
}

// initRouter initializes Gin, registers middleware, templates, static
// assets, controllers and returns the configured engine.
func gateDatabaseJob(next cron.Job) cron.Job {
	return cron.FuncJob(func() {
		end, ok := service.BeginDatabaseWork()
		if !ok {
			return
		}
		defer end()
		next.Run()
	})
}

const maxRequestBodyBytes = 10 << 20 // 10 MiB

// panelMaxBodyBytesMiddleware exempts streaming DB restores and 16 MiB
// inbound-move staging routes from the 10 MiB global body cap.
func panelMaxBodyBytesMiddleware() gin.HandlerFunc {
	return middleware.MaxBodyBytes(
		maxRequestBodyBytes,
		"/panel/api/server/importDB",
		runtime.InboundMovePeerPath+"/apply",
		runtime.InboundMovePeerPath+"/preflight",
	)
}

func (s *Server) initRouter() (*gin.Engine, error) {
	if config.IsDebug() {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.DefaultWriter = io.Discard
		gin.DefaultErrorWriter = io.Discard
		gin.SetMode(gin.ReleaseMode)
	}

	engine := gin.Default()
	directHTTPS := s.settingService.DirectHTTPSConfigured()
	sendHSTS := directHTTPS && !config.IsSkipHSTS()
	engine.Use(middleware.SecurityHeadersMiddleware(sendHSTS))
	engine.Use(middleware.DatabaseWork(service.BeginDatabaseWork))

	// Cap request bodies on state-changing requests so a stolen session/API
	// token or a buggy client can't force large allocations or long DB
	// transactions via bulk create/attach/import endpoints. GET/HEAD/OPTIONS
	// carry no body and are left untouched. Database restore legitimately accepts
	// large backups and streams them to disk, so only its exact route suffix is
	// exempt. Follow-up: make the limit a setting.
	engine.Use(panelMaxBodyBytesMiddleware())

	webDomain, err := s.settingService.GetWebDomain()
	if err != nil {
		return nil, err
	}

	if webDomain != "" {
		trustedProxyCIDRs := service.DefaultTrustedProxyCIDRs
		if value, err := s.settingService.GetTrustedProxyCIDRs(); err == nil && strings.TrimSpace(value) != "" {
			trustedProxyCIDRs = value
		}
		engine.Use(middleware.DomainValidatorMiddleware(webDomain, trustedProxyCIDRs))
	}

	secret, err := s.settingService.GetSecret()
	if err != nil {
		return nil, err
	}

	basePath, err := s.settingService.GetBasePath()
	if err != nil {
		return nil, err
	}
	assetsBasePath := basePath + "assets/"
	engine.Use(controller.CaptureInboundPeerExportWriter(basePath))
	engine.Use(controller.CaptureInstallXrayWriter(basePath))
	// The bundles are served below from a gzip copy made once per file: compressing them
	// per request lets every stalled download pin its own compressor until WriteTimeout.
	engine.Use(gzip.Gzip(gzip.DefaultCompression, gzip.WithExcludedPaths([]string{assetsBasePath})))

	store := cookie.NewStore(secret)
	// Configure default session cookie options, including expiration (MaxAge)
	sessionOptions := sessions.Options{
		Path:     basePath,
		HttpOnly: true,
		Secure:   directHTTPS,
		SameSite: http.SameSiteLaxMode,
	}
	if sessionMaxAge, err := s.settingService.GetSessionMaxAge(); err == nil && sessionMaxAge > 0 {
		sessionOptions.MaxAge = sessionMaxAge * 60 // minutes -> seconds
	}
	store.Options(sessionOptions)
	engine.Use(sessions.Sessions("3x-ui", store))
	engine.Use(func(c *gin.Context) {
		c.Set("base_path", basePath)
	})
	engine.Use(func(c *gin.Context) {
		uri := c.Request.RequestURI
		if strings.HasPrefix(uri, assetsBasePath) {
			c.Header("Cache-Control", "max-age=31536000")
		}
	})

	// init i18n — still used by backend strings (errors, log messages,
	// SubPage menu entries) even though the Go template engine is gone.
	err = locale.InitLocalizer(i18nFS, &s.settingService)
	if err != nil {
		return nil, err
	}

	engine.Use(locale.LocalizerMiddleware())

	// `/assets/` serves the Vite-built bundle. In dev we pull from disk
	// so the Vite watcher's incremental rebuilds show up without
	// restarting the binary; in prod we serve the embedded dist FS
	// rooted at `dist/assets/`.
	var assetsFS fs.FS = &wrapDistFS{dist: distFS}
	if config.IsDebug() {
		assetsFS = os.DirFS("internal/web/dist/assets")
	}
	engine.Group(basePath+"assets", middleware.GzipStatic(assetsFS)).StaticFS("/", http.FS(assetsFS))

	// Hand the embedded `dist/` filesystem to the controller package
	// before any HTML-serving controller is constructed. Phase 8
	// cutover: every HTML route reads from internal/web/dist/ instead of
	// rendering a legacy template.
	controller.SetDistFS(distFS)

	g := engine.Group(basePath)
	g.GET("/manifest.webmanifest", controller.ServePWAManifest)
	g.GET("/pwa-register.js", controller.ServePWARegister)
	g.GET("/service-worker.js", controller.ServePWAServiceWorker)
	g.GET("/icons/:name", controller.ServePWAIcon)

	s.index = controller.NewIndexController(g)
	s.panel = controller.NewXUIController(g)
	s.api = controller.NewAPIController(g, engine)

	// Initialize WebSocket hub
	s.wsHub = websocket.NewHub()
	go s.wsHub.Run()

	// Initialize WebSocket controller — service owns per-connection pumps,
	// controller is HTTP-layer only (auth + upgrade).
	s.ws = controller.NewWebSocketController(panel.NewWebSocketService(s.wsHub))
	// Register WebSocket route with basePath (g already has basePath prefix)
	g.GET("/ws", s.ws.HandleWebSocket)

	// Chrome DevTools endpoint for debugging web apps
	engine.GET("/.well-known/appspecific/com.chrome.devtools.json", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{})
	})

	// Let unknown panel document routes fall back to the SPA shell, while every
	// non-SPA miss still returns a hard 404.
	engine.NoRoute(func(c *gin.Context) {
		if s.panel.HandleNoRoutePanelSPA(c) {
			return
		}
		c.AbortWithStatus(http.StatusNotFound)
	})

	return engine, nil
}

// Background-job cadences. Centralized here as the single tuning surface; the
// values are unchanged from the historical hardcoded cron specs. Follow-up:
// make these configurable via settings, add per-tick jitter to de-synchronize
// fleet load, skip expensive jobs when no WebSocket clients are connected or
// node/xray state is unchanged, and export per-job duration/skipped/error
// counters.
const (
	cadenceXrayRunning   = "@every 1s"
	cadenceRealityWatch  = "@every 10m"
	cadenceXrayRestart   = "@every 30s"
	cadenceXrayTraffic   = "@every 5s"
	cadenceMtproto       = "@every 10s"
	cadenceAmneziaWG     = "@every 10s"
	cadenceTuic          = "@every 10s"
	cadenceClientIPScan  = "@every 10s"
	cadenceNodeHeartbeat = "@every 5s"
	cadenceNodeTraffic   = "@every 5s"
	cadenceOutboundSub   = "@every 5m"
	cadenceReapOrphans   = "@every 5m"
	cadenceRemoteRouting = "@every 5m"
	cadenceXrayLogPrune  = "@every 10m"
	cadenceCheckHash     = "@every 2m"
	// cpu.Percent samples over a full minute (blocking), so a finer cadence just
	// stacks overlapping samplers; subscribers rate-limit alerts to 1/min anyway.
	cadenceCPUAlarm    = "@every 1m"
	cadenceMemoryAlarm = "@every 1m"
)

// startTask schedules background jobs (Xray checks, traffic jobs, cron
// jobs) which the panel relies on for periodic maintenance and monitoring.
func (s *Server) startTask(restartXray bool, loc *time.Location) {
	if restartXray {
		err := s.xrayService.RestartXrayFrom(true, service.XrayOriginPanelStartup)
		if err != nil {
			logger.Warning("start xray failed:", err)
		}
	}
	// Check whether xray is running every second
	_, _ = s.cron.AddJob(cadenceXrayRunning, job.NewCheckXrayRunningJob())

	// Check if xray needs to be restarted every 30 seconds
	_, _ = s.cron.AddFunc(cadenceXrayRestart, func() {
		s.xrayService.ApplyPendingRestart()
	})

	s.startXrayTraffic(xrayTrafficJob)

	// Tsubasa owns an independent local core and is off unless explicitly configured.
	service.StartTsubasaRuntime()
	_, _ = s.cron.AddJob("@every 2s", gateDatabaseJob(cron.FuncJob(func() {
		if err := service.ReconcileTsubasa(); err != nil {
			logger.Warning("Tsubasa reconciliation failed:", err)
		}
	})))

	// Reconcile mtproto (mtg) sidecars and scrape their traffic
	mtJob := job.NewMtprotoJob()
	_, _ = s.cron.AddJob(cadenceMtproto, mtJob)
	go gateDatabaseJob(mtJob).Run()

	// Reconcile embedded AmneziaWG interfaces; traffic rides Xray's own stats
	awgJob := job.NewAmneziaWGJob()
	_, _ = s.cron.AddJob(cadenceAmneziaWG, awgJob)
	go gateDatabaseJob(awgJob).Run()

	tuicJob := job.NewTuicJob()
	_, _ = s.cron.AddJob(cadenceTuic, tuicJob)
	go gateDatabaseJob(tuicJob).Run()

	// check client ips from log file every 10 sec
	_, _ = s.cron.AddJob(cadenceClientIPScan, job.NewCheckClientIpJob())

	s.nodeHeartbeatJob = job.NewNodeHeartbeatJob()
	_, _ = s.cron.AddJob(cadenceNodeHeartbeat, s.nodeHeartbeatJob)

	s.nodeTrafficJob = job.NewNodeTrafficSyncJob()
	_, _ = s.cron.AddJob(cadenceNodeTraffic, s.nodeTrafficJob)

	// The cadence is the job's own period: its window counts checks, not seconds.
	_, _ = s.cron.AddJob("@every "+job.ClientTrafficAlertPeriod.String(), job.NewClientTrafficAlertJob())
	_, _ = s.cron.AddJob("@every "+job.SubLeakAlertPeriod.String(), job.NewSubLeakAlertJob())
	var moveRunning atomic.Bool
	_, _ = s.cron.AddFunc("@every 2s", func() {
		if !moveRunning.CompareAndSwap(false, true) {
			return
		}
		defer moveRunning.Store(false)
		if err := service.RunOneDisabledInboundMove(s.ctx); err != nil && s.ctx.Err() == nil {
			logger.Warning("Inbound move paused:", err)
		}
	})

	// Outbound subscription auto-refresh (respects per-sub updateInterval)
	_, _ = s.cron.AddJob(cadenceOutboundSub, job.NewOutboundSubscriptionJob())

	_, _ = s.cron.AddJob(cadenceReapOrphans, job.NewReapSyncOrphansJob())

	// Warm permanent routing URLs immediately and refresh them outside the
	// latency-sensitive subscription request path.
	remoteRoutingJob := job.NewRemoteRoutingJob()
	_, _ = s.cron.AddJob(cadenceRemoteRouting, remoteRoutingJob)
	common.GoRecover("remote-routing-warm", gateDatabaseJob(remoteRoutingJob).Run)
	_, _ = s.cron.AddJob("@every "+job.PostgresClientsBloatCheckInterval.String(), job.NewPostgresClientsBloatJob(s.ctx))

	// check client ips from log file every day
	_, _ = s.cron.AddJob("@daily", job.NewClearLogsJob())
	_, _ = s.cron.AddJob(cadenceXrayLogPrune, job.NewPruneXrayLogsJob())
	_, _ = s.cron.AddJob("@hourly", job.NewWarpIpJob())
	_, _ = s.cron.AddJob(cadenceRealityWatch, job.NewRealityWatchJob())

	// Inbound traffic reset jobs
	// Run every hour
	_, _ = s.cron.AddJob("@hourly", job.NewPeriodicTrafficResetJob("hourly", loc))
	// Run once a day, midnight
	_, _ = s.cron.AddJob("@daily", job.NewPeriodicTrafficResetJob("daily", loc))
	// Run once a week, midnight between Sat/Sun
	_, _ = s.cron.AddJob("@weekly", job.NewPeriodicTrafficResetJob("weekly", loc))
	// Check monthly reset days at midnight
	_, _ = s.cron.AddJob("@daily", job.NewPeriodicTrafficResetJob("monthly", loc))

	// LDAP sync scheduling
	if ldapEnabled, _ := s.settingService.GetLdapEnable(); ldapEnabled {
		runtime, _ := s.settingService.GetLdapSyncCron()
		// job has zero-value services with method receivers that read settings on demand
		scheduleSettingJob(s.cron, "LDAP sync", runtime, "@every 1m", job.NewLdapSyncJob())
	}

	// Telegram-bot–dependent jobs: periodic stats report + callback-hash cleanup.
	isTgbotenabled, err := s.settingService.GetTgbotEnabled()
	if (err == nil) && isTgbotenabled {
		runtime, err := s.settingService.GetTgbotRuntime()
		if err != nil {
			logger.Warningf("Telegram notify: failed to load runtime: %v", err)
		}
		scheduleSettingJob(s.cron, "Telegram notify", runtime, "@daily", job.NewStatsNotifyJob())

		// check for Telegram bot callback query hash storage reset
		_, _ = s.cron.AddJob(cadenceCheckHash, job.NewCheckHashStorageJob())
	}

	// Discord-bot-dependent jobs: periodic stats report + database backup.
	isDiscordEnabled, err := s.settingService.GetDiscordBotEnable()
	if (err == nil) && isDiscordEnabled {
		runtime, err := s.settingService.GetDiscordRunTime()
		if err != nil {
			logger.Warningf("Discord notify: failed to load runtime: %v", err)
		}
		s.discordNotifyEntryID = scheduleSettingJob(s.cron, "Discord notify", runtime, "@daily", job.NewDiscordNotifyJob(s.discordService))
	}

	s.reloadWechatJobs()

	if mins := sys.MemoryReleaseIntervalMinutes(); mins > 0 {
		_, _ = s.cron.AddJob(fmt.Sprintf("@every %dm", mins), job.NewMemoryReleaseJob())
		go func() {
			time.Sleep(time.Minute)
			job.NewMemoryReleaseJob().Run()
		}()
	}
}

// startXrayTraffic registers periodic traffic polling immediately without the legacy 5s sleep.
func (s *Server) startXrayTraffic(trafficJob cron.Job) {
	_, _ = s.cron.AddJob(cadenceXrayTraffic, trafficJob)
}

// cpuAlarmWanted reports whether any notifier is configured to receive cpu.high
// alerts, so the minute-long blocking CPU sampler only runs when it's needed.
func (s *Server) cpuAlarmWanted() bool {
	wants := func(events string, threshold int) bool {
		if threshold <= 0 {
			return false
		}
		for e := range strings.SplitSeq(events, ",") {
			if strings.TrimSpace(e) == string(eventbus.EventCPUHigh) {
				return true
			}
		}
		return false
	}
	if on, _ := s.settingService.GetTgbotEnabled(); on {
		events, _ := s.settingService.GetTgEnabledEvents()
		cpu, _ := s.settingService.GetTgCpu()
		if wants(events, cpu) {
			return true
		}
	}
	if on, _ := s.settingService.GetSmtpEnable(); on {
		events, _ := s.settingService.GetSmtpEnabledEvents()
		cpu, _ := s.settingService.GetSmtpCpu()
		if wants(events, cpu) {
			return true
		}
	}
	if on, _ := s.settingService.GetDiscordBotEnable(); on {
		events, _ := s.settingService.GetDiscordEnabledEvents()
		cpu, _ := s.settingService.GetDiscordCpu()
		if wants(events, cpu) {
			return true
		}
	}
	if on, _ := s.settingService.GetWechatEnable(); on {
		events, _ := s.settingService.GetWechatEnabledEvents()
		threshold, _ := s.settingService.GetWechatCpu()
		if wants(events, threshold) {
			return true
		}
	}
	return false
}

// memoryAlarmWanted reports whether any notifier is configured to receive memory.high alerts.
func (s *Server) memoryAlarmWanted() bool {
	wants := func(events string, threshold int) bool {
		if threshold <= 0 {
			return false
		}
		for e := range strings.SplitSeq(events, ",") {
			if strings.TrimSpace(e) == string(eventbus.EventMemoryHigh) {
				return true
			}
		}
		return false
	}
	if on, _ := s.settingService.GetTgbotEnabled(); on {
		events, _ := s.settingService.GetTgEnabledEvents()
		mem, _ := s.settingService.GetTgMemory()
		if wants(events, mem) {
			return true
		}
	}
	if on, _ := s.settingService.GetSmtpEnable(); on {
		events, _ := s.settingService.GetSmtpEnabledEvents()
		mem, _ := s.settingService.GetSmtpMemory()
		if wants(events, mem) {
			return true
		}
	}
	if on, _ := s.settingService.GetDiscordBotEnable(); on {
		events, _ := s.settingService.GetDiscordEnabledEvents()
		mem, _ := s.settingService.GetDiscordMemory()
		if wants(events, mem) {
			return true
		}
	}
	if on, _ := s.settingService.GetWechatEnable(); on {
		events, _ := s.settingService.GetWechatEnabledEvents()
		threshold, _ := s.settingService.GetWechatMemory()
		if wants(events, threshold) {
			return true
		}
	}
	return false
}

// Start initializes and starts the web server with configured settings, routes, and background jobs.
func (s *Server) Start() (err error) {
	return s.start(true, true)
}

func (s *Server) StartPanelOnly() (err error) {
	return s.start(false, true)
}

func (s *Server) start(restartXray bool, startTgBot bool) (err error) {
	// This is an anonymous function, no function name
	defer func() {
		if err != nil {
			_ = s.Stop()
		}
	}()

	loc, err := s.settingService.GetTimeLocation()
	if err != nil {
		return err
	}
	service.StartTrafficWriter()

	// SkipIfStillRunning stops a slow job (e.g. the 5s traffic poll on a large
	// install) from overlapping itself: two concurrent runs of the same job race
	// the shared xrayAPI — leaking a grpc connection — and the StatsLastValues
	// map, whose concurrent write is a fatal runtime throw cron.Recover can't
	// catch. cron.Recover then logs any panic and keeps the scheduler alive.
	s.cron = cron.New(
		cron.WithLocation(loc),
		cron.WithSeconds(),
		cron.WithChain(
			cron.SkipIfStillRunning(cron.DiscardLogger),
			cron.Recover(cron.PrintfLogger(cronPanicLogger{})),
			gateDatabaseJob,
		),
	)
	s.cron.Start()
	s.cronGuard = startCronClockGuard(s.ctx, s.cron)

	// Wire the inbound-runtime manager once so InboundService can route
	// add/update/delete to either the local xray or a remote node panel.
	// The closures bridge into XrayService (which owns the running xray
	// process state) without forcing the runtime package to import service.
	mgr := runtime.NewManager(s.xrayService.LocalRuntimeDeps())
	runtime.SetManager(mgr)
	mgr.SetNodeEgressResolver(&s.settingService)
	// Supply the master client certificate for nodes in mtls mode. Issued lazily
	// from the node CA on first use; runtime stays free of a service import.
	runtime.SetMasterClientCertProvider(func() (tls.Certificate, error) {
		ck, err := s.settingService.EnsureMasterClientCert()
		if err != nil {
			return tls.Certificate{}, err
		}
		return tls.X509KeyPair(ck.CertPEM, ck.KeyPEM)
	})

	engine, err := s.initRouter()
	if err != nil {
		return err
	}

	certFile, err := s.settingService.GetCertFile()
	if err != nil {
		return err
	}
	keyFile, err := s.settingService.GetKeyFile()
	if err != nil {
		return err
	}
	listen, err := s.settingService.GetListen()
	if err != nil {
		return err
	}
	port, err := s.settingService.GetListenPort()
	if err != nil {
		return err
	}
	if _, configured, envErr := config.GetPortOverride(); configured {
		if envErr != nil {
			logger.Warning("Ignoring invalid XUI_PORT; using configured web port:", port, envErr)
		} else {
			logger.Info("Using XUI_PORT override for web panel port:", port)
		}
	}
	listenAddr := net.JoinHostPort(listen, strconv.Itoa(port))
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", listenAddr)
	if err != nil {
		return err
	}
	listener = network.NewLimitListener(listener, network.MaxPanelConns, network.MaxPanelConnsPerSource)
	if certFile != "" || keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err == nil {
			c := &tls.Config{
				Certificates: []tls.Certificate{cert},
			}
			// Opt-in node mTLS: when a trust CA is configured, request and verify
			// client certs (VerifyClientCertIfGiven keeps browsers working). With
			// no CA the listener is unchanged.
			pool, perr := s.settingService.NodeMtlsClientCAPool()
			switch {
			case errors.Is(perr, service.ErrNodeMtlsTrustBundleInvalid):
				logger.Error("Node mTLS is configured but its trust bundle will not parse, so client certificates are not accepted:", perr)
			case perr != nil:
				logger.Error("Node mTLS trust bundle could not be read, so client certificates are not accepted:", perr)
			}
			if pool != nil {
				applyNodeMtls(c, pool)
				logger.Info("Node mTLS enabled: verifying client certificates for the node API")
			}
			listener = network.NewAutoHttpsListener(listener)
			listener = tls.NewListener(listener, c)
			logger.Info("Web server running HTTPS on", listener.Addr())
		} else {
			logger.Error("Error loading certificates:", err)
			logger.Info("Web server running HTTP on", listener.Addr())
		}
	} else {
		logger.Info("Web server running HTTP on", listener.Addr())
	}
	s.listener = listener

	s.httpServer = &http.Server{
		Handler:           engine,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Only a full process startup may admit the administrator-provisioned mesh.
	if restartXray {
		if meshErr := service.StartTsubasaMeshRuntime(s.ctx); meshErr != nil {
			logger.Warning("Isolated mesh startup refused; panel remains available")
		}
	}
	go network.ServeHTTP(s.httpServer, listener, "Web server")

	// Create event bus before startTask so jobs can use it
	s.bus = eventbus.New(eventbus.DefaultBufferSize)
	service.SetServerContext(s.ctx)
	service.SetEventBus(s.bus)
	job.EventBus = s.bus
	tgbot.EventBus = s.bus

	// Wire xray crash callback BEFORE startTask so it's ready
	xray.OnCrash = func(err error) {
		if s.bus != nil {
			s.bus.Publish(eventbus.Event{
				Type: eventbus.EventXrayCrash,
				Data: err.Error(),
			})
		}
	}

	// Register email subscriber (always — it checks smtpEnable at runtime)
	emailService := email.NewEmailService(s.settingService)
	emailSub := email.NewSubscriber(s.settingService, emailService)
	s.bus.SubscribeAlerts("email-notifier", emailSub.HandleEvent)

	// Wire email service to controller for test endpoint
	controller.SetEmailService(emailService)

	s.wechatService = wechat.NewService(s.settingService)
	wechatSub := wechat.NewSubscriber(s.settingService, s.wechatService)
	s.bus.SubscribeAlerts("wechat-notifier", wechatSub.HandleEvent)
	controller.SetWechatService(s.wechatService)
	controller.SetReloadWechatFunc(s.reloadWechatJobs)

	// Register discord subscriber (always — it checks discordBotEnable at runtime)
	s.discordService = discord.NewDiscordService(s.settingService)
	discordSub := discord.NewSubscriber(s.settingService, s.discordService)
	s.bus.SubscribeAlerts("discord-notifier", discordSub.HandleEvent)

	// Wire discord service to controller for test endpoint
	controller.SetDiscordService(s.discordService)

	serverService := &service.ServerService{}
	inboundService := &service.InboundService{}
	s.discordGateway = discord.NewGatewayClient(s.discordService, s.settingService, serverService, inboundService, &s.xrayService)

	// Wire reload discord callback for settings updates
	controller.SetReloadDiscordFunc(func() {
		if s.discordNotifyEntryID != 0 {
			s.cron.Remove(s.discordNotifyEntryID)
			s.discordNotifyEntryID = 0
		}
		enabled, err := s.settingService.GetDiscordBotEnable()
		if err != nil || !enabled {
			if s.discordGateway != nil && s.discordGateway.IsRunning() {
				s.discordGateway.Stop()
			}
			return
		}
		runtime, err := s.settingService.GetDiscordRunTime()
		if err != nil {
			logger.Warningf("Discord notify: failed to load runtime: %v", err)
		}
		s.discordNotifyEntryID = scheduleSettingJob(s.cron, "Discord notify", runtime, "@daily", job.NewDiscordNotifyJob(s.discordService))

		if s.discordGateway != nil && !s.discordGateway.IsRunning() {
			_ = s.discordGateway.Start(s.ctx)
		}
	})

	// Wire Telegram test function to controller
	controller.SetTestTgFunc(func() error {
		if !s.tgbotService.IsRunning() {
			return fmt.Errorf("telegram bot is not running (check token and chat ID)")
		}
		if err := s.tgbotService.TestConnection(); err != nil {
			return fmt.Errorf("telegram API test failed: %w", err)
		}
		s.tgbotService.SendMsgToTgbotAdmins("✅ Test message from 3x-ui")
		return nil
	})

	controller.SetTgBotCapsFunc(func() (controller.TgBotCapabilities, error) {
		caps, err := s.tgbotService.Capabilities()
		if err != nil {
			return controller.TgBotCapabilities{}, err
		}
		return controller.TgBotCapabilities{
			InlineEnabled: caps.InlineEnabled,
			GroupPrivacy:  caps.GroupPrivacy,
			Username:      caps.Username,
			Running:       caps.Running,
		}, nil
	})

	controller.SetReloadTgbotFunc(func() {
		enabled, err := s.settingService.GetTgbotEnabled()
		if err != nil || !enabled {
			if s.tgbotService.IsRunning() {
				s.tgbotService.Stop()
			}
			if s.bus != nil {
				s.bus.Unsubscribe("tg-notifier")
			}
			return
		}
		// Start() stops any previous receiver first, so it is safe whether or not the bot is already running.
		tgBot := s.tgbotService.NewTgbot()
		if startErr := tgBot.Start(i18nFS); startErr != nil {
			logger.Warning("reload Telegram bot failed:", startErr)
			return
		}
		if s.bus != nil {
			s.bus.SubscribeAlerts("tg-notifier", s.tgbotService.HandleEvent)
		}
	})

	s.startTask(restartXray, loc)

	if startTgBot {
		isTgbotenabled, err := s.settingService.GetTgbotEnabled()
		if (err == nil) && isTgbotenabled {
			tgBot := s.tgbotService.NewTgbot()
			_ = tgBot.Start(i18nFS)
			// Subscribe Telegram notifications for event bus
			s.bus.SubscribeAlerts("tg-notifier", s.tgbotService.HandleEvent)
		}
	}

	isDiscordEnabled, err := s.settingService.GetDiscordBotEnable()
	if (err == nil) && isDiscordEnabled && s.discordGateway != nil {
		_ = s.discordGateway.Start(s.ctx)
	}

	return nil
}

// Stop gracefully shuts down the web server, stops Xray, cron jobs, and Telegram bot.
func (s *Server) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.stop(ctx, true, true)
}

func (s *Server) StopPanelOnly(ctx context.Context) error {
	return s.stop(ctx, false, true)
}

func (s *Server) stop(ctx context.Context, stopXray bool, stopTgBot bool) error {
	s.cancel()
	var err1 error
	var err2 error
	if err := service.PauseTsubasaMeshRuntime(ctx); err != nil {
		logger.Warning("Isolated mesh shutdown could not be confirmed")
		err2 = common.Combine(err2, err)
	}
	if s.httpServer != nil {
		err1 = runPanelStopPhase("http drain", func() error {
			return s.httpServer.Shutdown(ctx)
		})
		service.ClearServerContext(s.ctx)
		if err1 != nil && !stopXray {
			return common.Combine(fmt.Errorf("drain old panel HTTP requests: %w", err1), err2)
		}
	} else {
		service.ClearServerContext(s.ctx)
	}
	if s.cronGuard != nil {
		_ = runPanelStopPhase("cron drain", func() error {
			s.cronGuard.stop()
			return nil
		})
	} else if s.cron != nil {
		_ = runPanelStopPhase("cron drain", func() error {
			<-s.cron.Stop().Done()
			return nil
		})
	}
	if s.nodeHeartbeatJob != nil {
		_ = runPanelStopPhase("node heartbeat drain", func() error {
			s.nodeHeartbeatJob.Close()
			return nil
		})
	}
	if s.nodeTrafficJob != nil {
		_ = runPanelStopPhase("node traffic drain", func() error {
			s.nodeTrafficJob.Close()
			return nil
		})
	}
	if err := service.StopTsubasaRuntime(); err != nil {
		logger.Warning("Tsubasa shutdown failed:", err)
		err2 = common.Combine(err2, err)
	}
	if stopXray {
		tuic.GetManager().StopAll()
		if err := job.NewTuicJob().FlushStoppedTraffic(); err != nil {
			logger.Warning("persist final TUIC traffic on shutdown failed:", err)
			err2 = common.Combine(err2, err)
		}
		mtproto.GetManager().StopAll()
		amneziawgnet.GetManager().StopAll()
		job.NewAmneziaWGJob().FlushKernelTraffic()
		amneziawgkern.GetManager().StopAll()
		amneziawgnet.GetOutboundManager().StopAll()
	}
	if stopXray {
		if err := s.xrayService.StopXrayFrom(service.XrayOriginPanelShutdown); err != nil && !errors.Is(err, service.ErrXrayNotRunning) {
			err2 = common.Combine(err2, err)
		}
		if err := xrayTrafficJob.FlushStoppedTraffic(); err != nil {
			logger.Warning("persist final Xray traffic on shutdown failed:", err)
			err2 = common.Combine(err2, err)
		}
	}
	// Before the bus: its Telegram notifier may sit in a send only StopBot ends.
	if stopTgBot && s.tgbotService.IsRunning() {
		s.tgbotService.Stop()
	}
	if s.bus != nil {
		_ = runPanelStopPhase("event subscribers", func() error {
			s.bus.Stop()
			return nil
		})
	}
	if err := runPanelStopPhase("system metrics", service.PersistSystemMetrics); err != nil {
		logger.Warning("persist system metrics on shutdown failed:", err)
	}
	if stopXray {
		service.StopTrafficWriter()
	}
	if s.discordGateway != nil && s.discordGateway.IsRunning() {
		s.discordGateway.Stop()
	}
	// Gracefully stop WebSocket hub
	if s.wsHub != nil {
		s.wsHub.Stop()
	}
	if s.listener != nil {
		// httpServer.Shutdown already closes the listener; ignore closed errors.
		if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			err1 = common.Combine(err1, err)
		}
	}
	return common.Combine(err1, err2)
}

func runPanelStopPhase(name string, run func() error) error {
	started := time.Now()
	logger.Infof("panel stop phase=%s state=started", name)
	err := run()
	logger.Infof("panel stop phase=%s state=finished duration=%s error=%v", name, time.Since(started), err)
	return err
}

// GetCtx returns the server's context for cancellation and deadline management.
func (s *Server) GetCtx() context.Context {
	return s.ctx
}

// GetCron returns the server's cron scheduler instance.
func (s *Server) GetCron() *cron.Cron {
	return s.cron
}

// GetWSHub returns the WebSocket hub instance.
func (s *Server) GetWSHub() any {
	return s.wsHub
}

func (s *Server) RestartXray(origin service.XrayOrigin) error {
	return s.xrayService.RestartXrayFrom(true, origin)
}

// scheduleSettingJob schedules j on an admin-typed spec, running it on fallback
// when the spec is empty or a legacy value that no longer parses.
func scheduleSettingJob(c *cron.Cron, name, spec, fallback string, j cron.Job) cron.EntryID {
	if strings.TrimSpace(spec) == "" {
		logger.Warningf("%s: schedule is empty, using default %s", name, fallback)
		spec = fallback
	}
	schedule, err := cronspec.Parse(spec)
	if err != nil {
		logger.Warningf("%s: %v; using default %s", name, err, fallback)
		spec = fallback
		if schedule, err = cronspec.Parse(fallback); err != nil {
			logger.Errorf("%s: default schedule %q: %v", name, fallback, err)
			return 0
		}
	}
	logger.Infof("%s scheduled, run at %s", name, spec)
	return c.Schedule(schedule, j)
}
