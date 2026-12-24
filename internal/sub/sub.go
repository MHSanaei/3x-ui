// Package sub provides subscription server functionality for the 3x-ui panel,
// including HTTP/HTTPS servers for serving subscription links and JSON configurations.
package sub

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/subleak"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/network"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"

	"github.com/gin-gonic/gin"
)

// MaxSubscriptionDownloadBytes bounds panel-rendered subscription downloads fail-closed.
const MaxSubscriptionDownloadBytes = maxRenderedBytes

const subscriptionDownloadTimeout = 15 * time.Second

var (
	ErrSubscriptionUnavailable     = errors.New("subscription server is unavailable")
	ErrSubscriptionNotFound        = errors.New("subscription not found")
	ErrSubscriptionJSONDisabled    = errors.New("json subscription is disabled")
	ErrSubscriptionClashDisabled   = errors.New("clash subscription is disabled")
	ErrSubscriptionInvalidID       = errors.New("invalid subscription id")
	ErrSubscriptionInvalidFormat   = errors.New("unsupported subscription format")
	ErrSubscriptionInvalidOrigin   = errors.New("subscription download configuration is invalid")
	ErrSubscriptionPayloadTooLarge = errors.New("subscription payload exceeds size limit")
	ErrSubscriptionHWIDBlocked     = errors.New("subscription download blocked by HWID policy")
	ErrSubscriptionHWIDRequired    = errors.New("subscription requires a device HWID and cannot be downloaded from the panel")
	ErrSubscriptionHWIDLimit       = errors.New("subscription device limit reached")
	ErrSubscriptionHWIDDenied      = errors.New("subscription download denied by HWID policy")
)

// SubscriptionDownloadTarget separates an explicitly configured per-format URI
// origin from the request-derived host used by ordinary subscription rendering.
type SubscriptionDownloadTarget struct {
	ConfiguredURI string
	RequestHost   string

	resolveConfiguredURI bool
}

// Server represents the subscription server that serves subscription links and JSON configurations.
type Server struct {
	mu         sync.RWMutex
	httpServer *http.Server
	listener   net.Listener

	sub            *SUBController
	settingService service.SettingService

	ctx    context.Context
	cancel context.CancelFunc
	closed bool

	activeRenders int
	renderDone    chan struct{}
	stopCtrl      *SUBController
}

// NewServer creates a new subscription server instance with a cancellable context.
func NewServer() *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		ctx:    ctx,
		cancel: cancel,
	}
}

// initRouter configures the subscription server's Gin engine, middleware,
// templates and static assets and returns the ready-to-use engine.
func (s *Server) initRouter() (*gin.Engine, error) {
	engine, ctrl, err := s.buildRouter()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.sub = ctrl
	s.mu.Unlock()
	return engine, nil
}

