package sub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/subleak"
	"github.com/mhsanaei/3x-ui/v3/internal/util/clientip"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	subMihomoPath      = "/mihomo/"
	subClashLegacyPath = "/clash-legacy/"

	// Which subscription format the route that rendered the page serves.
	subPageFormatRaw   = "raw"
	subPageFormatJSON  = "json"
	subPageFormatClash = "clash"
)

// writeSubError translates a service-layer result into an HTTP response.
// A nil error with no rows means the subId doesn't match anything (deleted
// client, never-existed id) and becomes 404. A real error becomes 500. No
// body — VPN clients only look at the status.
func writeSubError(c *gin.Context, err error) {
	if err == nil || errors.Is(err, errWireguardDeviceUnavailable) {
		c.Status(http.StatusNotFound)
		return
	}
	c.Status(http.StatusInternalServerError)
}

// cachedSubTemplate holds a parsed custom subscription template together with
// the modification time of the file it was parsed from, so the cache can be
// invalidated when an admin edits the template on disk.
type cachedSubTemplate struct {
	tmpl    *template.Template
	modTime time.Time
}

// SUBController handles HTTP requests for subscription links and JSON configurations.
type SUBController struct {
	fetchCursors        subscriptionFetchCursors
	subTitle            string
	subSupportUrl       string
	subProfileMode      string
	subProfileUrl       string
	subAnnounce         string
	subEnableRouting    bool
	subRoutingRules     string
	subJsonRoutingRules string
	subHideSettings     bool
	happConfig          HappConfig
	incyConfig          IncyConfig

	subIncyEnableRouting bool
	subIncyRoutingRules  string

	subPath            string
	subJsonPath        string
	subClashPath       string
	subClashAutoDetect bool
	clashUserAgent     *regexp.Regexp
	jsonAutoDetect     bool
	jsonUserAgent      *regexp.Regexp
	jsonAlwaysArray    bool
	jsonEnabled        bool
	clashEnabled       bool
	pageDisabled       bool
	subEncrypt         bool
	updateInterval     string

	subService         *SubService
	subJsonService     *SubJsonService
	subClashService    *SubClashService
	happProfileService *service.HappProfileSubscriptionService
	clientService      service.ClientService
	settingService     service.SettingService

	subTemplateMu    sync.RWMutex
	subTemplateCache map[string]*cachedSubTemplate

	releaseSettingsCache func()

	rateLimiter       *subRateLimiter
	leakObserve       SubLeakObserver
	trustedProxyCIDRs string
	maxDownloadBytes  int
}

type subControllerConfig struct {
	subPath      string
	subJsonPath  string
	subClashPath string

	subClashAutoDetect     bool
	subClashUserAgentRegex string
	subJsonAutoDetect      bool
	subJsonUserAgentRegex  string
	subJsonAlwaysArray     bool
	subJsonEnabled         bool
	subClashEnabled        bool
	subPageEnabled         bool

	subEncrypt     bool
	remarkTemplate string
	updateInterval string

	subJsonMux            string
	subJsonRules          string
	subJsonDomainStrategy string
	subJsonRoutingRules   string
	subJsonDns            string
	subJsonFinalMask      string
	subJsonObservatory    string
	subClashEnableRouting bool
	subClashRules         string
	subClashRemoteDNS     bool

	subTitle         string
	subSupportURL    string
	subProfileMode   string
	subProfileURL    string
	subAnnounce      string
	subEnableRouting bool
	subRoutingRules  string
	subHideSettings  bool
	happConfig       HappConfig
	incyConfig       IncyConfig

	subIncyEnableRouting bool
	subIncyRoutingRules  string

	rateLimiter       *subRateLimiter
	leakObserve       SubLeakObserver
	trustedProxyCIDRs string
}

type SUBControllerOption func(*subControllerConfig)

// WithSUBRateLimit installs the per-client subscription rate limit guard.
// A nil limiter keeps the historical unlimited behavior.
func WithSUBRateLimit(limiter *subRateLimiter, trustedProxyCIDRs string) SUBControllerOption {
	return func(c *subControllerConfig) {
		c.rateLimiter = limiter
		c.trustedProxyCIDRs = trustedProxyCIDRs
	}
}

// SubLeakObserver records one successful fetch for the sharing alert; it must not block.
type SubLeakObserver func(key subleak.Key, clientIP string, labels func() subleak.Labels)

// subLeakEmailCap is how many clients of one subscription an alert names.
const subLeakEmailCap = 5

// WithSUBLeakObserver feeds successful fetches to the sharing alert.
func WithSUBLeakObserver(observe SubLeakObserver, trustedProxyCIDRs string) SUBControllerOption {
	return func(c *subControllerConfig) {
		c.leakObserve = observe
		if trustedProxyCIDRs != "" {
			c.trustedProxyCIDRs = trustedProxyCIDRs
		}
	}
}

func WithSUBPath(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subPath = value }
}

func WithSUBJsonPath(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonPath = value }
}

func WithSUBClashPath(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subClashPath = value }
}

func WithSUBClashAutoDetect(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subClashAutoDetect = value }
}

func WithSUBClashUserAgentRegex(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subClashUserAgentRegex = value }
}

func WithSUBJsonAutoDetect(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonAutoDetect = value }
}

func WithSUBJsonUserAgentRegex(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonUserAgentRegex = value }
}

func WithSUBJsonAlwaysArray(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonAlwaysArray = value }
}

func WithSUBJsonEnabled(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonEnabled = value }
}

func WithSUBClashEnabled(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subClashEnabled = value }
}

// WithSUBPageEnabled turns the HTML subscription page on or off; it is on by default.
func WithSUBPageEnabled(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subPageEnabled = value }
}

func WithSUBEncryption(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subEncrypt = value }
}

func WithSUBRemarkTemplate(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.remarkTemplate = value }
}

func WithSUBUpdateInterval(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.updateInterval = value }
}

func WithSUBJsonMux(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonMux = value }
}

func WithSUBJsonRules(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonRules = value }
}

func WithSUBJsonDomainStrategy(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonDomainStrategy = value }
}

func WithSUBJsonRoutingRules(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonRoutingRules = value }
}

func WithSUBJsonDns(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonDns = value }
}

func WithSUBJsonFinalMask(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonFinalMask = value }
}

func WithSUBJsonObservatory(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subJsonObservatory = value }
}

func WithSUBClashEnableRouting(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subClashEnableRouting = value }
}

func WithSUBClashRules(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subClashRules = value }
}

func WithSUBClashRemoteDNS(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subClashRemoteDNS = value }
}

