package sub

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/rift"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// RiftConfig carries the panel's Rift subscription settings into SUBController.
type RiftConfig struct {
	AutoDetect           bool
	UserAgentRegex       string
	ResponseFormat       string // auto | base64 | clash_yaml | xray_json
	ConfigDelivery       string // auto | inline | url | external
	ConfigExternalURL    string
	HideConfig           bool
	PingConcurrency      int
	PingConcurrencyScope string // always | mobile_only
	Announce             string
	AnnounceURL          string
	SupportURL           string
	WebPageURL           string
	UpdateInterval       string
	DefaultMode          string // "" | rule | global | direct
	RoutingEnable        string // "" | true | false
	ConfigJSON           string
	EmojiTriggers        string

	SealedEnable   bool
	SealedRequire  bool
	SealedTTL      int
	Ed25519PrivKey string
	AuthSecret     string
}

func (cfg RiftConfig) headerSettings() rift.HeaderSettings {
	return rift.HeaderSettings{
		ConfigDelivery:       cfg.ConfigDelivery,
		ConfigExternalURL:    cfg.ConfigExternalURL,
		HideConfig:           cfg.HideConfig,
		PingConcurrency:      cfg.PingConcurrency,
		PingConcurrencyScope: cfg.PingConcurrencyScope,
		Announce:             cfg.Announce,
		AnnounceURL:          cfg.AnnounceURL,
		SupportURL:           cfg.SupportURL,
		WebPageURL:           cfg.WebPageURL,
		UpdateInterval:       cfg.UpdateInterval,
		DefaultMode:          cfg.DefaultMode,
		RoutingEnable:        cfg.RoutingEnable,
		ConfigJSON:           cfg.ConfigJSON,
		EmojiTriggers:        cfg.EmojiTriggers,
	}
}

const riftCtxConfigKey = "rift.requestConfig"