func (s *Server) buildRouter() (*gin.Engine, *SUBController, error) {
	// Always run in release mode for the subscription server
	gin.DefaultWriter = io.Discard
	gin.DefaultErrorWriter = io.Discard
	gin.SetMode(gin.ReleaseMode)

	engine := gin.Default()
	engine.Use(middleware.DatabaseWork(service.BeginDatabaseWork))

	subDomain, err := s.settingService.GetSubDomain()
	if err != nil {
		return nil, nil, err
	}

	if subDomain != "" {
		trustedProxyCIDRs := service.DefaultTrustedProxyCIDRs
		if value, err := s.settingService.GetTrustedProxyCIDRs(); err == nil && strings.TrimSpace(value) != "" {
			trustedProxyCIDRs = value
		}
		engine.Use(middleware.DomainValidatorMiddleware(subDomain, trustedProxyCIDRs))
	}

	LinksPath, err := s.settingService.GetSubPath()
	if err != nil {
		return nil, nil, err
	}

	JsonPath, err := s.settingService.GetSubJsonPath()
	if err != nil {
		return nil, nil, err
	}

	ClashPath, err := s.settingService.GetSubClashPath()
	if err != nil {
		return nil, nil, err
	}

	subJsonEnable, err := s.settingService.GetSubJsonEnable()
	if err != nil {
		return nil, nil, err
	}

	subClashEnable, err := s.settingService.GetSubClashEnable()
	if err != nil {
		return nil, nil, err
	}

	subPageEnable, err := s.settingService.GetSubPageEnable()
	if err != nil {
		subPageEnable = true
	}

	subClashAutoDetect, err := s.settingService.GetSubClashAutoDetect()
	if err != nil {
		subClashAutoDetect = false
	}

	subJsonAutoDetect, err := s.settingService.GetSubJsonAutoDetect()
	if err != nil {
		subJsonAutoDetect = false
	}

	subJsonAlwaysArray, err := s.settingService.GetSubJsonAlwaysArray()
	if err != nil {
		subJsonAlwaysArray = false
	}

	subJsonUserAgentRegex, err := s.settingService.GetSubJsonUserAgentRegex()
	if err != nil {
		subJsonUserAgentRegex = service.DefaultSubJsonUserAgentRegex
	}

	subClashUserAgentRegex, err := s.settingService.GetSubClashUserAgentRegex()
	if err != nil {
		subClashUserAgentRegex = service.DefaultSubClashUserAgentRegex
	}

	// Set base_path based on LinksPath for template rendering
	// Ensure LinksPath ends with "/" for proper asset URL generation
	basePath := LinksPath
	if basePath != "/" && !strings.HasSuffix(basePath, "/") {
		basePath += "/"
	}
	// logger.Debug("sub: Setting base_path to:", basePath)
	engine.Use(func(c *gin.Context) {
		c.Set("base_path", basePath)
	})

	Encrypt, err := s.settingService.GetSubEncrypt()
	if err != nil {
		return nil, nil, err
	}

	RemarkTemplate, err := s.settingService.GetRemarkTemplate()
	if err != nil {
		RemarkTemplate = ""
	}

	SubUpdates, err := s.settingService.GetSubUpdates()
	if err != nil {
		SubUpdates = "10"
	}

	// Off by default; an unreadable limit falls back to the default instead of failing the start.
	subRateLimitEnable, err := s.settingService.GetSubRateLimitEnable()
	if err != nil {
		return nil, nil, err
	}
	var subRateLimiterInst *subRateLimiter
	subRateTrustedCIDRs := service.DefaultTrustedProxyCIDRs
	if subRateLimitEnable {
		subRateLimit, err := s.settingService.GetSubRateLimit()
		if err != nil || subRateLimit < 1 {
			subRateLimit = subRateLimitDefaultPerMinute
		}
		subRateLimit = min(subRateLimit, subRateLimitMaxPerMinute)
		subRateLimiterInst = newSubRateLimiter(subRateLimit, subRateLimitWindow)
	}
	// The rate limiter and the sharing alert both count the address a trusted proxy forwards.
	if value, err := s.settingService.GetTrustedProxyCIDRs(); err == nil && strings.TrimSpace(value) != "" {
		subRateTrustedCIDRs = value
	}

	SubJsonMux, err := s.settingService.GetSubJsonMux()
	if err != nil {
		SubJsonMux = ""
	}

	SubJsonRules, err := s.settingService.GetSubJsonRules()
	if err != nil {
		SubJsonRules = ""
	}

	SubJsonDomainStrategy, err := s.settingService.GetSubJsonDomainStrategy()
	if err != nil {
		SubJsonDomainStrategy = ""
	}

	SubJsonRoutingRules, err := s.settingService.GetSubJsonRoutingRules()
	if err != nil {
		SubJsonRoutingRules = ""
	}

	SubJsonDns, err := s.settingService.GetSubJsonDns()
	if err != nil {
		SubJsonDns = ""
	}

	SubJsonFinalMask, err := s.settingService.GetSubJsonFinalMask()
	if err != nil {
		SubJsonFinalMask = ""
	}

	SubJsonObservatory, err := s.settingService.GetSubJsonObservatory()
	if err != nil {
		SubJsonObservatory = ""
	}

	SubClashEnableRouting, err := s.settingService.GetSubClashEnableRouting()
	if err != nil {
		SubClashEnableRouting = false
	}

	SubClashRules, err := s.settingService.GetSubClashRules()
	if err != nil {
		SubClashRules = ""
	}

	SubClashRemoteDNS, err := s.settingService.GetSubClashRemoteDNS()
	if err != nil {
		SubClashRemoteDNS = false
	}

	SubTitle, err := s.settingService.GetSubTitle()
	if err != nil {
		SubTitle = ""
	}

	SubSupportUrl, err := s.settingService.GetSubSupportUrl()
	if err != nil {
		SubSupportUrl = ""
	}

	SubProfileUrl, err := s.settingService.GetSubProfileUrl()
	if err != nil {
		SubProfileUrl = ""
	}
	SubProfileMode, err := s.settingService.GetSubProfileMode()
	if err != nil {
		SubProfileMode = service.SubProfileModeNone
	}

	SubAnnounce, err := s.settingService.GetSubAnnounce()
	if err != nil {
		SubAnnounce = ""
	}

	SubEnableRouting, err := s.settingService.GetSubEnableRouting()
	if err != nil {
		return nil, nil, err
	}

	SubRoutingRules, err := s.settingService.GetSubRoutingRules()
	if err != nil {
		SubRoutingRules = ""
	}

	SubHideSettings, err := s.settingService.GetSubHideSettings()
	if err != nil {
		SubHideSettings = false
	}

	SubIncyEnableRouting, err := s.settingService.GetSubIncyEnableRouting()
	if err != nil {
		SubIncyEnableRouting = false
	}

	SubIncyRoutingRules, err := s.settingService.GetSubIncyRoutingRules()
	if err != nil {
		SubIncyRoutingRules = ""
	}

	happCfg := HappConfig{}
	happCfg.AutoDetect, _ = s.settingService.GetSubHappAutoDetect()
	happCfg.ProviderId, _ = s.settingService.GetSubHappProviderId()
	happCfg.NewUrl, _ = s.settingService.GetSubHappNewUrl()
	happCfg.FallbackUrl, _ = s.settingService.GetSubHappFallbackUrl()
	happCfg.SubInfoColor, _ = s.settingService.GetSubHappSubInfoColor()
	happCfg.SubInfoText, _ = s.settingService.GetSubHappSubInfoText()
	happCfg.SubInfoButtonText, _ = s.settingService.GetSubHappSubInfoButtonText()
	happCfg.SubInfoButtonLink, _ = s.settingService.GetSubHappSubInfoButtonLink()
	happCfg.SubExpire, _ = s.settingService.GetSubHappSubExpire()
	happCfg.SubExpireButtonLink, _ = s.settingService.GetSubHappSubExpireButtonLink()
	happCfg.NotificationExpire, _ = s.settingService.GetSubHappNotificationExpire()
	happCfg.NoLimit, _ = s.settingService.GetSubHappNoLimit()
	happCfg.AlwaysHwid, _ = s.settingService.GetSubHappAlwaysHwid()
	happCfg.TunMode, _ = s.settingService.GetSubHappTunMode()
	happCfg.TunType, _ = s.settingService.GetSubHappTunType()
	happCfg.ExcludeRoutes, _ = s.settingService.GetSubHappExcludeRoutes()
	happCfg.ExcludeApns, _ = s.settingService.GetSubHappExcludeApns()
	happCfg.ColorProfile, _ = s.settingService.GetSubHappColorProfile()
	happCfg.PingType, _ = s.settingService.GetSubHappPingType()
	happCfg.AutoConnect, _ = s.settingService.GetSubHappAutoConnect()
	happCfg.AutoConnectType, _ = s.settingService.GetSubHappAutoConnectType()
	happCfg.PerAppMode, _ = s.settingService.GetSubHappPerAppMode()
	happCfg.PerAppList, _ = s.settingService.GetSubHappPerAppList()
	happCfg.LocalProxyAuth, _ = s.settingService.GetSubHappLocalProxyAuth()

	incyCfg := IncyConfig{}
	incyCfg.AutoDetect, _ = s.settingService.GetSubIncyAppAutoDetect()
	incyCfg.ProfileDescription, _ = s.settingService.GetSubIncyProfileDescription()
	incyCfg.SortOrder, _ = s.settingService.GetSubIncySortOrder()
	incyCfg.SupportEmail, _ = s.settingService.GetSubIncySupportEmail()
	incyCfg.AnnounceUrl, _ = s.settingService.GetSubIncyAnnounceUrl()
	incyCfg.PremiumUrl, _ = s.settingService.GetSubIncyPremiumUrl()
	incyCfg.BannerText, _ = s.settingService.GetSubIncyBannerText()
	incyCfg.BannerButtonText, _ = s.settingService.GetSubIncyBannerButtonText()
	incyCfg.BannerButtonUrl, _ = s.settingService.GetSubIncyBannerButtonUrl()
	incyCfg.BannerBgColor, _ = s.settingService.GetSubIncyBannerBgColor()
	incyCfg.BannerButtonColor, _ = s.settingService.GetSubIncyBannerButtonColor()
	incyCfg.HideUrl, _ = s.settingService.GetSubIncyHideUrl()
	incyCfg.HideCheck, _ = s.settingService.GetSubIncyHideCheck()
	incyCfg.NoLimitEnabled, _ = s.settingService.GetSubIncyNoLimitEnabled()
	incyCfg.PerAppProxyEnable, _ = s.settingService.GetSubIncyPerAppEnable()
	incyCfg.PerAppProxyMode, _ = s.settingService.GetSubIncyPerAppMode()
	incyCfg.PerAppProxyList, _ = s.settingService.GetSubIncyPerAppList()
	incyCfg.FragmentationEnable, _ = s.settingService.GetSubIncyFragmentationEnable()
	incyCfg.FragmentationLength, _ = s.settingService.GetSubIncyFragmentLength()
	incyCfg.FragmentationInterval, _ = s.settingService.GetSubIncyFragmentInterval()
	incyCfg.FragmentationPackets, _ = s.settingService.GetSubIncyFragmentPackets()
	incyCfg.NoisesEnable, _ = s.settingService.GetSubIncyNoisesEnable()
	incyCfg.NoisesType, _ = s.settingService.GetSubIncyNoisesType()
	incyCfg.NoisesPacket, _ = s.settingService.GetSubIncyNoisesPacket()
	incyCfg.NoisesDelay, _ = s.settingService.GetSubIncyNoisesDelay()
	incyCfg.ServerAddressResolveEnable, _ = s.settingService.GetSubIncyResolveEnable()
	incyCfg.ServerAddressResolveDnsDomain, _ = s.settingService.GetSubIncyResolveDnsDomain()
	incyCfg.ServerAddressResolveDnsIp, _ = s.settingService.GetSubIncyResolveDnsIp()

	// set per-request localizer from headers/cookies
	engine.Use(locale.LocalizerMiddleware())

	// Mount the Vite-built dist/assets/ so the subscription page's JS/CSS
	// bundles load from `/assets/...`. Also mount the same FS under the
	// subscription path prefix (LinksPath + "assets") so reverse proxies
	// running the panel under a URI prefix can resolve those URLs too.
	// Note: LinksPath always starts and ends with "/" (validated in settings).
	var linksPathForAssets string
	if LinksPath == "/" {
		linksPathForAssets = "/assets"
	} else {
		linksPathForAssets = strings.TrimRight(LinksPath, "/") + "/assets"
	}

	var assetsFS http.FileSystem
	if _, err := os.Stat("internal/web/dist/assets"); err == nil {
		assetsFS = http.FS(os.DirFS("internal/web/dist/assets"))
	} else if subFS, err := fs.Sub(distFS, "dist/assets"); err == nil {
		assetsFS = http.FS(subFS)
	} else {
		logger.Error("sub: failed to mount embedded dist assets:", err)
	}

	if assetsFS != nil {
		engine.StaticFS("/assets", assetsFS)
		if linksPathForAssets != "/assets" {
			engine.StaticFS(linksPathForAssets, assetsFS)
		}

		// Browser may resolve subpage assets relative to the request URL —
		// /sub/<basePath>/<subId>/assets/... — so route those to the same FS.
		if LinksPath != "/" {
			engine.Use(func(c *gin.Context) {
				path := c.Request.URL.Path
				pathPrefix := strings.TrimRight(LinksPath, "/") + "/"
				if strings.HasPrefix(path, pathPrefix) && strings.Contains(path, "/assets/") {
					_, after, ok := strings.Cut(path, "/assets/")
					if ok {
						assetPath := after // +8 to skip "/assets/"
						if assetPath != "" {
							c.FileFromFS(assetPath, assetsFS)
							c.Abort()
							return
						}
					}
				}
				c.Next()
			})
		}
	}

	g := engine.Group("/")

	ctrl := NewSUBController(g,
		WithSUBPath(LinksPath),
		WithSUBJsonPath(JsonPath),
		WithSUBClashPath(ClashPath),
		WithSUBClashAutoDetect(subClashAutoDetect),
		WithSUBClashUserAgentRegex(subClashUserAgentRegex),
		WithSUBJsonAutoDetect(subJsonAutoDetect),
		WithSUBJsonUserAgentRegex(subJsonUserAgentRegex),
		WithSUBJsonAlwaysArray(subJsonAlwaysArray),
		WithSUBJsonEnabled(subJsonEnable),
		WithSUBClashEnabled(subClashEnable),
		WithSUBPageEnabled(subPageEnable),
		WithSUBEncryption(Encrypt),
		WithSUBRemarkTemplate(RemarkTemplate),
		WithSUBUpdateInterval(SubUpdates),
		WithSUBJsonMux(SubJsonMux),
		WithSUBJsonRules(SubJsonRules),
		WithSUBJsonDomainStrategy(SubJsonDomainStrategy),
		WithSUBJsonRoutingRules(SubJsonRoutingRules),
		WithSUBJsonDns(SubJsonDns),
		WithSUBJsonFinalMask(SubJsonFinalMask),
		WithSUBJsonObservatory(SubJsonObservatory),
		WithSUBClashEnableRouting(SubClashEnableRouting),
		WithSUBClashRules(SubClashRules),
		WithSUBClashRemoteDNS(SubClashRemoteDNS),
		WithSUBTitle(SubTitle),
		WithSUBSupportURL(SubSupportUrl),
		WithSUBProfileURL(SubProfileUrl),
		WithSUBProfileMode(SubProfileMode),
		WithSUBAnnounce(SubAnnounce),
		WithSUBEnableRouting(SubEnableRouting),
		WithSUBRoutingRules(SubRoutingRules),
		WithSUBHideSettings(SubHideSettings),
		WithSUBHappConfig(happCfg),
		WithSUBIncyConfig(incyCfg),
		WithSUBIncyEnableRouting(SubIncyEnableRouting),
		WithSUBIncyRoutingRules(SubIncyRoutingRules),
		WithSUBRateLimit(subRateLimiterInst, subRateTrustedCIDRs),
		WithSUBLeakObserver(subleak.Observe, subRateTrustedCIDRs),
	)

	return engine, ctrl, nil
}