func WithSUBTitle(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subTitle = value }
}

func WithSUBSupportURL(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subSupportURL = value }
}

func WithSUBProfileURL(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subProfileURL = value }
}

func WithSUBProfileMode(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subProfileMode = value }
}

func WithSUBAnnounce(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subAnnounce = value }
}

func WithSUBEnableRouting(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subEnableRouting = value }
}

func WithSUBRoutingRules(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subRoutingRules = value }
}

func WithSUBHideSettings(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subHideSettings = value }
}

func WithSUBIncyEnableRouting(value bool) SUBControllerOption {
	return func(config *subControllerConfig) { config.subIncyEnableRouting = value }
}

func WithSUBIncyRoutingRules(value string) SUBControllerOption {
	return func(config *subControllerConfig) { config.subIncyRoutingRules = value }
}

func WithSUBHappConfig(value HappConfig) SUBControllerOption {
	return func(config *subControllerConfig) { config.happConfig = value }
}

func WithSUBIncyConfig(value IncyConfig) SUBControllerOption {
	return func(config *subControllerConfig) { config.incyConfig = value }
}

func defaultSUBControllerConfig() subControllerConfig {
	return subControllerConfig{
		subPath:        "/sub/",
		subJsonPath:    "/json/",
		subClashPath:   "/clash/",
		subEncrypt:     true,
		remarkTemplate: service.DefaultRemarkTemplate,
		updateInterval: "12",
		subProfileMode: service.SubProfileModeNone,
		subPageEnabled: true,
	}
}

// Close unhooks the controller's settings cache from panel mutations.
func (a *SUBController) Close() {
	a.releaseSettingsCache()
}

// NewSUBController creates a new subscription controller with the given configuration.
func NewSUBController(g *gin.RouterGroup, options ...SUBControllerOption) *SUBController {
	config := defaultSUBControllerConfig()
	for _, option := range options {
		option(&config)
	}

	sub := NewSubService(config.remarkTemplate)
	releaseSettingsCache := sub.enableSettingsCache()
	subJsonSvc := NewSubJsonService(config.subJsonMux, config.subJsonRules, config.subJsonFinalMask, config.subJsonRoutingRules, sub)
	subJsonSvc.SetObservatoryConfig(config.subJsonObservatory)
	subJsonSvc.SetDnsConfig(config.subJsonDns)
	subJsonSvc.SetDomainStrategy(config.subJsonDomainStrategy)
	a := &SUBController{
		subTitle:            config.subTitle,
		subSupportUrl:       config.subSupportURL,
		subProfileMode:      config.subProfileMode,
		subProfileUrl:       config.subProfileURL,
		subAnnounce:         config.subAnnounce,
		subEnableRouting:    config.subEnableRouting,
		subRoutingRules:     config.subRoutingRules,
		subJsonRoutingRules: config.subJsonRoutingRules,
		subHideSettings:     config.subHideSettings,
		happConfig:          config.happConfig,
		incyConfig:          config.incyConfig,

		subIncyEnableRouting: config.subIncyEnableRouting,
		subIncyRoutingRules:  config.subIncyRoutingRules,

		subPath:            config.subPath,
		subJsonPath:        config.subJsonPath,
		subClashPath:       config.subClashPath,
		subClashAutoDetect: config.subClashAutoDetect,
		clashUserAgent:     compileUserAgentRegex("Clash/Mihomo", config.subClashUserAgentRegex, service.DefaultSubClashUserAgentRegex),
		jsonAutoDetect:     config.subJsonAutoDetect,
		jsonUserAgent:      compileUserAgentRegex("Xray JSON", config.subJsonUserAgentRegex, service.DefaultSubJsonUserAgentRegex),
		jsonAlwaysArray:    config.subJsonAlwaysArray,
		jsonEnabled:        config.subJsonEnabled,
		clashEnabled:       config.subClashEnabled,
		pageDisabled:       !config.subPageEnabled,
		subEncrypt:         config.subEncrypt,
		updateInterval:     config.updateInterval,

		subService:         sub,
		subJsonService:     subJsonSvc,
		subClashService:    NewSubClashService(config.subClashEnableRouting, config.subClashRules, config.subClashRemoteDNS, sub),
		happProfileService: service.NewHappProfileSubscriptionService(),

		subTemplateCache:     map[string]*cachedSubTemplate{},
		releaseSettingsCache: releaseSettingsCache,

		rateLimiter:       config.rateLimiter,
		leakObserve:       config.leakObserve,
		trustedProxyCIDRs: config.trustedProxyCIDRs,
		maxDownloadBytes:  MaxSubscriptionDownloadBytes,
	}
	a.initRouter(g)
	return a
}

// initRouter registers HTTP routes for subscription links and JSON endpoints
// on the provided router group.
func (a *SUBController) initRouter(g *gin.RouterGroup) {
	// Static assets mount on the engine outside this group: cheap, no DB reads, intentionally unguarded.
	g.Use(subRateLimitGuard(a.rateLimiter, a.trustedProxyCIDRs))
	gLink := g.Group(a.subPath, setNoCacheHeaders)
	gLink.GET(":subid", a.subs)
	gLink.HEAD(":subid", a.subs)
	gLink.GET(":subid/hwid-status", a.hwidStatus)
	gLink.HEAD(":subid/hwid-status", a.hwidStatus)
	if a.jsonEnabled {
		gJson := g.Group(a.subJsonPath, setNoCacheHeaders)
		gJson.GET(":subid", a.subJsons)
		gJson.HEAD(":subid", a.subJsons)
	}
	if a.clashEnabled {
		gClash := g.Group(a.subClashPath, setNoCacheHeaders)
		gClash.GET(":subid", a.subClashs)
		gClash.HEAD(":subid", a.subClashs)
		if sameSubscriptionPath(a.subClashPath, subMihomoPath) {
			// The configured Clash path already provides the full Mihomo profile.
		} else if owner := a.configuredSubscriptionPathOwner(subMihomoPath); owner != "" {
			logger.Warningf("Mihomo subscription alias %q is unavailable because it conflicts with the configured %s path", subMihomoPath, owner)
		} else {
			gMihomo := g.Group(subMihomoPath, setNoCacheHeaders)
			gMihomo.GET(":subid", a.subClashs)
			gMihomo.HEAD(":subid", a.subClashs)
		}
		if owner := a.configuredSubscriptionPathOwner(subClashLegacyPath); owner != "" {
			logger.Warningf("Legacy Clash subscription alias %q is unavailable because it conflicts with the configured %s path", subClashLegacyPath, owner)
		} else {
			gLegacy := g.Group(subClashLegacyPath, setNoCacheHeaders)
			gLegacy.GET(":subid", a.subClashLegacy)
			gLegacy.HEAD(":subid", a.subClashLegacy)
		}
	}
	if owner := a.configuredSubscriptionPathOwner("/happ-json/"); owner != "" {
		logger.Warningf("Happ JSON subscription path %q is unavailable because it conflicts with the configured %s path", "/happ-json/", owner)
	} else {
		gHapp := g.Group("/happ-json/", setNoCacheHeaders)
		gHapp.GET(":subid", a.happJson)
		gHapp.HEAD(":subid", a.happJson)
	}
}