func (a *SUBController) currentRiftConfig(ctx context.Context) (RiftConfig, error) {
	if a.riftConfigLoader == nil {
		return RiftConfig{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return a.riftConfigLoader(ctx)
}

// cachedRiftConfig loads Rift settings at most once per HTTP request using its cancellable context.
func (a *SUBController) cachedRiftConfig(c *gin.Context) (RiftConfig, error) {
	if c != nil {
		if v, ok := c.Get(riftCtxConfigKey); ok {
			if cfg, ok := v.(RiftConfig); ok {
				return cfg, nil
			}
		}
	}
	ctx := context.Background()
	if c != nil && c.Request != nil {
		ctx = c.Request.Context()
	}
	cfg, err := a.currentRiftConfig(ctx)
	if err == nil && c != nil {
		c.Set(riftCtxConfigKey, cfg)
	}
	return cfg, err
}

// IsRiftClient reports whether the HTTP User-Agent identifies a Rift client (Windows or Android).
func IsRiftClient(userAgent string) bool {
	ua := strings.ToLower(strings.TrimSpace(userAgent))
	return strings.HasPrefix(ua, "rift/") || ua == "rift"
}

// matchRiftUserAgent evaluates userAgent against a single controller-scoped compiled regex.
// Reuses compileUserAgentRegex so custom patterns stay O(1) in memory and fall back cleanly.
func (a *SUBController) matchRiftUserAgent(userAgent, customPattern string) bool {
	p := strings.TrimSpace(customPattern)
	if p == "" {
		return IsRiftClient(userAgent)
	}
	a.riftUAMu.RLock()
	if a.riftUAPattern == p && a.riftUARegex != nil {
		re := a.riftUARegex
		a.riftUAMu.RUnlock()
		return re.MatchString(userAgent)
	}
	a.riftUAMu.RUnlock()

	re := compileUserAgentRegex("Rift", p, service.DefaultSubRiftUserAgentRegex)
	a.riftUAMu.Lock()
	a.riftUAPattern = p
	a.riftUARegex = re
	a.riftUAMu.Unlock()
	return re != nil && re.MatchString(userAgent)
}

const (
	maxRiftReplayEntries = 16384
	maxRiftReplayPerSub  = 64
)

type replayCheckResult int

const (
	replayOK replayCheckResult = iota
	replayDuplicate
	replaySaturated
)

type riftReplayEntry struct {
	subHash [32]byte
	expires time.Time
}

// riftReplayCache tracks live sealed session nonces using fixed 32-byte SHA-256 keys.
// Per-sub caps isolate floods; global overflow evicts the soonest-expiring entry instead of global 429.
type riftReplayCache struct {
	mu      sync.Mutex
	entries map[[32]byte]riftReplayEntry
	perSub  map[[32]byte]int
}

func newRiftReplayCache() *riftReplayCache {
	return &riftReplayCache{
		entries: make(map[[32]byte]riftReplayEntry),
		perSub:  make(map[[32]byte]int),
	}
}

func riftReplayHashes(subID, ts string, nonce []byte) ([32]byte, [32]byte) {
	subHash := sha256.Sum256([]byte(subID))
	h := sha256.New()
	h.Write([]byte(subID))
	h.Write([]byte{0})
	h.Write([]byte(ts))
	h.Write([]byte{0})
	h.Write(nonce)
	var keyHash [32]byte
	copy(keyHash[:], h.Sum(nil))
	return subHash, keyHash
}

func (c *riftReplayCache) removeLocked(keyHash [32]byte, entry riftReplayEntry) {
	delete(c.entries, keyHash)
	c.perSub[entry.subHash]--
	if c.perSub[entry.subHash] <= 0 {
		delete(c.perSub, entry.subHash)
	}
}

func (c *riftReplayCache) pruneExpiredLocked(now time.Time) {
	for k, entry := range c.entries {
		if !now.Before(entry.expires) {
			c.removeLocked(k, entry)
		}
	}
}

func (c *riftReplayCache) evictSoonestLocked() {
	var oldestKey [32]byte
	var oldestEntry riftReplayEntry
	found := false
	for k, entry := range c.entries {
		if !found || entry.expires.Before(oldestEntry.expires) {
			oldestKey = k
			oldestEntry = entry
			found = true
		}
	}
	if found {
		c.removeLocked(oldestKey, oldestEntry)
	}
}

func (c *riftReplayCache) checkAndMark(subHash, keyHash [32]byte, now time.Time, ttl time.Duration) replayCheckResult {
	if c == nil {
		return replayOK
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[keyHash]; ok {
		if now.Before(entry.expires) {
			return replayDuplicate
		}
		c.removeLocked(keyHash, entry)
	}
	if c.perSub[subHash] >= maxRiftReplayPerSub {
		c.pruneExpiredLocked(now)
		if c.perSub[subHash] >= maxRiftReplayPerSub {
			return replaySaturated
		}
	}
	if len(c.entries) >= maxRiftReplayEntries {
		c.pruneExpiredLocked(now)
		if len(c.entries) >= maxRiftReplayEntries {
			c.evictSoonestLocked()
		}
	}
	c.entries[keyHash] = riftReplayEntry{subHash: subHash, expires: now.Add(ttl)}
	c.perSub[subHash]++
	return replayOK
}

// unmark releases a freshly inserted nonce when HWID rejects or rendering fails transiently.
func (c *riftReplayCache) unmark(keyHash [32]byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[keyHash]; ok {
		c.removeLocked(keyHash, entry)
	}
}

func inboundHasXDrive(ib *model.Inbound) bool {
	return ib != nil && ib.Enable && !ib.ExcludeFromSub && effectiveStreamNetwork(ib.StreamSettings) == "xdrive"
}

// subHasXDriveInbound reports whether the subscriber has any active non-excluded XDRIVE inbound
// using the same predicate as getSubs so plain and sealed auto-format decisions match.
func (a *SUBController) subHasXDriveInbound(ctx context.Context, subID, host string) bool {
	if a.subService == nil || strings.TrimSpace(subID) == "" {
		return false
	}
	subReq, err := a.subService.ForRequestContext(ctx, host, false)
	if err != nil {
		if ctx == nil || ctx.Err() == nil {
			logger.Warning("rift: XDRIVE auto-detect failed to prepare sub request:", err)
		}
		return false
	}
	inbounds, err := subReq.loadInboundsBySubId(subID)
	if err != nil {
		if ctx == nil || ctx.Err() == nil {
			logger.Warning("rift: XDRIVE auto-detect failed to load inbounds:", err)
		}
		return false
	}
	if len(inbounds) == 0 {
		return false
	}
	for _, ib := range inbounds {
		if inboundHasXDrive(ib) {
			return true
		}
	}
	return false
}

// effectiveStreamNetwork extracts the lowercased transport name from a streamSettings
// JSON blob, honoring Xray's rule that "method" takes precedence over "network".
func effectiveStreamNetwork(streamSettings string) string {
	if strings.TrimSpace(streamSettings) == "" {
		return ""
	}
	var ss map[string]any
	if err := json.Unmarshal([]byte(streamSettings), &ss); err != nil {
		return ""
	}
	if method, ok := ss["method"].(string); ok && strings.TrimSpace(method) != "" {
		return strings.ToLower(strings.TrimSpace(method))
	}
	if network, ok := ss["network"].(string); ok {
		return strings.ToLower(strings.TrimSpace(network))
	}
	return ""
}

func isRiftSealedRequest(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	return strings.TrimSpace(c.GetHeader(rift.HeaderProtocol)) == "1"
}

func computeRiftHeaders(cfg RiftConfig, hostedConfigURL string) (map[string]string, []byte, string, error) {
	return rift.ComputeHeaders(cfg.headerSettings(), hostedConfigURL)
}

func applyRiftHeaders(c *gin.Context, cfg RiftConfig, hostedConfigURL string) {
	if !cfg.AutoDetect {
		return
	}
	headers, _, _, err := computeRiftHeaders(cfg, hostedConfigURL)
	if err != nil {
		logger.Warning("rift: failed to build remote config headers:", err)
		return
	}
	for k, v := range headers {
		c.Writer.Header().Set(k, v)
	}
}

func (a *SUBController) riftHostedConfigURL(scheme, hostWithPort, subID string) string {
	base := strings.TrimRight(a.subPath, "/")
	if base == "" {
		return fmt.Sprintf("%s://%s/%s/rift-config", scheme, hostWithPort, subID)
	}
	return fmt.Sprintf("%s://%s%s/%s/rift-config", scheme, hostWithPort, base, subID)
}

func riftRequestPath(c *gin.Context) string {
	if c == nil || c.Request == nil || c.Request.URL == nil || c.Request.URL.Path == "" {
		return "/"
	}
	return c.Request.URL.Path
}

func verifyRiftAuthHeader(c *gin.Context, authSecretB64 string, now time.Time) bool {
	secretBytes, err := rift.DecodeBase64Flexible(authSecretB64)
	if err != nil || len(secretBytes) != rift.RSKAuthSecretLen {
		return false
	}
	keyAuth := strings.TrimSpace(c.GetHeader(rift.HeaderKeyAuth))
	ts := strings.TrimSpace(c.GetHeader(rift.HeaderTS))
	nonce := strings.TrimSpace(c.GetHeader(rift.HeaderNonce))
	if keyAuth == "" || ts == "" || nonce == "" {
		return false
	}
	tsInt, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	skew := now.Sub(time.Unix(tsInt, 0))
	if skew < 0 {
		skew = -skew
	}
	if skew > rift.MaxSessionSkew {
		return false
	}
	return rift.VerifyKeyAuth(secretBytes, ts, nonce, riftRequestPath(c), keyAuth)
}

// enforceRiftAccessGate enforces RequireSeal and AuthSecret for requests identifying as Rift.
// Fails closed with 503 for Rift requests if settings cannot be loaded; non-Rift clients proceed.
func (a *SUBController) enforceRiftAccessGate(c *gin.Context) (RiftConfig, bool) {
	ua := c.GetHeader("User-Agent")
	sealedReq := isRiftSealedRequest(c)
	cfg, err := a.cachedRiftConfig(c)
	if err != nil {
		if IsRiftClient(ua) || sealedReq {
			logger.Error("rift: failed to load settings:", err)
			c.Status(http.StatusServiceUnavailable)
			return RiftConfig{}, false
		}
		return RiftConfig{}, true
	}
	if !cfg.AutoDetect {
		return cfg, true
	}
	if !a.matchRiftUserAgent(ua, cfg.UserAgentRegex) && !sealedReq {
		return cfg, true
	}
	if cfg.SealedEnable && cfg.SealedRequire {
		c.Header("X-Rift-Sealed-Required", "true")
		c.Status(http.StatusUpgradeRequired)
		return cfg, false
	}
	if authSecretB64 := strings.TrimSpace(cfg.AuthSecret); authSecretB64 != "" {
		if !verifyRiftAuthHeader(c, authSecretB64, time.Now().UTC()) {
			logger.Warning("rift: missing or invalid X-Rift-Key-Auth")
			c.Status(http.StatusForbidden)
			return cfg, false
		}
	}
	return cfg, true
}

func normalizeSealedNodes(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		for _, line := range strings.Split(entry, "\n") {
			trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			if trimmed == "" {
				continue
			}
			out = append(out, trimmed)
		}
	}
	return out
}

func normalizePingConcurrencyScope(scope string) string {
	if strings.EqualFold(strings.TrimSpace(scope), "mobile_only") {
		return "mobile_only"
	}
	return "always"
}

// riftConfigHandler serves GET/HEAD <subPath>:subid/rift-config for large hosted remote configs.
// Enforces Rift UA, RequireSealed, AuthSecret, and subscriber existence without spending an HWID slot.
func (a *SUBController) riftConfigHandler(c *gin.Context) {
	cfg, err := a.cachedRiftConfig(c)
	if err != nil {
		logger.Error("rift-config: failed to load settings:", err)
		c.Status(http.StatusServiceUnavailable)
		return
	}
	if !cfg.AutoDetect {
		c.Status(http.StatusNotFound)
		return
	}
	if cfg.SealedEnable && cfg.SealedRequire {
		c.Header("X-Rift-Sealed-Required", "true")
		c.Status(http.StatusUpgradeRequired)
		return
	}
	if !a.matchRiftUserAgent(c.GetHeader("User-Agent"), cfg.UserAgentRegex) {
		c.Status(http.StatusNotFound)
		return
	}
	if authSecretB64 := strings.TrimSpace(cfg.AuthSecret); authSecretB64 != "" {
		if !verifyRiftAuthHeader(c, authSecretB64, time.Now().UTC()) {
			logger.Warning("rift-config: missing or invalid X-Rift-Key-Auth")
			c.Status(http.StatusForbidden)
			return
		}
	}
	subID := strings.TrimSpace(c.Param("subid"))
	if !service.SubIDValid(subID) {
		c.Status(http.StatusNotFound)
		return
	}
	_, found, err := a.clientService.HwidSlotStatusForSubID(subID)
	if err != nil || !found {
		writeSubError(c, err)
		return
	}
	compact, _, cfgErr := rift.BuildEffectiveRemoteConfig(cfg.headerSettings())
	if cfgErr != nil {
		logger.Warning("rift: failed to build hosted rift-config:", cfgErr)
		c.Status(http.StatusInternalServerError)
		return
	}
	if len(compact) == 0 {
		c.Data(http.StatusOK, "application/json; charset=utf-8", []byte(`{"version":1}`))
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", compact)
}

func (a *SUBController) buildSealedPayload(
	c *gin.Context,
	cfg RiftConfig,
	subReq *SubService,
	subID, scheme, host, hostWithPort string,
	nodes []string,
	traffic xray.ClientTraffic,
) rift.SealedPayload {
	// RIFT1 sealed envelopes carry Nodes and optional XrayConfigs (no Clash YAML field in protocol v1).
	var xrayConfigs []json.RawMessage
	respFmt := strings.ToLower(strings.TrimSpace(cfg.ResponseFormat))
	if a.subJsonService != nil && (respFmt == "xray_json" || ((respFmt == "" || respFmt == "auto") && subReq.hasXDriveInbound)) {
		jsonSub, _, jsonErr := a.subJsonService.getJSONForRequest(c.Request.Context(), subID, host, "", true, nil, false, c.Query("wgDevice"))
		if jsonErr == nil && strings.TrimSpace(jsonSub) != "" {
			var parsed []json.RawMessage
			if uErr := json.Unmarshal([]byte(jsonSub), &parsed); uErr == nil && len(parsed) > 0 {
				xrayConfigs = parsed
			}
		}
	}

	metadata := a.metadataForSubRequest(func() *SubService { return subReq }, subID, builtinProfileURL(c, scheme, hostWithPort))
	updateHrs, _ := strconv.Atoi(a.updateInterval)
	if iv := strings.TrimSpace(cfg.UpdateInterval); iv != "" {
		if n, convErr := strconv.Atoi(iv); convErr == nil && n >= rift.MinUpdateHours && n <= rift.MaxUpdateHours {
			updateHrs = n
		}
	}

	announce := metadata.Announce
	if strings.TrimSpace(cfg.Announce) != "" {
		announce = strings.TrimSpace(cfg.Announce)
	}
	supportURL := metadata.SupportURL
	if strings.TrimSpace(cfg.SupportURL) != "" {
		supportURL = strings.TrimSpace(cfg.SupportURL)
	}
	webPageURL := metadata.ProfileURL
	if strings.TrimSpace(cfg.WebPageURL) != "" {
		webPageURL = strings.TrimSpace(cfg.WebPageURL)
	}

	payload := rift.SealedPayload{
		Nodes:         nodes,
		XrayConfigs:   xrayConfigs,
		HideConfig:    cfg.HideConfig,
		EmojiTriggers: rift.ParseEmojiTriggersSetting(cfg.EmojiTriggers),
		Meta: rift.SealedMeta{
			Title:               metadata.Title,
			Announce:            announce,
			AnnounceURL:         strings.TrimSpace(cfg.AnnounceURL),
			SupportURL:          supportURL,
			WebPageURL:          webPageURL,
			UpdateIntervalHours: updateHrs,
			DefaultMode:         strings.ToLower(strings.TrimSpace(cfg.DefaultMode)),
		},
	}
	if cfg.PingConcurrency >= 1 && cfg.PingConcurrency <= rift.MaxPingConcurrency {
		payload.PingConcurrency = cfg.PingConcurrency
		payload.PingConcurrencyScope = normalizePingConcurrencyScope(cfg.PingConcurrencyScope)
	}
	if traffic.Up > 0 || traffic.Down > 0 || traffic.Total > 0 || traffic.ExpiryTime > 0 {
		payload.Meta.Upload = traffic.Up
		payload.Meta.Download = traffic.Down
		payload.Meta.Total = traffic.Total
		payload.Meta.Expire = subReq.effectiveExpireUnix(traffic)
	}

	if _, rc, rcErr := rift.BuildEffectiveRemoteConfig(cfg.headerSettings()); rcErr == nil && rc != nil {
		if rc.HideConfig {
			payload.HideConfig = true
		}
		if rc.DisableQR {
			payload.DisableQR = true
		}
		if rc.DisableURLEdit {
			payload.DisableURLEdit = true
		}
		if payload.Meta.DefaultMode == "" && rc.DefaultMode != "" {
			payload.Meta.DefaultMode = rc.DefaultMode
		}
		if len(payload.EmojiTriggers) == 0 && len(rc.EmojiTriggers) > 0 {
			payload.EmojiTriggers = rc.EmojiTriggers
		}
		if payload.PingConcurrency == 0 && rc.PingConcurrency >= 1 && rc.PingConcurrency <= rift.MaxPingConcurrency {
			payload.PingConcurrency = rc.PingConcurrency
			payload.PingConcurrencyScope = normalizePingConcurrencyScope(rc.PingConcurrencyScope)
		}
		if rc.DNS != nil {
			payload.DNS = rc.DNS
			if len(rc.DNS.Rules) > 0 {
				payload.DNSRules = rc.DNS.Rules
			}
		}
		if rc.Routing != nil {
			if rc.Routing.Standard != nil && rc.Routing.Standard.RouteOrder != "" {
				payload.RouteOrder = rc.Routing.Standard.RouteOrder
			}
			if raw, mErr := json.Marshal(rc.Routing); mErr == nil {
				payload.Routing = raw
			}
		}
		if rc.Theme != nil {
			if raw, mErr := json.Marshal(rc.Theme); mErr == nil {
				payload.Theme = raw
			}
		}
		if len(rc.Buttons) > 0 {
			if raw, mErr := json.Marshal(rc.Buttons); mErr == nil {
				payload.Buttons = raw
			}
		}
	}
	return payload
}

// serveRiftSealed builds and writes an application/vnd.rift.sealed (RIFT1) binary response.
func (a *SUBController) serveRiftSealed(c *gin.Context, hwidFmt hwidResponseFormat) bool {
	if !isRiftSealedRequest(c) {
		return false
	}
	cfg, err := a.cachedRiftConfig(c)
	if err != nil {
		logger.Error("rift sealed: failed to load settings:", err)
		c.Status(http.StatusServiceUnavailable)
		return true
	}
	if !cfg.AutoDetect || !cfg.SealedEnable {
		return false
	}

	subID := strings.TrimSpace(c.Param("subid"))
	if !service.SubIDValid(subID) {
		c.Status(http.StatusNotFound)
		return true
	}

	reqPath := riftRequestPath(c)
	now := time.Now().UTC()

	sess, err := rift.VerifyClientSession(
		c.GetHeader(rift.HeaderPub),
		c.GetHeader(rift.HeaderTS),
		c.GetHeader(rift.HeaderNonce),
		c.GetHeader(rift.HeaderClientSig),
		reqPath,
		now,
	)
	if err != nil {
		logger.Warning("rift sealed: invalid client session:", err)
		c.Status(http.StatusBadRequest)
		return true
	}

	if authSecretB64 := strings.TrimSpace(cfg.AuthSecret); authSecretB64 != "" {
		keyAuth := strings.TrimSpace(c.GetHeader(rift.HeaderKeyAuth))
		secretBytes, derr := rift.DecodeBase64Flexible(authSecretB64)
		if keyAuth == "" || derr != nil || !rift.VerifyKeyAuth(secretBytes, sess.TS, sess.NonceB64, reqPath, keyAuth) {
			logger.Warning("rift sealed: missing or invalid X-Rift-Key-Auth")
			c.Status(http.StatusForbidden)
			return true
		}
	}

	// Verify subscriber exists before touching the replay cache so unknown subIDs cannot consume slots.
	if _, found, lookupErr := a.clientService.HwidSlotStatusForSubID(subID); lookupErr != nil || !found {
		writeSubError(c, lookupErr)
		return true
	}

	subHash, keyHash := riftReplayHashes(subID, sess.TS, sess.Nonce)
	switch a.riftReplay.checkAndMark(subHash, keyHash, now, rift.MaxSessionSkew*2) {
	case replayDuplicate:
		logger.Warning("rift sealed: replayed client session nonce")
		c.Status(http.StatusForbidden)
		return true
	case replaySaturated:
		logger.Warning("rift sealed: per-subscriber replay cache saturated")
		c.Status(http.StatusTooManyRequests)
		return true
	}
	keepNonce := false
	defer func() {
		if !keepNonce {
			a.riftReplay.unmark(keyHash)
		}
	}()

	if !a.enforceHwid(c, hwidFmt) {
		return true
	}

	scheme, host, hostWithPort, _ := a.subService.ResolveRequest(c)
	subReq, err := a.subService.ForRequestContext(c.Request.Context(), host, false)
	if err != nil {
		writeSubError(c, err)
		return true
	}
	subReq.fetchObservation = a.fetchCursors.observe(subID)
	subReq.wireguardDevice = c.Query("wgDevice")
	subReq.subscriptionBody = true
	subReq.omitServerDescription = true
	subs, _, _, traffic, err := subReq.getSubs(subID)
	if err != nil || subs == nil {
		writeSubError(c, err)
		return true
	}
	if reqErr := subReq.requestErr(); reqErr != nil {
		writeSubError(c, reqErr)
		return true
	}

	payload := a.buildSealedPayload(c, cfg, subReq, subID, scheme, host, hostWithPort, normalizeSealedNodes(subs), traffic)
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		logger.Error("rift sealed: marshal payload:", err)
		c.Status(http.StatusInternalServerError)
		return true
	}
	if len(payloadJSON) > rift.MaxSealedPayloadBytes {
		logger.Error("rift sealed: payload exceeds 8 MiB limit:", len(payloadJSON))
		c.Status(http.StatusInternalServerError)
		return true
	}
	if err := rift.CheckJSONDepth(payloadJSON, rift.MaxJSONDepth); err != nil {
		logger.Error("rift sealed: payload exceeds JSON depth limit:", err)
		c.Status(http.StatusInternalServerError)
		return true
	}

	var signPriv ed25519.PrivateKey
	if privB64 := strings.TrimSpace(cfg.Ed25519PrivKey); privB64 != "" {
		rawPriv, derr := rift.DecodeBase64Flexible(privB64)
		if derr != nil || len(rawPriv) != ed25519.PrivateKeySize {
			logger.Error("rift sealed: configured Ed25519 private key is invalid")
			c.Status(http.StatusInternalServerError)
			return true
		}
		signPriv = ed25519.PrivateKey(rawPriv)
	}

	ttlSec := cfg.SealedTTL
	if ttlSec < 60 || ttlSec > 86400 {
		ttlSec = 3600
	}

	envelope, err := rift.SealPayload(sess.ClientPub, sess.Nonce, sess.TS, payloadJSON, rift.SealOptions{
		HideConfig:  payload.HideConfig,
		Compress:    true,
		TTL:         time.Duration(ttlSec) * time.Second,
		Now:         now,
		SignPrivKey: signPriv,
	})
	if err != nil {
		logger.Error("rift sealed: seal payload:", err)
		c.Status(http.StatusInternalServerError)
		return true
	}

	if re := strings.ToLower(strings.TrimSpace(cfg.RoutingEnable)); re == "true" || re == "false" {
		c.Writer.Header().Set("Routing-Enable", re)
	}
	if strings.EqualFold(strings.TrimSpace(cfg.ConfigDelivery), "external") {
		if ext := strings.TrimSpace(cfg.ConfigExternalURL); ext != "" {
			c.Writer.Header().Set("X-Rift-Config-Url", ext)
		}
	}

	keepNonce = true
	c.Data(http.StatusOK, rift.ContentTypeSealed, envelope)
	a.recordSubscriptionFetch(c, subReq.fetchObservation)
	return true
}