// Start initializes and starts the subscription server with configured settings.
func (s *Server) Start() (err error) {
	var ctrl *SUBController
	defer func() {
		if err != nil {
			if ctrl != nil {
				ctrl.Close()
			}
			_ = s.Stop()
		}
	}()

	subEnable, err := s.settingService.GetSubEnable()
	if err != nil {
		return err
	}
	if !subEnable {
		return nil
	}

	engine, ctrl, err := s.buildRouter()
	if err != nil {
		return err
	}

	certFile, err := s.settingService.GetSubCertFile()
	if err != nil {
		return err
	}
	keyFile, err := s.settingService.GetSubKeyFile()
	if err != nil {
		return err
	}
	listen, err := s.settingService.GetSubListen()
	if err != nil {
		return err
	}
	port, err := s.settingService.GetSubPort()
	if err != nil {
		return err
	}

	listenAddr := net.JoinHostPort(listen, strconv.Itoa(port))
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", listenAddr)
	if err != nil {
		return err
	}

	if certFile != "" || keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err == nil {
			c := &tls.Config{
				Certificates: []tls.Certificate{cert},
			}
			listener = network.NewAutoHttpsListener(listener)
			listener = tls.NewListener(listener, c)
			logger.Info("Sub server running HTTPS on", listener.Addr())
		} else {
			logger.Error("Error loading certificates:", err)
			logger.Info("Sub server running HTTP on", listener.Addr())
		}
	} else {
		logger.Info("Sub server running HTTP on", listener.Addr())
	}

	httpServer := &http.Server{
		Handler: engine,
		BaseContext: func(net.Listener) context.Context {
			return s.ctx
		},
		// The subscription server is the most exposed (public) listener; without
		// these a few slow-header connections exhaust it (Slowloris). Mirrors the
		// panel server timeouts in internal/web/web.go.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		_ = listener.Close()
		return context.Canceled
	}
	s.sub = ctrl
	s.listener = listener
	s.httpServer = httpServer
	ctrl = nil
	s.mu.Unlock()

	go network.ServeHTTP(httpServer, listener, "Subscription server")

	return nil
}