func sameSubscriptionPath(left, right string) bool {
	return strings.Trim(left, "/") == strings.Trim(right, "/")
}

func (a *SUBController) configuredSubscriptionPathOwner(candidate string) string {
	if sameSubscriptionPath(candidate, a.subPath) {
		return "raw subscription"
	}
	if a.jsonEnabled && sameSubscriptionPath(candidate, a.subJsonPath) {
		return "JSON subscription"
	}
	if a.clashEnabled && sameSubscriptionPath(candidate, a.subClashPath) {
		return "Clash subscription"
	}
	return ""
}

// maybeServeSubPage renders the HTML info page when the request comes from a
// browser (Accept: text/html) or explicitly asks for it (?html=1 or ?view=html).
// It reports whether the request was handled. The remark template's per-client
// info is for the content a client app imports — the raw subscription body. A
// browser viewing the HTML info page gets clean, name-only remarks (usage is
// shown in the page summary).
func (a *SUBController) maybeServeSubPage(c *gin.Context, format string) bool {
	accept := c.GetHeader("Accept")
	wantsHTML := strings.Contains(strings.ToLower(accept), "text/html") || c.Query("html") == "1" || strings.EqualFold(c.Query("view"), "html")
	if !wantsHTML {
		return false
	}
	if a.pageDisabled {
		c.String(http.StatusNotFound, "Not Found")
		return true
	}
	page, ok := a.buildSubPageData(c, true)
	if !ok {
		return true
	}
	page.Format = format
	a.serveSubPage(c, page.BasePath, page)
	if a.leakObserve != nil && len(page.Result) > 0 {
		a.checkSubscriptionLeakFor(c, subscriptionFetchKey(c.Param("subid")), func() []string { return page.Emails }, 0)
	}
	return true
}

func (a *SUBController) maybeServeSubInfo(c *gin.Context) bool {
	if !strings.EqualFold(c.Query("format"), "info") {
		return false
	}
	if a.pageDisabled {
		c.String(http.StatusNotFound, "Not Found")
		return true
	}
	page, ok := a.buildSubPageData(c, false)
	if !ok {
		return true
	}
	info := a.subPageContext(page)
	delete(info, "links")
	delete(info, "linkRemarks")
	delete(info, "subFormat")
	info["emails"] = dedupeEmails(page.Emails)
	c.JSON(http.StatusOK, info)
	return true
}

func (a *SUBController) buildSubPageData(c *gin.Context, includeLinks bool) (PageData, bool) {
	subId := c.Param("subid")
	_, host, _, hostHeader := a.subService.ResolveRequest(c)
	subReq := a.subService.ForRequest(host)
	subReq.wireguardDevice = c.Query("wgDevice")
	subReq.subscriptionBody = false
	subReq.linkRemarks = map[string]string{}
	// A browser sends no X-HWID and cannot pass the device gate, so a limited page lists
	// only what a reader without a device may get: the hand-imported configs or none.
	access := service.SubConfigsAll
	if includeLinks {
		var err error
		if access, err = a.clientService.ConfigAccessWithoutDevice(subId); err != nil {
			writeSubError(c, err)
			return PageData{}, false
		}
		if access == service.SubConfigsHandImport {
			subReq.linkFilter = handImportLinkFilter()
		}
	}
	subs, emails, lastOnline, traffic, err := subReq.getSubs(subId)
	if err != nil || subs == nil {
		writeSubError(c, err)
		return PageData{}, false
	}
	subURL, subJsonURL, subClashURL := subReq.BuildURLs(a.subPath, a.subJsonPath, a.subClashPath, subId)
	if !a.jsonEnabled {
		subJsonURL = ""
	}
	if !a.clashEnabled {
		subClashURL = ""
	}
	basePath, exists := c.Get("base_path")
	if !exists {
		basePath = "/"
	}
	basePathStr := basePath.(string)
	metadata := a.metadataForSubRequest(func() *SubService { return subReq }, subId, "")
	page := subReq.BuildPageData(subId, hostHeader, traffic, lastOnline, subs, emails, subURL, subJsonURL, subClashURL, basePathStr, metadata.Title, metadata.SupportURL)
	page.SubAnnounce = metadata.Announce
	if includeLinks {
		// Decide again: a limit set while the page was built must not let its configs through.
		final, err := a.clientService.ConfigAccessWithoutDevice(subId)
		if err != nil {
			writeSubError(c, err)
			return PageData{}, false
		}
		if final == service.SubConfigsNone || (final == service.SubConfigsHandImport && access != final) {
			page.Result, page.LinkRemarks = []string{}, []string{}
		}
	}
	return page, true
}

func dedupeEmails(emails []string) []string {
	out := make([]string, 0, len(emails))
	seen := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		if email == "" {
			continue
		}
		if _, dup := seen[email]; dup {
			continue
		}
		seen[email] = struct{}{}
		out = append(out, email)
	}
	return out
}

