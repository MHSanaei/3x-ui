package sub

import (
	"container/list"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"

	"github.com/gin-gonic/gin"
)

const (
	subHwidSelfServiceHeader = "X-Sub-Self-Service"
	maxHwidResetEntries      = 32768
)

type hwidResetEntry struct {
	subID         string
	lastResetUnix int64
}

// subHwidResetLimiter enforces a bounded in-memory per-subID cooldown for
// self-service HWID removals without adding database tables or migrations.
type subHwidResetLimiter struct {
	mu      sync.Mutex
	maxSize int
	entries map[string]*list.Element
	order   *list.List // front = newest, back = oldest
}

func newSubHwidResetLimiter(maxSize int) *subHwidResetLimiter {
	if maxSize <= 0 {
		maxSize = maxHwidResetEntries
	}
	return &subHwidResetLimiter{
		maxSize: maxSize,
	}
}

func (l *subHwidResetLimiter) remaining(subID string, nowUnix, cooldownSec int64) int64 {
	if cooldownSec <= 0 {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		return 0
	}
	elem, ok := l.entries[subID]
	if !ok {
		return 0
	}
	entry := elem.Value.(*hwidResetEntry)
	elapsed := nowUnix - entry.lastResetUnix
	if elapsed >= cooldownSec {
		l.order.Remove(elem)
		delete(l.entries, subID)
		return 0
	}
	return cooldownSec - elapsed
}

// tryAcquire records a reset timestamp when outside the cooldown window and
// returns rollback state in case the delete fails or matches no rows.
func (l *subHwidResetLimiter) tryAcquire(subID string, nowUnix, cooldownSec int64) (allowed bool, retryAfter int64, prevUnix int64, hadPrev bool) {
	if cooldownSec <= 0 {
		return true, 0, 0, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		l.entries = make(map[string]*list.Element)
		l.order = list.New()
	}
	if elem, ok := l.entries[subID]; ok {
		entry := elem.Value.(*hwidResetEntry)
		elapsed := nowUnix - entry.lastResetUnix
		if elapsed < cooldownSec {
			return false, cooldownSec - elapsed, 0, false
		}
		prevUnix = entry.lastResetUnix
		hadPrev = true
		entry.lastResetUnix = nowUnix
		l.order.MoveToFront(elem)
		return true, 0, prevUnix, hadPrev
	}
	l.evictExpiredLocked(nowUnix, cooldownSec)
	for l.order.Len() >= l.maxSize {
		oldest := l.order.Back()
		if oldest == nil {
			break
		}
		l.order.Remove(oldest)
		delete(l.entries, oldest.Value.(*hwidResetEntry).subID)
	}
	elem := l.order.PushFront(&hwidResetEntry{subID: subID, lastResetUnix: nowUnix})
	l.entries[subID] = elem
	return true, 0, 0, false
}

func (l *subHwidResetLimiter) rollback(subID string, prevUnix int64, hadPrev bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		return
	}
	elem, ok := l.entries[subID]
	if !ok {
		return
	}
	if hadPrev {
		elem.Value.(*hwidResetEntry).lastResetUnix = prevUnix
		return
	}
	l.order.Remove(elem)
	delete(l.entries, subID)
}

func (l *subHwidResetLimiter) evictExpiredLocked(nowUnix, cooldownSec int64) {
	for elem := l.order.Back(); elem != nil; {
		prev := elem.Prev()
		entry := elem.Value.(*hwidResetEntry)
		if nowUnix-entry.lastResetUnix < cooldownSec {
			break
		}
		l.order.Remove(elem)
		delete(l.entries, entry.subID)
		elem = prev
	}
}

// verifySelfServiceDeleteOrigin blocks cross-origin browser requests using the
// custom header, Fetch metadata, and Origin hostname against the resolved host.
func (a *SUBController) verifySelfServiceDeleteOrigin(c *gin.Context) bool {
	if strings.TrimSpace(c.GetHeader(subHwidSelfServiceHeader)) != "1" {
		logger.Debugf("sub hwid self-service rejected: missing %s header from %s", subHwidSelfServiceHeader, c.ClientIP())
		return false
	}
	if secFetchSite := strings.ToLower(strings.TrimSpace(c.GetHeader("Sec-Fetch-Site"))); secFetchSite == "cross-site" {
		logger.Debugf("sub hwid self-service rejected: cross-site request from %s", c.ClientIP())
		return false
	}
	if origin := strings.TrimSpace(c.GetHeader("Origin")); origin != "" {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Hostname() == "" {
			logger.Debugf("sub hwid self-service rejected: invalid Origin %q from %s", origin, c.ClientIP())
			return false
		}
		_, reqHost, _, _ := a.subService.ResolveRequest(c)
		if reqHost == "" || !strings.EqualFold(parsed.Hostname(), reqHost) {
			logger.Debugf("sub hwid self-service rejected: Origin host %q != request host %q from %s", parsed.Hostname(), reqHost, c.ClientIP())
			return false
		}
	}
	return true
}