// Stop gracefully shuts down the subscription server and closes the listener.
func (s *Server) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.StopWithContext(ctx)
}

// StopWithContext drains admitted renders and subscription HTTP connections within ctx.
func (s *Server) StopWithContext(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.cancel()
	}
	ctrl := s.sub
	s.sub = nil
	httpServer := s.httpServer
	s.httpServer = nil
	listener := s.listener
	s.listener = nil
	renderDone := s.renderDone
	if renderDone != nil && ctrl != nil {
		s.stopCtrl = ctrl
		ctrl = nil
	}
	s.mu.Unlock()

	if ctrl != nil {
		ctrl.Close()
	}

	var listenerErr error
	if listener != nil && httpServer == nil {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			listenerErr = err
		}
	}
	var shutdownCh chan error
	if httpServer != nil {
		shutdownCh = make(chan error, 1)
		go func() { shutdownCh <- httpServer.Shutdown(ctx) }()
	}

	var renderErr error
	if renderDone != nil {
		select {
		case <-renderDone:
		case <-ctx.Done():
			renderErr = ctx.Err()
		}
	}
	var shutdownErr error
	if shutdownCh != nil && renderErr == nil {
		select {
		case err := <-shutdownCh:
			if err != nil && !errors.Is(err, net.ErrClosed) {
				shutdownErr = err
			}
		case <-ctx.Done():
			shutdownErr = ctx.Err()
		}
	}
	if renderErr != nil {
		if listenerErr != nil {
			return errors.Join(listenerErr, renderErr)
		}
		return renderErr
	}
	if shutdownErr != nil {
		if listenerErr != nil {
			return errors.Join(listenerErr, shutdownErr)
		}
		return shutdownErr
	}
	if listenerErr != nil {
		return listenerErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// releaseRender marks one admitted render finished and releases the stopped
// generation's controller after the last render exits.
func (s *Server) releaseRender() {
	var done chan struct{}
	var ctrl *SUBController
	s.mu.Lock()
	s.activeRenders--
	if s.activeRenders == 0 {
		done = s.renderDone
		s.renderDone = nil
		if s.closed {
			ctrl = s.stopCtrl
			s.stopCtrl = nil
		}
	}
	s.mu.Unlock()
	if ctrl != nil {
		ctrl.Close()
	}
	if done != nil {
		close(done)
	}
}

// RenderSubscriptionDownload renders one subscription download on the active controller.
// publicOrigin is validated as the request/base host; an explicitly configured per-format
// URI keeps its documented last-resort advertised-host exception.
func (s *Server) RenderSubscriptionDownload(ctx context.Context, subID, format, publicOrigin string) (string, error) {
	if strings.TrimSpace(publicOrigin) == "" {
		return "", ErrSubscriptionInvalidOrigin
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	host, err := parseDownloadOriginHost(publicOrigin)
	if err != nil {
		return "", err
	}
	return s.renderSubscriptionDownload(ctx, subID, format, SubscriptionDownloadTarget{
		RequestHost:          host,
		resolveConfiguredURI: true,
	})
}

func (s *Server) configuredDownloadURI(ctx context.Context, format string) (string, error) {
	switch format {
	case "json":
		return s.settingService.GetSubJsonURIWithContext(ctx)
	case "clash":
		return s.settingService.GetSubClashURIWithContext(ctx)
	default:
		return s.settingService.GetSubURIWithContext(ctx)
	}
}

// RenderSubscriptionDownloadForRequest renders a download while keeping an explicit
// per-format URI separate from the request host used as the normal fallback.
func (s *Server) RenderSubscriptionDownloadForRequest(ctx context.Context, subID, format, configuredURI, requestHost string) (string, error) {
	return s.renderSubscriptionDownload(ctx, subID, format, SubscriptionDownloadTarget{
		ConfiguredURI: configuredURI,
		RequestHost:   requestHost,
	})
}

func (s *Server) renderSubscriptionDownload(ctx context.Context, subID, format string, target SubscriptionDownloadTarget) (string, error) {
	if s == nil {
		return "", ErrSubscriptionUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	s.mu.Lock()
	if s.closed || s.sub == nil || s.ctx.Err() != nil {
		s.mu.Unlock()
		return "", ErrSubscriptionUnavailable
	}
	ctrl := s.sub
	serverCtx := s.ctx
	if s.activeRenders == 0 {
		s.renderDone = make(chan struct{})
	}
	s.activeRenders++
	s.mu.Unlock()
	defer s.releaseRender()

	renderCtx, cancel := context.WithTimeout(ctx, subscriptionDownloadTimeout)
	defer cancel()
	stop := context.AfterFunc(serverCtx, cancel)
	defer stop()

	if target.resolveConfiguredURI {
		configuredURI, err := s.configuredDownloadURI(renderCtx, format)
		if err != nil {
			if serverCtx.Err() != nil {
				return "", ErrSubscriptionUnavailable
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			if renderErr := renderCtx.Err(); renderErr != nil {
				return "", renderErr
			}
			return "", err
		}
		target.ConfiguredURI = strings.TrimSpace(configuredURI)
	}

	content, err := ctrl.renderSubscriptionDownload(renderCtx, subID, format, target)
	if err != nil {
		if serverCtx.Err() != nil {
			return "", ErrSubscriptionUnavailable
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if renderErr := renderCtx.Err(); renderErr != nil {
			return "", renderErr
		}
		return "", err
	}
	if err := renderCtx.Err(); err != nil {
		if serverCtx.Err() != nil {
			return "", ErrSubscriptionUnavailable
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", err
	}
	if serverCtx.Err() != nil {
		return "", ErrSubscriptionUnavailable
	}
	return content, nil
}

// GetCtx returns the server's context for cancellation and deadline management.
func (s *Server) GetCtx() context.Context {
	return s.ctx
}