// subs handles HTTP requests for subscription links, returning either HTML page or base64-encoded subscription data.
func (a *SUBController) subs(c *gin.Context) {
	userAgent := c.GetHeader("User-Agent")
	requestedFormat := c.Query("format")
	loon := strings.EqualFold(requestedFormat, "loon") ||
		requestedFormat == "" && strings.HasPrefix(strings.ToLower(userAgent), "loon/")
	c.Writer.Header().Add("Vary", "User-Agent")
	if a.maybeServeSubInfo(c) {
		logSubscriptionRoute(userAgent, "info")
		return
	}
	if !loon && a.maybeServeSubPage(c, subPageFormatRaw) {
		logSubscriptionRoute(userAgent, "html")
		return
	}
	format := hwidLinks
	if !loon && shouldAutoServeClash(a.subClashAutoDetect, a.clashEnabled, false, userAgent, a.clashUserAgent) {
		format = hwidClash
	} else if !loon && shouldAutoServeJson(a.jsonAutoDetect, a.jsonEnabled, false, userAgent, a.jsonUserAgent) {
		format = hwidJSONArray
	}
	// A raw 404 leaves old nodes cached; Happ can import a JSON replacement.
	if IsHappClient(userAgent) {
		format = hwidJSONArray
	}
	if !a.enforceHwid(c, format) {
		return
	}
	// Keep the client's existing subscription URL: Happ receives one JSON array
	// containing both the panel's own inbounds and its selected whitelists.
	if IsHappClient(userAgent) || IsIncyClient(userAgent) {
		if _, host, _, _ := a.subService.ResolveRequest(c); a.serveUnifiedHapp(c, c.Param("subid"), host) {
			logSubscriptionRoute(userAgent, "unified-json")
			return
		}
	}
	if format == hwidClash && a.serveClashBody(c, false, false) {
		logSubscriptionRoute(userAgent, "clash")
		return
	}
	if !loon && shouldAutoServeJson(a.jsonAutoDetect, a.jsonEnabled, false, userAgent, a.jsonUserAgent) && a.serveJsonBody(c, true, "application/json; charset=utf-8", false) {
		logSubscriptionRoute(userAgent, "json")
		return
	}
	if loon {
		logSubscriptionRoute(userAgent, "loon")
	} else {
		logSubscriptionRoute(userAgent, "raw")
	}
	subId := c.Param("subid")
	scheme, host, hostWithPort, _ := a.subService.ResolveRequest(c)
	observation := a.fetchCursors.observe(subId)
	rawBody, subReq, traffic, found, err := a.renderStandardBody(c.Request.Context(), subId, host, "", userAgent, c.Query("wgDevice"), loon, observation, false)
	if err != nil || !found {
		writeSubError(c, err)
	} else {
		var result strings.Builder
		result.WriteString(rawBody)

		// Add headers
		header := subReq.subscriptionUserinfo(traffic)
		metadata := a.metadataForSubRequest(func() *SubService { return subReq }, subId, builtinProfileURL(c, scheme, hostWithPort))
		a.ApplyCommonHeaders(c, header, a.updateInterval, metadata.Title, metadata.SupportURL, metadata.ProfileURL, metadata.Announce, a.subEnableRouting, a.subRoutingRules, a.subHideSettings)

		// Incy's profile rides the raw body; other clients must not see that line (#6062).
		if !loon && IsIncyClient(userAgent) && a.subIncyEnableRouting && a.subIncyRoutingRules != "" {
			incyRules, _, err := resolveIncyRoutingSource(a.subIncyRoutingRules)
			if err == nil && strings.TrimSpace(incyRules) != "" {
				result.WriteString(incyRules)
				result.WriteString("\n")
				// INCY ranks a Routing header above a body line, so the shared
				// profile must not override INCY's own one here.
				c.Writer.Header().Del("Routing")
			}
		}

		c.String(200, a.encodeStandardBody(result.String()))
		a.recordSubscriptionFetch(c, subReq.fetchObservation)
	}
}

func (a *SUBController) renderStandardBody(ctx context.Context, subId, host, advertisedHost, userAgent, wgDevice string, loon bool, observation *subscriptionFetchObservation, strictDownload bool) (string, *SubService, xray.ClientTraffic, bool, error) {
	var traffic xray.ClientTraffic
	subReq, err := a.subService.withAdvertisedHost(advertisedHost).ForRequestContext(ctx, host, strictDownload)
	if err != nil {
		return "", nil, traffic, false, err
	}
	subReq.fetchObservation = observation
	subReq.wireguardDevice = wgDevice
	subReq.subscriptionBody = true
	subReq.omitServerDescription = !IsHappClient(userAgent) && !IsIncyClient(userAgent)
	subReq.ss2022Base64Userinfo = IsShadowrocketClient(userAgent)
	subs, _, _, traffic, err := subReq.getSubs(subId)
	if err != nil || subs == nil {
		return "", subReq, traffic, false, err
	}
	if err := subReq.requestErr(); err != nil {
		return "", subReq, traffic, false, err
	}
	var result strings.Builder
	if loon {
		result.WriteString(loonSubscription(subs))
	} else {
		for _, sub := range subs {
			result.WriteString(sub)
			result.WriteByte('\n')
		}
	}
	return result.String(), subReq, traffic, true, nil
}

func (a *SUBController) encodeStandardBody(raw string) string {
	if a.subEncrypt {
		return base64.StdEncoding.EncodeToString([]byte(raw))
	}
	return raw
}

func (a *SUBController) recordSubscriptionFetch(c *gin.Context, observation *subscriptionFetchObservation) {
	if c.Request == nil || observation == nil || c.Request.Method != http.MethodGet || c.Writer.Status() != http.StatusOK {
		return
	}
	last := service.QueueSubscriptionFetch(c.Request.Context(), observation.generation, observation.identities, time.Now().UnixMilli(), observation.omitted)
	if observation.omitted > 0 && last > 0 {
		a.fetchCursors.advance(observation, last)
	}
	a.checkSubscriptionLeak(c, observation)
}

func (a *SUBController) checkSubscriptionLeak(c *gin.Context, observation *subscriptionFetchObservation) {
	if a.leakObserve == nil || observation == nil {
		return
	}
	a.checkSubscriptionLeakFor(c, observation.key, func() []string {
		emails := make([]string, 0, len(observation.identities))
		for _, id := range observation.identities {
			emails = append(emails, id.Email)
		}
		return emails
	}, observation.omitted)
}

func (a *SUBController) checkSubscriptionLeakFor(c *gin.Context, key [sha256.Size]byte, emails func() []string, omitted int) {
	if a.leakObserve == nil || c.Request == nil ||
		c.Request.Method != http.MethodGet || c.Writer.Status() != http.StatusOK {
		return
	}
	ip := clientip.Resolve(c.Request.RemoteAddr, c.GetHeader("X-Real-IP"), c.GetHeader("X-Forwarded-For"), a.trustedProxyCIDRs)
	a.leakObserve(key, ip, func() subleak.Labels {
		cleaned, more := uniqueCappedEmails(emails(), subLeakEmailCap)
		return subleak.Labels{Emails: cleaned, More: more + omitted, MoreApprox: omitted > 0}
	})
}