func (a *SUBController) selfServiceHwidConfig() (enabled bool, cooldownHours int, cooldownSec int64) {
	if a.pageDisabled {
		return false, 0, 0
	}
	on, err := a.settingService.GetSubHwidSelfServiceEnable()
	if err != nil || !on {
		return false, 0, 0
	}
	hours, err := a.settingService.GetSubHwidSelfServiceCooldownHours()
	if err != nil || hours < 0 {
		hours = 24
	}
	if hours > service.MaxSubHwidSelfServiceCooldownHours {
		hours = service.MaxSubHwidSelfServiceCooldownHours
	}
	return true, hours, int64(hours) * 3600
}

type hwidSelfServiceResponse struct {
	Active            bool                            `json:"active"`
	Limit             int                             `json:"limit"`
	Registered        int                             `json:"registered"`
	Remaining         int                             `json:"remaining"`
	Full              bool                            `json:"full"`
	CooldownHours     int                             `json:"cooldownHours"`
	RetryAfterSeconds int64                           `json:"retryAfterSeconds"`
	Devices           []service.SelfServiceHwidDevice `json:"devices"`
}

func (a *SUBController) hwidDevices(c *gin.Context) {
	enabled, cooldownHours, cooldownSec := a.selfServiceHwidConfig()
	if !enabled {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	subID := strings.TrimSpace(c.Param("subid"))
	status, devices, found, err := a.clientService.ListSelfServiceHwidsForSubID(subID)
	if err != nil || !found {
		writeSubError(c, err)
		return
	}
	retryAfter := a.hwidResetLimiter.remaining(subID, time.Now().Unix(), cooldownSec)
	c.JSON(http.StatusOK, hwidSelfServiceResponse{
		Active:            status.Active,
		Limit:             status.Limit,
		Registered:        status.Registered,
		Remaining:         status.Remaining,
		Full:              status.Full,
		CooldownHours:     cooldownHours,
		RetryAfterSeconds: retryAfter,
		Devices:           devices,
	})
}

func (a *SUBController) deleteHwidDevice(c *gin.Context) {
	enabled, _, cooldownSec := a.selfServiceHwidConfig()
	if !enabled {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if !a.verifySelfServiceDeleteOrigin(c) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	subID := strings.TrimSpace(c.Param("subid"))
	now := time.Now().Unix()
	allowed, retryAfter, prevUnix, hadPrev := a.hwidResetLimiter.tryAcquire(subID, now, cooldownSec)
	if !allowed {
		c.Header("Retry-After", strconv.FormatInt(retryAfter, 10))
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":             "cooldown_active",
			"retryAfterSeconds": retryAfter,
		})
		return
	}

	found, deleted, err := a.clientService.DeleteSelfServiceHwidForSubID(subID, id)
	if err != nil {
		a.hwidResetLimiter.rollback(subID, prevUnix, hadPrev)
		writeSubError(c, err)
		return
	}
	if !found || !deleted {
		a.hwidResetLimiter.rollback(subID, prevUnix, hadPrev)
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	logger.Infof("sub hwid self-service: removed device id=%d for sub=%s from %s", id, maskSubIDForLog(subID), c.ClientIP())
	a.respondUpdatedSelfServiceHwids(c, subID, now)
}

func (a *SUBController) clearHwidDevices(c *gin.Context) {
	enabled, _, cooldownSec := a.selfServiceHwidConfig()
	if !enabled {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if !a.verifySelfServiceDeleteOrigin(c) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	subID := strings.TrimSpace(c.Param("subid"))
	now := time.Now().Unix()
	allowed, retryAfter, prevUnix, hadPrev := a.hwidResetLimiter.tryAcquire(subID, now, cooldownSec)
	if !allowed {
		c.Header("Retry-After", strconv.FormatInt(retryAfter, 10))
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":             "cooldown_active",
			"retryAfterSeconds": retryAfter,
		})
		return
	}

	found, deleted, err := a.clientService.ClearSelfServiceHwidsForSubID(subID)
	if err != nil {
		a.hwidResetLimiter.rollback(subID, prevUnix, hadPrev)
		writeSubError(c, err)
		return
	}
	if !found {
		a.hwidResetLimiter.rollback(subID, prevUnix, hadPrev)
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if deleted == 0 {
		a.hwidResetLimiter.rollback(subID, prevUnix, hadPrev)
	} else {
		logger.Infof("sub hwid self-service: cleared %d device(s) for sub=%s from %s", deleted, maskSubIDForLog(subID), c.ClientIP())
	}
	a.respondUpdatedSelfServiceHwids(c, subID, now)
}

func maskSubIDForLog(subID string) string {
	if len(subID) <= 4 {
		return "****"
	}
	return subID[:4] + "..."
}

func (a *SUBController) respondUpdatedSelfServiceHwids(c *gin.Context, subID string, nowUnix int64) {
	_, cooldownHours, cooldownSec := a.selfServiceHwidConfig()
	status, devices, found, err := a.clientService.ListSelfServiceHwidsForSubID(subID)
	if err != nil || !found {
		writeSubError(c, err)
		return
	}
	retryAfter := a.hwidResetLimiter.remaining(subID, nowUnix, cooldownSec)
	c.JSON(http.StatusOK, hwidSelfServiceResponse{
		Active:            status.Active,
		Limit:             status.Limit,
		Registered:        status.Registered,
		Remaining:         status.Remaining,
		Full:              status.Full,
		CooldownHours:     cooldownHours,
		RetryAfterSeconds: retryAfter,
		Devices:           devices,
	})
}