func uniqueCappedEmails(raw []string, capN int) ([]string, int) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, min(len(raw), capN))
	more := 0
	for _, rawEmail := range raw {
		email := eventbus.CleanSubLeakLabel(rawEmail)
		if email == "" {
			continue
		}
		if _, dup := seen[email]; dup {
			continue
		}
		seen[email] = struct{}{}
		if len(out) < capN {
			out = append(out, email)
		} else {
			more++
		}
	}
	return out, more
}

func shouldAutoServeClash(autoDetect, clashEnabled, wantsHTML bool, userAgent string, userAgentRegex *regexp.Regexp) bool {
	return shouldAutoServeFormat(autoDetect, clashEnabled, wantsHTML, userAgent, userAgentRegex)
}

func shouldAutoServeJson(autoDetect, jsonEnabled, wantsHTML bool, userAgent string, userAgentRegex *regexp.Regexp) bool {
	return shouldAutoServeFormat(autoDetect, jsonEnabled, wantsHTML, userAgent, userAgentRegex)
}

func shouldAutoServeFormat(autoDetect, formatEnabled, wantsHTML bool, userAgent string, userAgentRegex *regexp.Regexp) bool {
	if !autoDetect || !formatEnabled || wantsHTML || userAgentRegex == nil {
		return false
	}
	return userAgentRegex.MatchString(userAgent)
}

func logSubscriptionRoute(userAgent, branch string) {
	logger.Debugf("Subscription request routed: branch=%s user_agent=%q", branch, sanitizeUserAgentForLog(userAgent))
}

func sanitizeUserAgentForLog(userAgent string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, userAgent)
	runes := []rune(clean)
	if len(runes) > 512 {
		return string(runes[:512])
	}
	return clean
}

func compileUserAgentRegex(name, pattern, defaultPattern string) *regexp.Regexp {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		pattern = strings.TrimSpace(defaultPattern)
	}
	if pattern == "" {
		return nil
	}
	compiled, err := regexp.Compile(pattern)
	if err == nil {
		return compiled
	}
	logger.Warningf("Invalid %s User-Agent regex %q; falling back to default %q: %v", name, pattern, defaultPattern, err)
	if strings.TrimSpace(defaultPattern) == "" {
		return nil
	}
	return regexp.MustCompile(defaultPattern)
}

// serveSubPage renders internal/web/dist/subpage.html for the current subscription
// request. The Vite-built SPA reads window.__SUB_PAGE_DATA__ on mount —
// we inject that here, along with window.X_UI_BASE_PATH so the
// page's static asset references resolve correctly when the panel runs
// behind a URL prefix.
func (a *SUBController) serveSubPage(c *gin.Context, basePath string, page PageData) {
	var body []byte
	if diskBody, diskErr := os.ReadFile("internal/web/dist/subpage.html"); diskErr == nil {
		body = diskBody
	} else {
		readBody, err := fs.ReadFile(distFS, "dist/subpage.html")
		if err != nil {
			c.String(http.StatusInternalServerError, "missing embedded subpage")
			return
		}
		body = readBody
	}

	// Vite emits absolute asset URLs (`/assets/...`); when the panel is
	// installed under a custom URL prefix, rewrite them so the bundle
	// loads from `<basePath>assets/...` where the static handler is
	// actually mounted.
	if basePath != "/" && basePath != "" {
		escapedAttrBase := html.EscapeString(basePath)
		body = bytes.ReplaceAll(body, []byte(`src="/assets/`), []byte(`src="`+escapedAttrBase+`assets/`))
		body = bytes.ReplaceAll(body, []byte(`href="/assets/`), []byte(`href="`+escapedAttrBase+`assets/`))
	}

	subData := a.subPageContext(page)

	// When an admin has configured a custom subscription theme, render it
	// instead of the default SPA. We render into a buffer first so a template
	// that fails mid-execution can't leave a partially-written (corrupt)
	// response — on any error we log and fall through to the default page.
	if themeDir, _ := a.settingService.GetSubThemeDir(); themeDir != "" {
		if tmpl, err := a.loadSubTemplate(themeDir); err != nil {
			logger.Error("sub: custom template parse failed, using default page:", err)
		} else if tmpl == nil {
			logger.Warning("sub: subThemeDir set but no usable template found, using default page:", themeDir)
		} else {
			var buf bytes.Buffer
			if execErr := tmpl.Execute(&buf, subData); execErr != nil {
				logger.Error("sub: custom template execution failed, using default page:", execErr)
			} else {
				c.Data(http.StatusOK, "text/html; charset=utf-8", buf.Bytes())
				return
			}
		}
	}

	subDataJSON, err := json.Marshal(subData)
	if err != nil {
		subDataJSON = []byte("{}")
	}

	// Encode as a JSON string literal so <, >, &, and line separators cannot
	// break out of the inline <script> tag.
	escapedBase, _ := json.Marshal(basePath)

	inject := []byte(`<script>window.X_UI_BASE_PATH=` + string(escapedBase) + `;` +
		`window.__SUB_PAGE_DATA__=` + string(subDataJSON) + `;</script></head>`)
	out := bytes.Replace(body, []byte("</head>"), inject, 1)

	c.Data(http.StatusOK, "text/html; charset=utf-8", out)
}

// subPageContext builds the shared view-model map: the template context for
// custom sub themes, the window.__SUB_PAGE_DATA__ payload the SPA reads, and
// (without links) the ?format=info JSON body. The panel's "Calendar Type"
// setting decides whether dates render Gregorian or Jalali — surfaced here so
// consumers match the rest of the panel without a round-trip.
func (a *SUBController) subPageContext(page PageData) map[string]any {
	datepicker, _ := a.settingService.GetDatepicker()
	if datepicker == "" {
		datepicker = "gregorian"
	}
	subUpdates, _ := a.settingService.GetSubUpdates()
	updateHours, _ := strconv.Atoi(subUpdates)

	return map[string]any{
		"sId":           page.SId,
		"enabled":       page.Enabled,
		"isOnline":      page.IsOnline,
		"download":      page.Download,
		"upload":        page.Upload,
		"total":         page.Total,
		"used":          page.Used,
		"remained":      page.Remained,
		"expire":        page.Expire,
		"lastOnline":    page.LastOnline,
		"downloadByte":  page.DownloadByte,
		"uploadByte":    page.UploadByte,
		"totalByte":     page.TotalByte,
		"subUrl":        page.SubUrl,
		"subJsonUrl":    page.SubJsonUrl,
		"subClashUrl":   page.SubClashUrl,
		"subFormat":     page.Format,
		"subTitle":      page.SubTitle,
		"subSupportUrl": page.SubSupportUrl,
		"subUpdates":    updateHours,
		"links":         page.Result,
		"emails":        page.Emails,
		"linkRemarks":   page.LinkRemarks,
		"datepicker":    datepicker,
		"announce":      page.SubAnnounce,
	}
}

func (a *SUBController) enforceHwid(c *gin.Context, format hwidResponseFormat) bool {
	result, err := a.clientService.EnforceHwidForSubID(c.Param("subid"), service.HwidRequest{
		Hwid:        c.GetHeader("X-HWID"),
		UserAgent:   c.GetHeader("User-Agent"),
		DeviceOS:    c.GetHeader("X-Device-OS"),
		OsVersion:   c.GetHeader("X-Ver-OS"),
		DeviceModel: c.GetHeader("X-Device-Model"),
	})
	if err != nil {
		writeSubError(c, err)
		return false
	}
	if !result.Allowed {
		a.writeHwidRejection(c, result, format)
		return false
	}
	applyHwidHeaders(c, result)
	return true
}

func applyHwidHeaders(c *gin.Context, result service.HwidGateResult) {
	if result.Active {
		c.Header("X-Hwid-Active", "true")
	}
	if result.Blocked {
		c.Header("X-Hwid-Blocked", "true")
	}
	if result.NotSupported {
		c.Header("X-Hwid-Not-Supported", "true")
	}
	if result.LimitReached {
		c.Header("X-Hwid-Limit", "true")
	}
	if result.MaxDevicesReached {
		c.Header("X-Hwid-Max-Devices-Reached", "true")
	}
}

// hwidStatus serves read-only device-slot counters for a subscription. It
// deliberately skips enforceHwid: asking about slots must not consume one.
func (a *SUBController) hwidStatus(c *gin.Context) {
	status, found, err := a.clientService.HwidSlotStatusForSubID(c.Param("subid"))
	if err != nil || !found {
		writeSubError(c, err)
		return
	}
	c.JSON(http.StatusOK, status)
}

// setNoCacheHeaders runs on every subscription route group: each one serves a per-subscriber body
// with live traffic, expiry and routing headers that no cache may keep.
func setNoCacheHeaders(c *gin.Context) {
	c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")
}

// loadSubTemplate returns the parsed custom subscription template located in
// themeDir, preferring sub.html over index.html. Parsed templates are cached and
// only re-parsed when the underlying file's modification time changes, so admin
// edits are picked up without paying a disk read + HTML parse on every request.
//
// It returns (nil, nil) when themeDir is not a usable directory or contains no
// template file — the caller should fall back to the default page. A non-nil
// error means a template file exists but failed to parse.
func (a *SUBController) loadSubTemplate(themeDir string) (*template.Template, error) {
	info, err := os.Stat(themeDir)
	if err != nil || !info.IsDir() {
		return nil, nil
	}

	templatePath := filepath.Join(themeDir, "index.html")
	if _, err := os.Stat(filepath.Join(themeDir, "sub.html")); err == nil {
		templatePath = filepath.Join(themeDir, "sub.html")
	}

	fi, err := os.Stat(templatePath)
	if err != nil {
		return nil, nil
	}
	modTime := fi.ModTime()

	a.subTemplateMu.RLock()
	cached := a.subTemplateCache[templatePath]
	a.subTemplateMu.RUnlock()
	if cached != nil && cached.modTime.Equal(modTime) {
		return cached.tmpl, nil
	}

	tmpl, err := template.ParseFiles(templatePath)
	if err != nil {
		return nil, err
	}

	a.subTemplateMu.Lock()
	a.subTemplateCache[templatePath] = &cachedSubTemplate{tmpl: tmpl, modTime: modTime}
	a.subTemplateMu.Unlock()
	return tmpl, nil
}

// subJsons handles HTTP requests for JSON subscription configurations. The
// device limit is enforced on every body route, ?view=raw included (#GHSA-7ww3).
func (a *SUBController) subJsons(c *gin.Context) {
	if strings.EqualFold(c.Query("view"), "raw") {
		if !a.enforceHwid(c, hwidJSON) {
			return
		}
		if !a.serveJsonBody(c, a.jsonAlwaysArray, "application/json; charset=utf-8", true) {
			writeSubError(c, nil)
		}
		return
	}
	if a.maybeServeSubPage(c, subPageFormatJSON) {
		return
	}
	if !a.enforceHwid(c, hwidJSON) {
		return
	}
	if ua := c.GetHeader("User-Agent"); IsHappClient(ua) || IsIncyClient(ua) {
		if _, host, _, _ := a.subService.ResolveRequest(c); a.serveUnifiedHapp(c, c.Param("subid"), host) {
			return
		}
	}
	a.serveJson(c, a.jsonAlwaysArray, "text/plain; charset=utf-8")
}

func (a *SUBController) serveJson(c *gin.Context, alwaysReturnArray bool, contentType string) {
	if !a.serveJsonBody(c, alwaysReturnArray, contentType, false) {
		writeSubError(c, nil)
	}
}

func (a *SUBController) serveJsonBody(c *gin.Context, alwaysReturnArray bool, contentType string, rawDownload bool) bool {
	subId := c.Param("subid")
	scheme, host, hostWithPort, _ := a.subService.ResolveRequest(c)
	observation := a.fetchCursors.observe(subId)
	jsonSub, header, found, err := a.renderJsonBody(c.Request.Context(), subId, host, "", c.Query("wgDevice"), alwaysReturnArray, observation, false)
	if err != nil {
		writeSubError(c, err)
		return true
	}
	if !found {
		return false
	}
	var subReq *SubService
	metadata := a.metadataForSubRequest(func() *SubService {
		if subReq == nil {
			subReq = a.subService.ForRequest(host)
		}
		return subReq
	}, subId, builtinProfileURL(c, scheme, hostWithPort))
	a.ApplyCommonHeaders(c, header, a.updateInterval, metadata.Title, metadata.SupportURL, metadata.ProfileURL, metadata.Announce, a.subEnableRouting, a.subRoutingRules, a.subHideSettings)
	if rawDownload {
		c.Writer.Header().Set("Content-Disposition", `attachment; filename="subscription.json"`)
	}

	c.Data(200, contentType, []byte(jsonSub))
	a.recordSubscriptionFetch(c, observation)
	return true
}

func happSubscriberUsable(records []*model.ClientRecord, traffic xray.ClientTraffic, nowMillis int64) bool {
	if traffic.Total > 0 && traffic.Up+traffic.Down >= traffic.Total {
		return false
	}
	for _, record := range records {
		if record == nil || !record.Enable {
			continue
		}
		if record.ExpiryTime > 0 && record.ExpiryTime <= nowMillis {
			continue
		}
		if record.TotalGB > 0 && traffic.Up+traffic.Down >= record.TotalGB {
			continue
		}
		return true
	}
	return false
}

// happJson serves selected complete Xray JSON profiles from external feeds.
// The subId must name an enabled, unexpired client that still has quota; the
// endpoint is otherwise a public dump of every configured provider profile.
func (a *SUBController) happJson(c *gin.Context) {
	if !a.enforceHwid(c, hwidJSON) {
		return
	}
	_, host, _, _ := a.subService.ResolveRequest(c)
	subID := c.Param("subid")
	subReq := a.subService.ForRequest(host)
	subReq.subscriptionBody = true
	links, _, _, traffic, err := subReq.getSubs(subID)
	if err != nil {
		writeSubError(c, err)
		return
	}
	if mode := subReq.lastInfoNodeMode; mode == infoNodeExpired || mode == infoNodeDepleted || mode == infoNodeDisabled {
		a.serveHappStatusJSON(c, subID, host, traffic, subReq.lastInfoNodeRemark)
		return
	}
	nowMillis := time.Now().UnixMilli()
	records, err := a.clientService.GetRecordsBySubID(subID)
	if err != nil {
		writeSubError(c, err)
		return
	}
	whitelist, err := a.happProfileService.GetWhitelistProfilesForSubID(subID)
	if err != nil {
		logger.Warningf("Happ whitelist subscription read failed: %v", err)
		c.Status(http.StatusInternalServerError)
		return
	}
	// A whitelist-only client has no panel links; it must still receive its
	// provider configs instead of a 404.
	if !happSubscriberUsable(records, traffic, nowMillis) || (len(links) == 0 && len(whitelist) == 0) {
		c.Status(http.StatusNotFound)
		return
	}
	profiles, err := a.happProfileService.GetSelectedProfiles()
	if err != nil {
		logger.Warningf("Happ JSON subscription read failed: %v", err)
		c.Status(http.StatusInternalServerError)
		return
	}
	for i, profile := range profiles {
		profiles[i] = sanitizeHappWhitelist(profile)
	}
	for _, profile := range whitelist {
		profiles = append(profiles, a.applyClientRouting(c, sanitizeHappWhitelist(profile)))
	}
	if len(profiles) == 0 {
		c.Status(http.StatusNotFound)
		return
	}
	body, err := json.Marshal(profiles)
	if err != nil {
		logger.Warningf("Happ JSON subscription serialization failed: %v", err)
		c.Status(http.StatusInternalServerError)
		return
	}
	// Do not apply the panel-wide Routing header here: every document already
	// contains its own DNS, routing rules and balancers. An additional global
	// Happ routing header could override the provider's per-profile behaviour.
	c.Header("Subscription-Userinfo", a.subService.ForRequest(host).subscriptionUserinfo(traffic))
	c.Header("Profile-Update-Interval", a.updateInterval)
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", `attachment; filename="happ-subscription.json"`)
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
	a.recordSubscriptionFetch(c, nil)
}

func (a *SUBController) renderJsonBody(ctx context.Context, subId, host, advertisedHost, wgDevice string, alwaysReturnArray bool, observation *subscriptionFetchObservation, strictDownload bool) (string, string, bool, error) {
	jsonSub, header, err := a.subJsonService.getJSONForRequest(ctx, subId, host, advertisedHost, alwaysReturnArray, observation, strictDownload, wgDevice)
	if err != nil {
		return "", "", false, err
	}
	if len(jsonSub) == 0 && header == "" {
		return "", "", false, nil
	}
	return jsonSub, header, true, nil
}

func (a *SUBController) subClashs(c *gin.Context) {
	a.subClash(c, false)
}

func (a *SUBController) subClashLegacy(c *gin.Context) {
	a.subClash(c, true)
}

func (a *SUBController) subClash(c *gin.Context, legacy bool) {
	if strings.EqualFold(c.Query("view"), "raw") {
		if !a.enforceHwid(c, hwidClash) {
			return
		}
		if !a.serveClashBody(c, true, legacy) {
			writeSubError(c, nil)
		}
		return
	}
	if a.maybeServeSubPage(c, subPageFormatClash) {
		return
	}
	if !a.enforceHwid(c, hwidClash) {
		return
	}
	if !a.serveClashBody(c, false, legacy) {
		writeSubError(c, nil)
	}
}

func (a *SUBController) serveClashBody(c *gin.Context, rawDownload bool, legacy bool) bool {
	subId := c.Param("subid")
	scheme, host, hostWithPort, _ := a.subService.ResolveRequest(c)
	observation := a.fetchCursors.observe(subId)
	clashSub, header, found, err := a.renderClashBody(c.Request.Context(), subId, host, "", c.Query("wgDevice"), legacy, observation, false)
	if err != nil {
		if errors.Is(err, errNoLegacyClashProxies) {
			c.String(http.StatusUnprocessableEntity, err.Error())
			return true
		}
		writeSubError(c, err)
		return true
	}
	if !found {
		return false
	}
	var subReq *SubService
	metadata := a.metadataForSubRequest(func() *SubService {
		if subReq == nil {
			subReq = a.subService.ForRequest(host)
		}
		return subReq
	}, subId, builtinProfileURL(c, scheme, hostWithPort))
	a.ApplyCommonHeaders(c, header, a.updateInterval, metadata.Title, metadata.SupportURL, metadata.ProfileURL, metadata.Announce, a.subEnableRouting, a.subRoutingRules, a.subHideSettings)
	if rawDownload {
		c.Writer.Header().Set("Content-Disposition", `attachment; filename="subscription.yaml"`)
	} else if metadata.Title != "" {
		// Clash clients commonly use Content-Disposition to choose the imported profile name.
		c.Writer.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename*=UTF-8''%s`, url.PathEscape(metadata.Title)))
	}
	c.Data(200, "application/yaml; charset=utf-8", []byte(clashSub))
	a.recordSubscriptionFetch(c, observation)
	return true
}

func (a *SUBController) renderClashBody(ctx context.Context, subId, host, advertisedHost, wgDevice string, legacy bool, observation *subscriptionFetchObservation, strictDownload bool) (string, string, bool, error) {
	clashSub, header, err := a.subClashService.getClashForRequest(ctx, subId, host, advertisedHost, legacy, observation, strictDownload, wgDevice)
	if err != nil {
		return "", "", false, err
	}
	if len(clashSub) == 0 && header == "" {
		return "", "", false, nil
	}
	return clashSub, header, true, nil
}

// renderSubscriptionDownload renders one explicit format for panel downloads without
// User-Agent auto-detection, public rate limiting, or subscriber fetch accounting.
func (a *SUBController) renderSubscriptionDownload(ctx context.Context, subID, format string, target SubscriptionDownloadTarget) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !service.SubIDValid(subID) {
		return "", ErrSubscriptionInvalidID
	}
	switch format {
	case "standard":
	case "json":
		if !a.jsonEnabled {
			return "", ErrSubscriptionJSONDisabled
		}
	case "clash":
		if !a.clashEnabled {
			return "", ErrSubscriptionClashDisabled
		}
	default:
		return "", ErrSubscriptionInvalidFormat
	}

	var advertisedHost string
	requestHost := target.RequestHost
	if strings.TrimSpace(target.ConfiguredURI) != "" {
		var err error
		advertisedHost, err = parseDownloadOriginHost(target.ConfiguredURI)
		if err != nil {
			return "", ErrSubscriptionInvalidOrigin
		}
	}
	if requestHost == "" {
		requestHost = advertisedHost
	}

	// Enforce HWID policy without inventing a device id or returning a dummy replacement body.
	gate, err := a.clientService.EnforceHwidForSubIDWithContext(ctx, subID, service.HwidRequest{})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", err
	}
	if !gate.Allowed {
		return "", hwidDownloadError(gate)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	var (
		body  string
		found bool
	)
	switch format {
	case "standard":
		var raw string
		var subReq *SubService
		raw, subReq, _, found, err = a.renderStandardBody(ctx, subID, requestHost, advertisedHost, "", "", false, nil, true)
		if err == nil && found && subReq != nil {
			err = subReq.requestErr()
		}
		if err == nil && found {
			body = a.encodeStandardBody(raw)
		}
	case "json":
		body, _, found, err = a.renderJsonBody(ctx, subID, requestHost, advertisedHost, "", a.jsonAlwaysArray, nil, true)
	case "clash":
		body, _, found, err = a.renderClashBody(ctx, subID, requestHost, advertisedHost, "", false, nil, true)
	}
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !found {
		return "", ErrSubscriptionNotFound
	}

	limit := a.maxDownloadBytes
	if limit <= 0 {
		limit = MaxSubscriptionDownloadBytes
	}
	if len(body) > limit {
		return "", fmt.Errorf("%w (%d bytes)", ErrSubscriptionPayloadTooLarge, limit)
	}
	return body, nil
}

func parseDownloadOriginHost(publicOrigin string) (string, error) {
	trimmed := strings.TrimSpace(publicOrigin)
	if trimmed == "" {
		return "", ErrSubscriptionInvalidOrigin
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil {
		return "", ErrSubscriptionInvalidOrigin
	}
	return parsed.Hostname(), nil
}

func hwidDownloadError(result service.HwidGateResult) error {
	switch {
	case result.Blocked:
		return ErrSubscriptionHWIDBlocked
	case result.NotSupported:
		return ErrSubscriptionHWIDRequired
	case result.MaxDevicesReached || result.LimitReached:
		return ErrSubscriptionHWIDLimit
	default:
		return ErrSubscriptionHWIDDenied
	}
}

func builtinProfileURL(c *gin.Context, scheme, hostWithPort string) string {
	// Drop download/format selectors so the opt-in link always opens the HTML page.
	profileURL := fmt.Sprintf("%s://%s%s?html=1", scheme, hostWithPort, c.Request.URL.EscapedPath())
	if device := c.Query("wgDevice"); device != "" {
		profileURL += "&wgDevice=" + url.QueryEscape(device)
	}
	return profileURL
}

// ApplyCommonHeaders sets common HTTP headers for subscription responses including user info, update interval, and profile title.
func (a *SUBController) ApplyCommonHeaders(
	c *gin.Context,
	header,
	updateInterval,
	profileTitle string,
	profileSupportUrl string,
	profileUrl string,
	profileAnnounce string,
	profileEnableRouting bool,
	profileRoutingRules string,
	profileHideSettings bool,
) {
	c.Writer.Header().Set("Subscription-Userinfo", header)
	c.Writer.Header().Set("Profile-Update-Interval", updateInterval)

	// Basics
	if profileTitle != "" {
		c.Writer.Header().Set("Profile-Title", "base64:"+base64.StdEncoding.EncodeToString([]byte(profileTitle)))
	}
	if profileSupportUrl != "" {
		c.Writer.Header().Set("Support-Url", profileSupportUrl)
	}
	if profileUrl != "" {
		c.Writer.Header().Set("Profile-Web-Page-Url", profileUrl)
	}
	if profileAnnounce != "" {
		c.Writer.Header().Set("Announce", "base64:"+base64.StdEncoding.EncodeToString([]byte(profileAnnounce)))
	}

	// The Happ tab is Happ-only, so INCY reads it as blank and gets the shared
	// JSON profile instead; INCY takes a routing link of any scheme (#6062).
	incyClient := c.Request != nil && IsIncyClient(c.GetHeader("User-Agent"))
	if incyClient {
		profileEnableRouting, profileRoutingRules = false, ""
	}
	rules, remote, routingErr := resolveRoutingSource(remoteRoutingHapp, profileRoutingRules)
	if strings.TrimSpace(profileRoutingRules) == "" {
		// Happ/INCY fetch the geo files the baked rules reference through this
		// header; unlike the documents, it keeps the profile's own DNS servers.
		rules, remote, routingErr = jsonRoutingHeaderSource(a.subJsonRoutingRules), false, nil
	}
	// The off values undo a previously pushed setting, so they ride the same
	// opt-in as every other Happ header rather than reaching every Happ client.
	happManaged := a.happConfig.AutoDetect && c.Request != nil && IsHappClient(c.GetHeader("User-Agent"))
	if profileEnableRouting {
		c.Writer.Header().Set("Routing-Enable", "true")
	} else if happManaged {
		c.Writer.Header().Set("Routing-Enable", "0")
	}
	if (routingErr == nil || !remote) && strings.TrimSpace(rules) != "" {
		c.Writer.Header().Set("Routing", rules)
	}
	if profileHideSettings {
		c.Writer.Header().Set("Hide-Settings", "1")
	} else if happManaged {
		c.Writer.Header().Set("Hide-Settings", "0")
	}

	ApplyHappHeaders(c, a.happConfig, happManaged)
	ApplyIncyHeaders(c, a.incyConfig, a.incyConfig.AutoDetect && incyClient)
}
