package service

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"mime/multipart"
	stdnet "net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgkern"
	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgnet"
	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/util/sys"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"github.com/google/uuid"
	utls "github.com/refraction-networking/utls"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	"gorm.io/gorm"
)

// ProcessState represents the current state of a system process.
type ProcessState string

// Process state constants
const (
	Running ProcessState = "running" // Process is running normally
	Stop    ProcessState = "stop"    // Process is stopped
	Error   ProcessState = "error"   // Process is in error state
)

// Status represents comprehensive system and application status information.
// It includes CPU, memory, disk, network statistics, and Xray process status.
type Status struct {
	NetworkInterface     *NetworkTrafficSelection `json:"networkInterface,omitempty"`
	networkTrafficSample *networkTrafficSample    `json:"-"`
	ResourceScope        string                   `json:"resourceScope,omitempty"`
	UnavailableMetrics   []string                 `json:"unavailableMetrics,omitempty"`
	SampleAgeMillis      *int64                   `json:"sampleAgeMillis,omitempty" example:"125"`

	T           time.Time `json:"-"`
	Cpu         float64   `json:"cpu"`
	CpuCores    int       `json:"cpuCores"`
	LogicalPro  int       `json:"logicalPro"`
	CpuSpeedMhz float64   `json:"cpuSpeedMhz"`
	Mem         struct {
		Current   uint64  `json:"current"`
		Total     uint64  `json:"total"`
		Available *uint64 `json:"available,omitempty"`
	} `json:"mem"`
	Swap struct {
		Current uint64 `json:"current"`
		Total   uint64 `json:"total"`
	} `json:"swap"`
	Disk struct {
		Current uint64 `json:"current"`
		Total   uint64 `json:"total"`
	} `json:"disk"`
	DiskIO struct {
		Read  uint64 `json:"read"`
		Write uint64 `json:"write"`
	} `json:"diskIO"`
	DiskTraffic struct {
		Read  uint64 `json:"read"`
		Write uint64 `json:"write"`
	} `json:"diskTraffic"`
	Xray struct {
		State    ProcessState `json:"state"`
		ErrorMsg string       `json:"errorMsg"`
		Version  string       `json:"version"`
	} `json:"xray"`
	// AmneziaWG gates the overview's AmneziaWG log view: Configured stays true
	// while an inbound exists but its embedded interface isn't up yet, which
	// is exactly when that view's event lines are worth reading.
	AmneziaWG struct {
		Configured bool `json:"configured"`
		Running    bool `json:"running"`
	} `json:"amneziawg"`
	PanelVersion string    `json:"panelVersion"`
	PanelGuid    string    `json:"panelGuid"`
	Uptime       uint64    `json:"uptime"`
	Loads        []float64 `json:"loads"`
	TcpCount     int       `json:"tcpCount"`
	UdpCount     int       `json:"udpCount"`
	NetIO        struct {
		Up      uint64 `json:"up"`
		Down    uint64 `json:"down"`
		PktUp   uint64 `json:"pktUp"`
		PktDown uint64 `json:"pktDown"`
	} `json:"netIO"`
	NetTraffic struct {
		Sent    uint64 `json:"sent"`
		Recv    uint64 `json:"recv"`
		PktSent uint64 `json:"pktSent"`
		PktRecv uint64 `json:"pktRecv"`
	} `json:"netTraffic"`
	PublicIP struct {
		IPv4 string `json:"ipv4"`
		IPv6 string `json:"ipv6"`
	} `json:"publicIP"`
	AppStats struct {
		Threads uint32 `json:"threads"`
		Mem     uint64 `json:"mem"`
		Uptime  uint64 `json:"uptime"`
	} `json:"appStats"`
}

// Release represents information about a software release from GitHub.
type Release struct {
	TagName         string `json:"tag_name"`         // The tag name of the release
	Body            string `json:"body"`             // The release notes; the dev channel reads its commit from here
	TargetCommitish string `json:"target_commitish"` // The branch/commit the tag points at
	Prerelease      bool   `json:"prerelease"`       // Whether this is a pre-release
}

// ServerService provides business logic for server monitoring and management.
// It handles system status collection, IP detection, and application statistics.
type ServerService struct {
	networkTrafficReader *networkTrafficReader
	lxcMetrics           sys.LXCReader

	xrayService        XrayService
	inboundService     InboundService
	settingService     SettingService
	cachedIPv4         string
	cachedIPv6         string
	nextIPv4Lookup     time.Time
	nextIPv6Lookup     time.Time
	ipv4OKAt           time.Time
	ipv6OKAt           time.Time
	ipv4Fixed          bool
	ipv6Fixed          bool
	ipv6RetryInterval  time.Duration
	publicIPLookupDone chan struct{}
	mu                 sync.Mutex
	lastCPUTimes       cpu.TimesStat
	hasLastCPUSample   bool
	hasNativeCPUSample bool
	emaCPU             float64
	cachedCpuSpeedMhz  float64
	lastCpuInfoAttempt time.Time

	lastStatusMu sync.RWMutex
	lastStatus   *Status
	coldStatusMu sync.Mutex

	versionsCacheMu sync.Mutex
	versionsCache   *cachedXrayVersions

	fail2banMu        sync.Mutex
	fail2banInstalled bool
	fail2banCheckedAt time.Time
}

type cachedXrayVersions struct {
	versions  []string
	fetchedAt time.Time
}

// xrayVersionsCacheTTL bounds how often /getXrayVersion hits GitHub. The list
// is purely informational (rendered in the "switch Xray version" picker) so a
// quarter-hour staleness window is fine and saves the API budget.
const xrayVersionsCacheTTL = 15 * time.Minute

// allowedHistoryBuckets is the bucket-second whitelist for time-series
// aggregation endpoints (server + node metrics). Restricting it prevents
// callers from triggering arbitrary aggregation work and keeps the
// frontend's bucket selector self-documenting.
var allowedHistoryBuckets = map[int]bool{
	2:     true, // 2m
	5:     true, // 5m
	30:    true, // 30m
	60:    true, // 1h
	180:   true, // 3h
	360:   true, // 6h
	720:   true, // 12h
	1440:  true, // 24h
	2880:  true, // 2d
	10080: true, // 7d
}

// IsAllowedHistoryBucket reports whether a bucket-seconds value is in the
// whitelist used by /server/history, /server/cpuHistory, /server/xrayMetricsHistory,
// /server/xrayObservatoryHistory, and /nodes/history.
func IsAllowedHistoryBucket(bucketSeconds int) bool {
	return allowedHistoryBuckets[bucketSeconds]
}

// LastStatus returns the most recent Status snapshot collected by
// RefreshStatus. Safe for concurrent readers.
func (s *ServerService) LastStatus() *Status {
	s.lastStatusMu.RLock()
	defer s.lastStatusMu.RUnlock()
	return s.lastStatus
}

// CurrentStatus never reports "no status yet": the @2s ticker leaves LastStatus
// nil for the first seconds after a restart, and a master probing a node then
// reads the empty snapshot as an offline panel.
func (s *ServerService) CurrentStatus() *Status {
	if status := s.LastStatus(); status != nil {
		return status
	}
	s.coldStatusMu.Lock()
	defer s.coldStatusMu.Unlock()
	if status := s.LastStatus(); status != nil {
		return status
	}
	return s.RefreshStatus()
}

// Fail2banStatus tells the frontend whether the per-client IP limit can
// actually be enforced. Enforcement depends on fail2ban, so a limit set
// without it would silently do nothing.
type Fail2banStatus struct {
	Enabled   bool `json:"enabled"`
	Installed bool `json:"installed"`
	Usable    bool `json:"usable"`
	Windows   bool `json:"windows"`
}

const fail2banInstalledCacheTTL = 30 * time.Second

func (s *ServerService) GetFail2banStatus() Fail2banStatus {
	enabled := isFail2banEnabled()

	installed := false
	if enabled {
		installed = s.isFail2banInstalled()
	}

	return Fail2banStatus{
		Enabled:   enabled,
		Installed: installed,
		Usable:    enabled && installed,
		Windows:   runtime.GOOS == "windows",
	}
}

func isFail2banEnabled() bool {
	value, ok := os.LookupEnv("XUI_ENABLE_FAIL2BAN")
	return !ok || value == "true"
}

func (s *ServerService) isFail2banInstalled() bool {
	s.fail2banMu.Lock()
	defer s.fail2banMu.Unlock()

	if !s.fail2banCheckedAt.IsZero() && time.Since(s.fail2banCheckedAt) < fail2banInstalledCacheTTL {
		return s.fail2banInstalled
	}

	err := exec.CommandContext(context.Background(), "fail2ban-client", "-h").Run()
	s.fail2banInstalled = err == nil
	s.fail2banCheckedAt = time.Now()
	return s.fail2banInstalled
}

// RefreshStatus collects a new system snapshot, stores it as LastStatus, and
// appends it to the system-metrics time series. Returns the new snapshot (may
// be nil if collection failed). Called by the background ticker; the caller is
// responsible for any side effects (websocket broadcast, xray metrics sample).
func (s *ServerService) RefreshStatus() *Status {
	next := s.GetStatus(s.LastStatus())
	if next == nil {
		return nil
	}
	s.lastStatusMu.Lock()
	s.lastStatus = next
	s.lastStatusMu.Unlock()
	s.AppendStatusSample(time.Now(), next)
	return next
}

// GetXrayVersionsCached wraps GetXrayVersions with a TTL cache. On fetch
// failure we serve the last successful list (if any) so the UI doesn't go
// blank during a GitHub API hiccup; if there's no cache at all the underlying
// error is surfaced.
func (s *ServerService) GetXrayVersionsCached() ([]string, error) {
	s.versionsCacheMu.Lock()
	cache := s.versionsCache
	s.versionsCacheMu.Unlock()
	if cache != nil && time.Since(cache.fetchedAt) <= xrayVersionsCacheTTL {
		return cache.versions, nil
	}
	versions, err := s.GetXrayVersions()
	if err != nil {
		if cache != nil {
			logger.Warning("GetXrayVersionsCached: serving stale list:", err)
			return cache.versions, nil
		}
		return nil, err
	}
	s.versionsCacheMu.Lock()
	s.versionsCache = &cachedXrayVersions{versions: versions, fetchedAt: time.Now()}
	s.versionsCacheMu.Unlock()
	return versions, nil
}

// GetDefaultLogOutboundTags scans the default Xray config for freedom and
// blackhole outbound tags so /getXrayLogs can colour-code log lines without
// the controller re-doing the JSON walk. Falls back to the historical
// "direct"/"blocked" defaults when the config can't be read.
func (s *ServerService) GetDefaultLogOutboundTags() (freedoms, blackholes []string) {
	config, err := s.settingService.GetDefaultXrayConfig()
	if err == nil && config != nil {
		if cfgMap, ok := config.(map[string]any); ok {
			if outbounds, ok := cfgMap["outbounds"].([]any); ok {
				for _, outbound := range outbounds {
					obMap, ok := outbound.(map[string]any)
					if !ok {
						continue
					}
					tag, _ := obMap["tag"].(string)
					if tag == "" {
						continue
					}
					switch obMap["protocol"] {
					case "freedom":
						freedoms = append(freedoms, tag)
					case "blackhole":
						blackholes = append(blackholes, tag)
					}
				}
			}
		}
	}
	if len(freedoms) == 0 {
		freedoms = []string{"direct"}
	}
	if len(blackholes) == 0 {
		blackholes = []string{"blocked"}
	}
	return freedoms, blackholes
}

// AggregateCpuHistory returns up to maxPoints averaged buckets of size bucketSeconds.
// Kept for back-compat with the original /panel/api/server/cpuHistory/:bucket route;
// the response key is "cpu" (not "v") so legacy consumers parse unchanged.
func (s *ServerService) AggregateCpuHistory(bucketSeconds int, maxPoints int) []map[string]any {
	out := systemMetrics.aggregate(s.systemMetricKey("cpu"), bucketSeconds, maxPoints)
	for _, p := range out {
		p["cpu"] = p["v"]
		delete(p, "v")
	}
	return out
}

// AggregateSystemMetric returns up to maxPoints averaged buckets for any
// known system metric (see SystemMetricKeys). Output points have keys
// {"t": unixSec, "v": value}; the caller decides how to format the value.
func (s *ServerService) AggregateSystemMetric(metric string, bucketSeconds int, maxPoints int) []map[string]any {
	return systemMetrics.aggregate(s.systemMetricKey(metric), bucketSeconds, maxPoints)
}

// AggregateOverviewHistory returns the metric series used by the overview in
// one response. Each series is capped at maxPoints, keeping dashboard refreshes
// compact even when the selected range spans several hours.
func (s *ServerService) AggregateOverviewHistory(bucketSeconds int, maxPoints int) map[string][]map[string]any {
	metrics := []string{"cpu", "mem", "swap", "diskUsage", "netUp", "netDown", "tcpCount", "udpCount"}
	out := make(map[string][]map[string]any, len(metrics))
	for _, metric := range metrics {
		out[metric] = s.AggregateSystemMetric(metric, bucketSeconds, maxPoints)
	}
	return out
}

type LogEntry struct {
	DateTime    time.Time `json:"DateTime" example:"2025-01-01T12:00:00Z"`
	FromAddress string    `json:"FromAddress" example:"192.0.2.10:54321"`
	ToAddress   string    `json:"ToAddress" example:"example.com:443"`
	Inbound     string    `json:"Inbound" example:"inbound-443"`
	Outbound    string    `json:"Outbound" example:"direct"`
	Email       string    `json:"Email" example:"alice@example.com"`
	Event       int       `json:"Event" example:"0"`
}

type NewUUIDResponse struct {
	UUID string `json:"uuid" example:"550e8400-e29b-41d4-a716-446655440000"`
}

type MLDSA65Response struct {
	Seed   string `json:"seed" example:"mldsa65-seed"`
	Verify string `json:"verify" example:"mldsa65-verify"`
}

type MLKEM768Response struct {
	Seed   string `json:"seed" example:"mlkem768-seed"`
	Client string `json:"client" example:"mlkem768-client"`
}

// maxPublicIPBytes caps an IP echo service's answer; a textual IPv6 address
// with its line ending fits well within it.
const maxPublicIPBytes = 64

func getPublicIP(url string) string {
	client := &http.Client{
		Timeout: 3 * time.Second,
	}

	req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if reqErr != nil {
		return "N/A"
	}
	resp, err := client.Do(req)
	if err != nil {
		return "N/A"
	}
	defer resp.Body.Close()

	// Don't retry if access is blocked or region-restricted
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnavailableForLegalReasons {
		return "N/A"
	}
	if resp.StatusCode != http.StatusOK {
		return "N/A"
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPublicIPBytes))
	if err != nil {
		return "N/A"
	}

	// The answer is cached and sent with every status sample, so only a bare
	// address is accepted; an over-long one is cut above and fails to parse.
	ip, err := netip.ParseAddr(strings.TrimSpace(string(body)))
	if err != nil {
		return "N/A"
	}

	return ip.WithZone("").String()
}

var publicIPv4Services = []string{
	"https://api4.ipify.org",
	"https://ipv4.icanhazip.com",
	"https://v4.api.ipinfo.io/ip",
	"https://ipv4.myexternalip.com/raw",
	"https://4.ident.me",
	"https://check-host.net/ip",
}

var publicIPv6Services = []string{
	"https://api6.ipify.org",
	"https://ipv6.icanhazip.com",
	"https://v6.api.ipinfo.io/ip",
	"https://ipv6.myexternalip.com/raw",
	"https://6.ident.me",
}

const (
	publicIPRefreshInterval = 5 * time.Minute
	publicIPRetryInterval   = time.Minute
)

// publicIPNever is the deadline of a lookup that must not run again.
var publicIPNever = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

type publicIPSettings struct {
	refresh   time.Duration // 0: keep the first successful answer
	ipv6      bool
	override4 string
	override6 string
}

// publicIPSettingsSource is a variable so tests can run without a database.
var publicIPSettingsSource = func(s *ServerService) publicIPSettings {
	p := publicIPSettings{refresh: publicIPRefreshInterval, ipv6: true}
	if m, err := s.settingService.GetPublicIpRefreshMinutes(); err != nil {
		logger.Warning("get public IP refresh interval failed:", err)
	} else {
		p.refresh = time.Duration(m) * time.Minute
	}
	if v, err := s.settingService.GetPublicIpv6Detect(); err != nil {
		logger.Warning("get public IPv6 detection failed:", err)
	} else {
		p.ipv6 = v
	}
	if v, err := s.settingService.GetPublicIpv4Override(); err == nil {
		p.override4 = strings.TrimSpace(v)
	}
	if v, err := s.settingService.GetPublicIpv6Override(); err == nil {
		p.override6 = strings.TrimSpace(v)
	}
	return p
}

// publicIPDeadline is when a successful answer obtained at okAt goes stale.
func publicIPDeadline(okAt time.Time, refresh time.Duration) time.Time {
	if refresh == 0 {
		return publicIPNever
	}
	return okAt.Add(refresh)
}

// settlePublicIP makes one family follow the settings: a fixed value pins it
// and stops lookups; a changed interval re-times the last success.
func settlePublicIP(fixed string, pinned *bool, cached *string, next, okAt *time.Time, refresh time.Duration) {
	switch {
	case fixed != "":
		*cached, *next, *pinned = fixed, publicIPNever, true
	case *pinned:
		// okAt is zeroed so a pre-pin success cannot re-time the next tick.
		*cached, *next, *pinned, *okAt = "", time.Time{}, false, time.Time{}
	case !okAt.IsZero():
		*next = publicIPDeadline(*okAt, refresh)
	}
}

// resolvePublicIPs waits for the initial lookup so cold backups can use it.
// Warm callers use cached addresses while a refresh runs in the background.
func (s *ServerService) resolvePublicIPs() {
	ipv4, ipv6 := s.publicIPs()
	if done := s.resolvePublicIPsInBackground(); done != nil && ipv4 == "" && ipv6 == "" {
		<-done
	}
}

// refreshedPublicIP retains a known address through temporary lookup failures.
func refreshedPublicIP(cached, fetched string, now time.Time, refresh time.Duration) (string, time.Time) {
	if fetched != "" && fetched != "N/A" {
		return fetched, publicIPDeadline(now, refresh)
	}
	if cached == "" {
		cached = "N/A"
	}
	return cached, now.Add(publicIPRetryInterval)
}

func nextPublicIPv6RetryInterval(previous time.Duration) time.Duration {
	switch {
	case previous < time.Minute:
		return time.Minute
	case previous < 2*time.Minute:
		return 2 * time.Minute
	case previous < 5*time.Minute:
		return 5 * time.Minute
	default:
		return 15 * time.Minute
	}
}

// lookupOKAt is the zero time for a failed lookup, so only successes re-time.
func lookupOKAt(fetched string, now time.Time) time.Time {
	if fetched == "" || fetched == "N/A" {
		return time.Time{}
	}
	return now
}

// firstPublicIP returns the first service that answers, or "N/A" when every
// one of them fails.
func firstPublicIP(services []string) string {
	var ip string
	for _, service := range services {
		ip = getPublicIP(service)
		if ip != "N/A" {
			break
		}
	}
	return ip
}

// resolvePublicIPsInBackground shares one lookup without blocking status samples.
// Each address family has its own deadline; cached values stay readable.
func (s *ServerService) resolvePublicIPsInBackground() <-chan struct{} {
	p := publicIPSettingsSource(s)
	fixed6 := p.override6
	if fixed6 == "" && !p.ipv6 {
		fixed6 = "N/A"
	}
	s.mu.Lock()
	settlePublicIP(p.override4, &s.ipv4Fixed, &s.cachedIPv4, &s.nextIPv4Lookup, &s.ipv4OKAt, p.refresh)
	settlePublicIP(fixed6, &s.ipv6Fixed, &s.cachedIPv6, &s.nextIPv6Lookup, &s.ipv6OKAt, p.refresh)
	if done := s.publicIPLookupDone; done != nil {
		s.mu.Unlock()
		return done
	}
	now := time.Now()
	wantIPv4 := !now.Before(s.nextIPv4Lookup)
	wantIPv6 := !now.Before(s.nextIPv6Lookup)
	if !wantIPv4 && !wantIPv6 {
		s.mu.Unlock()
		return nil
	}
	done := make(chan struct{})
	s.publicIPLookupDone = done
	s.mu.Unlock()

	go func() {
		var ipv4, ipv6 string
		if wantIPv4 {
			ipv4 = firstPublicIP(publicIPv4Services)
		}
		if wantIPv6 {
			ipv6 = firstPublicIP(publicIPv6Services)
		}

		s.mu.Lock()
		defer s.mu.Unlock()
		now := time.Now()
		if wantIPv4 && !s.ipv4Fixed {
			s.cachedIPv4, s.nextIPv4Lookup = refreshedPublicIP(s.cachedIPv4, ipv4, now, p.refresh)
			s.ipv4OKAt = lookupOKAt(ipv4, now)
		}
		if wantIPv6 && !s.ipv6Fixed {
			s.cachedIPv6, s.nextIPv6Lookup = refreshedPublicIP(s.cachedIPv6, ipv6, now, p.refresh)
			s.ipv6OKAt = lookupOKAt(ipv6, now)
			if ipv6 != "" && ipv6 != "N/A" {
				s.ipv6RetryInterval = 0
			} else {
				s.ipv6RetryInterval = nextPublicIPv6RetryInterval(s.ipv6RetryInterval)
				s.nextIPv6Lookup = now.Add(s.ipv6RetryInterval)
			}
		}
		s.publicIPLookupDone = nil
		close(done)
	}()
	return done
}

func (s *ServerService) publicIPs() (ipv4 string, ipv6 string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cachedIPv4, s.cachedIPv6
}

var (
	cpuSpeedProbe   = sys.CPUSpeedMHz
	cpuSpeedTimeout = 1500 * time.Millisecond
)

func (s *ServerService) cpuSpeedMHz() float64 {
	s.mu.Lock()
	if s.cachedCpuSpeedMhz != 0 {
		mhz := s.cachedCpuSpeedMhz
		s.mu.Unlock()
		return mhz
	}
	if time.Since(s.lastCpuInfoAttempt) <= 5*time.Minute {
		s.mu.Unlock()
		return 0
	}
	s.lastCpuInfoAttempt = time.Now()
	s.mu.Unlock()

	probe := cpuSpeedProbe
	result := make(chan float64, 1)
	go func() {
		mhz, err := probe()
		if err != nil {
			logger.Warning("get cpu speed failed:", err)
			close(result)
			return
		}
		s.mu.Lock()
		s.cachedCpuSpeedMhz = mhz
		s.mu.Unlock()
		result <- mhz
	}()

	timer := time.NewTimer(cpuSpeedTimeout)
	defer timer.Stop()
	select {
	case mhz := <-result:
		return mhz
	case <-timer.C:
		logger.Warning("cpu info query timed out; will retry later")
		return 0
	}
}

func (s *ServerService) GetStatus(lastStatus *Status) *Status {
	now := time.Now()
	status := &Status{
		T: now,
	}

	scoped, scopeErr := s.lxcMetrics.Read(now)
	if scopeErr != nil {
		logger.Warning("get scoped metrics failed:", scopeErr)
	}
	if scoped != nil {
		applyLXCStats(status, scoped)
	} else {
		// CPU stats
		util, err := s.sampleCPUUtilization()
		if err != nil {
			logger.Warning("get cpu percent failed:", err)
			status.UnavailableMetrics = append(status.UnavailableMetrics, "cpu")
		} else {
			status.Cpu = util
		}

		status.CpuCores, err = cpu.Counts(false)
		if err != nil {
			logger.Warning("get cpu cores count failed:", err)
		}

		status.LogicalPro = runtime.NumCPU()

		status.CpuSpeedMhz = s.cpuSpeedMHz()

		// Uptime
		upTime, err := host.Uptime()
		if err != nil {
			logger.Warning("get uptime failed:", err)
			status.UnavailableMetrics = append(status.UnavailableMetrics, "uptime")
		} else {
			status.Uptime = upTime
		}
	}

	// Memory stats
	memInfo, err := mem.VirtualMemory()
	if err != nil {
		logger.Warning("get virtual memory failed:", err)
	} else {
		status.Mem.Current = memInfo.Used
		status.Mem.Total = memInfo.Total
		status.Mem.Available = new(memInfo.Available)
	}

	if scoped == nil {
		swapInfo, err := mem.SwapMemory()
		if err != nil {
			logger.Warning("get swap memory failed:", err)
		} else {
			status.Swap.Current = swapInfo.Used
			status.Swap.Total = swapInfo.Total
		}
	}

	// Disk stats
	diskInfo, err := disk.Usage("/")
	if err != nil {
		logger.Warning("get disk usage failed:", err)
	} else {
		status.Disk.Current = diskInfo.Used
		status.Disk.Total = diskInfo.Total
	}

	diskIOStats, err := disk.IOCounters()
	if err != nil {
		logger.Warning("get disk io counters failed:", err)
	} else {
		var totalRead, totalWrite uint64
		for _, counter := range diskIOStats {
			totalRead += counter.ReadBytes
			totalWrite += counter.WriteBytes
		}
		status.DiskTraffic.Read = totalRead
		status.DiskTraffic.Write = totalWrite

		if lastStatus != nil {
			duration := now.Sub(lastStatus.T)
			seconds := float64(duration) / float64(time.Second)
			if seconds > 0 && status.DiskTraffic.Read >= lastStatus.DiskTraffic.Read {
				status.DiskIO.Read = uint64(float64(status.DiskTraffic.Read-lastStatus.DiskTraffic.Read) / seconds)
			}
			if seconds > 0 && status.DiskTraffic.Write >= lastStatus.DiskTraffic.Write {
				status.DiskIO.Write = uint64(float64(status.DiskTraffic.Write-lastStatus.DiskTraffic.Write) / seconds)
			}
		}
	}

	// Load averages
	avgState, err := load.Avg()
	if err != nil {
		logger.Warning("get load avg failed:", err)
	} else if validNodeLoad(avgState.Load1) && validNodeLoad(avgState.Load5) && validNodeLoad(avgState.Load15) {
		status.Loads = []float64{avgState.Load1, avgState.Load5, avgState.Load15}
	}

	s.collectNetworkTraffic(status, lastStatus)

	// TCP/UDP connections
	status.TcpCount, err = sys.GetTCPCount()
	if err != nil {
		logger.Warning("get tcp connections failed:", err)
		status.UnavailableMetrics = append(status.UnavailableMetrics, "tcpCount")
	}

	status.UdpCount, err = sys.GetUDPCount()
	if err != nil {
		logger.Warning("get udp connections failed:", err)
		status.UnavailableMetrics = append(status.UnavailableMetrics, "udpCount")
	}

	s.resolvePublicIPsInBackground()
	status.PublicIP.IPv4, status.PublicIP.IPv6 = s.publicIPs()

	// Xray status: the published process decides Running even while its stop is
	// unconfirmed; held-back causes are reported here and in the node list.
	heldBack := s.xrayService.GetHeldBackConfig()
	if process := currentXrayProcess(); process != nil && process.IsRunning() {
		status.Xray.State = Running
		status.Xray.ErrorMsg = heldBack
	} else {
		refused := s.xrayService.refusedConfig()
		if refused != "" || s.xrayService.GetXrayErr() != nil {
			status.Xray.State = Error
		} else {
			status.Xray.State = Stop
		}
		status.Xray.ErrorMsg = joinXrayReasons(refused, s.xrayService.GetXrayResult())
	}
	status.Xray.Version = s.xrayService.GetXrayVersion()

	var amneziawgCount int64
	if err := database.GetDB().Model(model.Inbound{}).
		Where("protocol = ? AND enable = ? AND node_id IS NULL", model.AmneziaWG, true).
		Count(&amneziawgCount).Error; err != nil {
		logger.Warning("count amneziawg inbounds failed:", err)
	}
	status.AmneziaWG.Configured = amneziawgCount > 0
	status.AmneziaWG.Running = amneziawgnet.GetManager().HasRunning() || amneziawgkern.GetManager().HasRunning()

	status.PanelVersion = config.GetPanelVersion()
	if guid, err := s.settingService.GetPanelGuid(); err == nil {
		status.PanelGuid = guid
	}

	// Application stats
	if rss := sys.SelfRSS(); rss > 0 {
		status.AppStats.Mem = rss
	} else {
		var rtm runtime.MemStats
		runtime.ReadMemStats(&rtm)
		status.AppStats.Mem = rtm.Sys
	}
	status.AppStats.Threads = uint32(runtime.NumGoroutine())
	if process := currentXrayProcess(); process != nil && process.IsRunning() {
		status.AppStats.Uptime = process.GetUptime()
	} else {
		status.AppStats.Uptime = 0
	}

	return status
}

// AppendCpuSample is preserved for callers that only have the CPU number.
// New callers should prefer AppendStatusSample which writes the full set.
func (s *ServerService) AppendCpuSample(t time.Time, v float64) {
	systemMetrics.append(s.systemMetricKey("cpu"), t, v)
}

// AppendStatusSample writes one tick of every metric we keep — CPU, memory
// percent, network throughput (bytes/s), online client count, and the three
// load averages. Called by RefreshStatus on the same @2s cadence as
// AppendCpuSample, so all series stay aligned.
func (s *ServerService) AppendStatusSample(t time.Time, status *Status) {
	if status == nil {
		return
	}
	appendScopedMetric(status, "cpu", t, status.Cpu)
	if status.Mem.Total > 0 {
		systemMetrics.append("mem", t, float64(status.Mem.Current)*100.0/float64(status.Mem.Total))
	}
	if status.Swap.Total > 0 {
		appendScopedMetric(status, "swap", t, float64(status.Swap.Current)*100.0/float64(status.Swap.Total))
	} else {
		appendScopedMetric(status, "swap", t, 0)
	}
	appendScopedMetric(status, "netUp", t, float64(status.NetIO.Up))
	appendScopedMetric(status, "netDown", t, float64(status.NetIO.Down))
	systemMetrics.append("diskRead", t, float64(status.DiskIO.Read))
	systemMetrics.append("diskWrite", t, float64(status.DiskIO.Write))
	if status.Disk.Total > 0 {
		systemMetrics.append("diskUsage", t, float64(status.Disk.Current)*100.0/float64(status.Disk.Total))
	}
	appendScopedMetric(status, "pktUp", t, float64(status.NetIO.PktUp))
	appendScopedMetric(status, "pktDown", t, float64(status.NetIO.PktDown))
	systemMetrics.append("tcpCount", t, float64(status.TcpCount))
	systemMetrics.append("udpCount", t, float64(status.UdpCount))
	online := 0
	if process := currentXrayProcess(); process != nil && process.IsRunning() {
		online = len(process.GetOnlineClients())
	}
	systemMetrics.append("online", t, float64(online))
	if len(status.Loads) >= 3 {
		systemMetrics.append("load1", t, status.Loads[0])
		systemMetrics.append("load5", t, status.Loads[1])
		systemMetrics.append("load15", t, status.Loads[2])
	}
}

func (s *ServerService) sampleCPUUtilization() (float64, error) {
	// Try native platform-specific CPU implementation first (Windows, Linux, macOS)
	if pct, err := sys.CPUPercentRaw(); err == nil {
		s.mu.Lock()
		// First call to native method returns 0 (initializes baseline)
		if !s.hasNativeCPUSample {
			s.hasNativeCPUSample = true
			s.mu.Unlock()
			return 0, nil
		}
		// Smooth with EMA
		const alpha = 0.3
		if s.emaCPU == 0 {
			s.emaCPU = pct
		} else {
			s.emaCPU = alpha*pct + (1-alpha)*s.emaCPU
		}
		val := s.emaCPU
		s.mu.Unlock()
		return val, nil
	}
	// If native call fails, fall back to gopsutil times
	// Read aggregate CPU times (all CPUs combined)
	times, err := cpu.Times(false)
	if err != nil {
		return 0, err
	}
	if len(times) == 0 {
		return 0, fmt.Errorf("no cpu times available")
	}

	cur := times[0]

	s.mu.Lock()
	defer s.mu.Unlock()

	// If this is the first sample, initialize and return current EMA (0 by default)
	if !s.hasLastCPUSample {
		s.lastCPUTimes = cur
		s.hasLastCPUSample = true
		return s.emaCPU, nil
	}

	raw, ok := sys.CPUBusyPercent(s.lastCPUTimes, cur)
	s.lastCPUTimes = cur
	if !ok {
		return s.emaCPU, nil
	}

	// Exponential moving average to smooth spikes
	const alpha = 0.3 // smoothing factor (0<alpha<=1). Higher = more responsive, lower = smoother
	if s.emaCPU == 0 {
		// Initialize EMA with the first real reading to avoid long warm-up from zero
		s.emaCPU = raw
	} else {
		s.emaCPU = alpha*raw + (1-alpha)*s.emaCPU
	}

	return s.emaCPU, nil
}

const (
	maxXrayArchiveBytes = 200 << 20
	maxXrayBinaryBytes  = 200 << 20
	// maxXrayDigestBytes caps the .dgst checksum sidecar read; it is a few
	// hundred bytes in practice.
	maxXrayDigestBytes = 64 << 10
	// maxXrayReleasesBytes caps the GitHub release list read; a page of
	// releases with all their assets is a few MiB.
	maxXrayReleasesBytes = 32 << 20
)

// Tests point these at a local server that stands in for GitHub.
var (
	xrayReleasesURL = "https://api.github.com/repos/XTLS/Xray-core/releases"
	xrayDownloadURL = "https://github.com/XTLS/Xray-core/releases/download"
)

func (s *ServerService) GetXrayVersions() ([]string, error) {
	return s.GetXrayVersionsContext(context.Background())
}

func (s *ServerService) GetXrayVersionsContext(ctx context.Context) ([]string, error) {
	const bufferSize = 8192
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, xrayReleasesURL, nil)
	if reqErr != nil {
		return nil, reqErr
	}
	resp, err := s.settingService.NewProxiedHTTPClient(10 * time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Check HTTP status code - GitHub API returns object instead of array on error
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxXrayReleasesBytes))
		var errorResponse struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(bodyBytes, &errorResponse) == nil && errorResponse.Message != "" {
			return nil, fmt.Errorf("GitHub API error: %s", errorResponse.Message)
		}
		return nil, fmt.Errorf("GitHub API returned status %d: %s", resp.StatusCode, resp.Status)
	}

	buffer := bytes.NewBuffer(make([]byte, bufferSize))
	buffer.Reset()
	if _, err := buffer.ReadFrom(io.LimitReader(resp.Body, maxXrayReleasesBytes)); err != nil {
		return nil, err
	}

	var releases []Release
	if err := json.Unmarshal(buffer.Bytes(), &releases); err != nil {
		return nil, err
	}

	var versions []string
	for _, release := range releases {
		tagVersion := strings.TrimPrefix(release.TagName, "v")
		tagParts := strings.Split(tagVersion, ".")
		if len(tagParts) != 3 {
			continue
		}

		major, err1 := strconv.Atoi(tagParts[0])
		minor, err2 := strconv.Atoi(tagParts[1])
		patch, err3 := strconv.Atoi(tagParts[2])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}

		if major > 26 || (major == 26 && minor > 6) || (major == 26 && minor == 6 && patch >= 27) {
			versions = append(versions, release.TagName)
		}
	}
	return versions, nil
}

func (s *ServerService) StopXrayService() error {
	return s.stopXrayService(XrayOriginManual)
}

func (s *ServerService) stopXrayService(origin XrayOrigin) error {
	err := s.xrayService.StopXrayFrom(origin)
	if err != nil {
		logger.Error("stop xray failed:", err)
		return err
	}
	return nil
}

func (s *ServerService) RestartXrayService() error {
	return s.restartXrayService(XrayOriginManual)
}

// DropDepletedSessions coalesces a remote master depletion request on this node (#7411).
func (s *ServerService) DropDepletedSessions(emails []string) error {
	return s.DropDepletedSessionsContext(context.Background(), emails)
}

func (s *ServerService) DropDepletedSessionsContext(ctx context.Context, emails []string) error {
	err := s.xrayService.DropDepletedSessionsContext(ctx, emails)
	if err != nil {
		if !errors.Is(err, ErrDepletionReceiverBusy) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.Error("drop depleted xray sessions failed:", err)
		}
		return err
	}
	return nil
}

func (s *ServerService) ConfirmDepletionCutoff(emails []string) error {
	return s.ConfirmDepletionCutoffContext(context.Background(), emails)
}

func (s *ServerService) ConfirmDepletionCutoffContext(ctx context.Context, emails []string) error {
	return s.xrayService.dropDepletedSessionsContext(ctx, emails, true)
}

func (s *ServerService) restartXrayService(origin XrayOrigin) error {
	err := s.xrayService.RestartXrayFrom(true, origin)
	if err != nil {
		logger.Error("start xray failed:", err)
		return err
	}
	return nil
}

func (s *ServerService) downloadXRayContext(ctx context.Context, version string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	osName := runtime.GOOS
	arch := runtime.GOARCH

	switch osName {
	case "darwin":
		osName = "macos"
	case "windows":
		osName = "windows"
	}

	switch arch {
	case "amd64":
		arch = "64"
	case "arm64":
		arch = "arm64-v8a"
	case "armv7":
		arch = "arm32-v7a"
	case "armv6":
		arch = "arm32-v6"
	case "armv5":
		arch = "arm32-v5"
	case "386":
		arch = "32"
	case "s390x":
		arch = "s390x"
	}

	fileName := fmt.Sprintf("Xray-%s-%s.zip", osName, arch)
	url := fmt.Sprintf("%s/%s/%s", xrayDownloadURL, version, fileName)
	client := s.settingService.NewProxiedHTTPClient(60 * time.Second)
	req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if reqErr != nil {
		return "", reqErr
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download xray: unexpected HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxXrayArchiveBytes {
		return "", fmt.Errorf("download xray: archive exceeds %d bytes", maxXrayArchiveBytes)
	}

	file, err := os.CreateTemp("", "xray-*.zip")
	if err != nil {
		return "", err
	}
	path := file.Name()
	ok := false
	defer func() {
		_ = file.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()

	n, err := io.Copy(file, io.LimitReader(resp.Body, maxXrayArchiveBytes+1))
	if err != nil {
		return "", err
	}
	if n > maxXrayArchiveBytes {
		return "", fmt.Errorf("download xray: archive exceeds %d bytes", maxXrayArchiveBytes)
	}

	// Verify the archive against the SHA2-256 published in the release's .dgst
	// sidecar before installing it. TLS protects the transport, not the artifact;
	// a corrupted or tampered asset must not be installed and run as xray.
	want, err := s.fetchXrayDigestSHA256Context(ctx, client, url+".dgst")
	if err != nil {
		return "", err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(hasher.Sum(nil)); !strings.EqualFold(got, want) {
		// User-facing warning: the archive's SHA-256 does not match the official
		// release checksum, so the download is corrupted or has been tampered
		// with. Abort the install so a bad binary is never run, and tell the user
		// to retry/re-download rather than proceed with a mismatched image.
		return "", fmt.Errorf("Xray update aborted: the downloaded archive does not match the official SHA-256 checksum, so the image is corrupted or differs from the official release. Please exit and re-download the official image, then try again (expected %s, got %s)", want, got)
	}

	ok = true
	return path, nil
}

// fetchXrayDigestSHA256 downloads the .dgst sidecar XTLS publishes next to each
// release asset and returns the SHA2-256 hex digest it lists.
func (s *ServerService) fetchXrayDigestSHA256(client *http.Client, dgstURL string) (string, error) {
	return s.fetchXrayDigestSHA256Context(context.Background(), client, dgstURL)
}

func (s *ServerService) fetchXrayDigestSHA256Context(ctx context.Context, client *http.Client, dgstURL string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("download xray checksum: %w", err)
	}
	req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, dgstURL, nil)
	if reqErr != nil {
		return "", fmt.Errorf("download xray checksum: %w", reqErr)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download xray checksum: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download xray checksum: unexpected HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxXrayDigestBytes))
	if err != nil {
		return "", fmt.Errorf("download xray checksum: %w", err)
	}
	return parseXrayDigestSHA256(raw)
}

// parseXrayDigestSHA256 extracts the lowercase SHA2-256 hex from an XTLS .dgst
// file, whose lines are "ALGO= <hex>" (the relevant one being "SHA2-256= ...").
func parseXrayDigestSHA256(dgst []byte) (string, error) {
	for line := range strings.SplitSeq(string(dgst), "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "SHA2-256=")
		if !ok {
			continue
		}
		h := strings.ToLower(strings.TrimSpace(rest))
		if len(h) != 64 {
			return "", fmt.Errorf("xray checksum: malformed SHA2-256 entry in digest")
		}
		return h, nil
	}
	return "", fmt.Errorf("xray checksum: no SHA2-256 entry in digest")
}

func (s *ServerService) UpdateXray(version string) error {
	return s.UpdateXrayContext(context.Background(), version)
}

func (s *ServerService) UpdateXrayContext(ctx context.Context, version string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// One shared pre-swap budget bounds release lookup, download, staging, geofile
	// wait, and validation before the transport write deadline expires.
	prepCtx, cancelPrep := context.WithTimeout(ctx, xrayUpdatePreSwapTimeout)
	defer cancelPrep()
	if err := prepCtx.Err(); err != nil {
		return err
	}
	versions, err := s.GetXrayVersionsContext(prepCtx)
	if err != nil {
		return err
	}
	if !slices.Contains(versions, version) {
		return fmt.Errorf("xray version %q is not in the fetched release list", version)
	}

	// Keep the running core up until the swap. The download may need its panel egress
	// bridge, and if the candidate fails the config check, clients stay on the old core.
	zipFileName, err := s.downloadXRayContext(prepCtx, version)
	if err != nil {
		return err
	}
	defer os.Remove(zipFileName)
	if err := prepCtx.Err(); err != nil {
		return fmt.Errorf("xray %s installation was canceled before staging: %w", version, err)
	}

	zipFile, err := os.Open(zipFileName)
	if err != nil {
		return err
	}
	defer zipFile.Close()

	stat, err := zipFile.Stat()
	if err != nil {
		return err
	}
	reader, err := zip.NewReader(zipFile, stat.Size())
	if err != nil {
		return err
	}

	// Stage next to the target so the swap is an atomic rename on one filesystem, and
	// keep the target's extension so Windows will run the staged file for the check.
	stageZipFile := func(zipName string, fileName string) (string, error) {
		zipFile, err := reader.Open(zipName)
		if err != nil {
			return "", err
		}
		defer zipFile.Close()
		if err := os.MkdirAll(filepath.Dir(fileName), 0o755); err != nil {
			return "", err
		}
		tmpFile, err := os.CreateTemp(filepath.Dir(fileName), ".xray-*"+filepath.Ext(fileName))
		if err != nil {
			return "", err
		}
		tmpPath := tmpFile.Name()
		ok := false
		defer func() {
			_ = tmpFile.Close()
			if !ok {
				_ = os.Remove(tmpPath)
			}
		}()
		n, err := io.Copy(tmpFile, io.LimitReader(zipFile, maxXrayBinaryBytes+1))
		if err != nil {
			return "", err
		}
		if n > maxXrayBinaryBytes {
			return "", fmt.Errorf("xray binary exceeds %d bytes", maxXrayBinaryBytes)
		}
		if err := tmpFile.Chmod(0o755); err != nil {
			return "", err
		}
		if err := tmpFile.Close(); err != nil {
			return "", err
		}
		ok = true
		return tmpPath, nil
	}

	zipName, target := "xray", xray.GetBinaryPath()
	if runtime.GOOS == "windows" {
		zipName, target = "xray.exe", filepath.Join(config.GetBinFolderPath(), "xray-windows-amd64.exe")
	}
	staged, err := stageZipFile(zipName, target)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	if err := prepCtx.Err(); err != nil {
		return fmt.Errorf("xray %s installation was canceled after staging: %w", version, err)
	}

	if err := s.prepareAndCheckStagedXray(prepCtx, version, staged, target); err != nil {
		return err
	}
	if err := prepCtx.Err(); err != nil {
		return fmt.Errorf("xray %s installation was canceled before swap: %w", version, err)
	}

	patchedCore := false
	if xrayCorePatchBuild != nil {
		patched, patchErr := xrayCorePatchBuild(version, staged)
		if patchErr != nil {
			return fmt.Errorf("xray %s was not installed: targeted-cutoff patch failed: %w", version, patchErr)
		}
		if patched != staged {
			defer os.Remove(patched)
			patchedConfig, cfgErr := s.xrayService.GetXrayConfig()
			if cfgErr != nil {
				return fmt.Errorf("xray %s patched core could not be checked and was not installed: %w", version, cfgErr)
			}
			patchCheckErr := xray.CheckConfigContext(prepCtx, patched, patchedConfig)
			panelOpenVPN.Release(patchedConfig.OpenVPN)
			if patchCheckErr != nil {
				return fmt.Errorf("xray %s patched core failed the config check and was not installed: %w", version, patchCheckErr)
			}
			staged = patched
			patchedCore = true
		}
	}

	if runtime.GOOS == "windows" {
		// Windows cannot replace a running executable.
		if err := s.stopXrayService(XrayOriginBinaryUpdate); err != nil {
			logger.Warning("failed to stop xray before update:", err)
		}
		_ = os.Remove(target)
	}
	if err := os.Rename(staged, target); err != nil {
		return err
	}
	if err := recordInstalledCutoffDigest(patchedCore, target); err != nil {
		return fmt.Errorf("xray %s is installed, but recording its cutoff proof failed: %w", version, err)
	}

	if err := s.xrayService.RestartXrayFrom(true, XrayOriginBinaryUpdate); err != nil {
		logger.Error("start xray failed:", err)
		return fmt.Errorf("xray %s is installed, but the restart failed: %w", version, err)
	}

	return nil
}

var (
	xrayUpdatePreSwapTimeout     = 12 * time.Minute
	stagedGeofileDownloadTimeout = 10 * time.Minute
)

type stagedXrayAuthority struct {
	generation      uint64
	revocationGen   uint64
	stopSeq         uint64
	manuallyStopped bool
}

func captureStagedXrayAuthority() stagedXrayAuthority {
	return stagedXrayAuthority{
		generation:      database.ConnectionGeneration(),
		revocationGen:   xrayState.currentRevocationGen(),
		stopSeq:         xrayState.currentStopSeq(),
		manuallyStopped: isManuallyStopped.Load(),
	}
}

func (a stagedXrayAuthority) lifecycleUnchanged(cur stagedXrayAuthority) bool {
	return a.generation == cur.generation &&
		a.stopSeq == cur.stopSeq &&
		a.manuallyStopped == cur.manuallyStopped
}

func snapshotOptionalExecutable(path string) (os.FileInfo, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return info, true, nil
}

func targetMatchesSnapshot(path string, before os.FileInfo, existed bool) bool {
	cur, err := os.Stat(path)
	if !existed {
		return os.IsNotExist(err)
	}
	return err == nil && xray.SameExecutableFileInfo(before, cur)
}

// prepareAndCheckStagedXray fetches missing routing/scheduled geofiles and any
// legacy-required unscheduled assets for staged, then validates a fresh config.
func (s *ServerService) prepareAndCheckStagedXray(ctx context.Context, version, staged, target string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stagedSnap, err := xray.SnapshotExecutable(staged)
	if err != nil {
		return fmt.Errorf("xray %s staged binary could not be verified and was not installed: %w", version, err)
	}
	targetBefore, targetExisted, err := snapshotOptionalExecutable(target)
	if err != nil {
		return fmt.Errorf("xray %s target binary could not be inspected and was not installed: %w", version, err)
	}

	var xrayConfig *xray.Config
	releasePlan := func() {
		if xrayConfig != nil {
			panelOpenVPN.Release(xrayConfig.OpenVPN)
			xrayConfig = nil
		}
	}
	defer releasePlan()

	authority := captureStagedXrayAuthority()
	xrayConfig, err = s.xrayService.GetXrayConfig()
	if err != nil {
		return err
	}

	waitedForGeofiles := false
	var freshConfigEpoch, freshRevocationGen uint64
	baseMissing := missingGeofiles(xrayConfig)
	_, legacyDownloadable, probeSnap, legacy := classifyCandidateUnscheduledGeofiles(ctx, xrayConfig, staged)
	legacyConfirmed := legacy && probeSnap.MatchesCurrent() && stagedSnap.MatchesCurrent()
	required := baseMissing
	if legacyConfirmed && len(legacyDownloadable) > 0 {
		required = mergeGeofileNames(baseMissing, legacyDownloadable)
	}
	if len(required) > 0 && stagedSnap.MatchesCurrent() {
		// Release the initial OpenVPN plan before waiting on network downloads.
		releasePlan()
		dlCtx, cancel := context.WithTimeout(ctx, stagedGeofileDownloadTimeout)
		dlErr := downloadGeofileNamesContext(dlCtx, required)
		cancel()
		if dlErr != nil {
			return fmt.Errorf("xray %s failed preparing required geo databases and was not installed: %w", version, dlErr)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("xray %s installation was canceled during geo database download: %w", version, err)
		}
		if !stagedSnap.MatchesCurrent() || !targetMatchesSnapshot(target, targetBefore, targetExisted) {
			return fmt.Errorf("xray %s binary state changed before validation and was not installed", version)
		}
		afterDownload := captureStagedXrayAuthority()
		if !authority.lifecycleUnchanged(afterDownload) || afterDownload.revocationGen != authority.revocationGen {
			return fmt.Errorf("xray %s was not installed because panel state changed during geo database download; retry the update", version)
		}
		authority = afterDownload
		waitedForGeofiles = true
		// Capture build state right before rebuilding so post-download CheckConfig guards only wait paths.
		freshConfigEpoch, freshRevocationGen = xrayState.currentBuildState()
		xrayConfig, err = s.xrayService.GetXrayConfig()
		if err != nil {
			return fmt.Errorf("xray %s failed to build current config after geo database download and was not installed: %w", version, err)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("xray %s installation was canceled before validation: %w", version, err)
		}
		stillMissing := missingGeofiles(xrayConfig)
		if legacyConfirmed && probeSnap.MatchesCurrent() && stagedSnap.MatchesCurrent() {
			stillMissing = mergeGeofileNames(stillMissing, downloadableUnscheduledGeofiles(xrayConfig))
		}
		if len(stillMissing) > 0 {
			return fmt.Errorf("xray %s requires newly referenced geo database %s and was not installed; retry the core switch", version, strings.Join(stillMissing, ", "))
		}
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("xray %s installation was canceled before validation: %w", version, err)
	}
	if !stagedSnap.MatchesCurrent() || !targetMatchesSnapshot(target, targetBefore, targetExisted) {
		return fmt.Errorf("xray %s binary state changed before validation and was not installed", version)
	}
	checkErr := xray.CheckConfigContext(ctx, staged, xrayConfig)
	releasePlan()
	if checkErr != nil {
		return fmt.Errorf("xray %s failed the config check and was not installed: %w", version, checkErr)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("xray %s installation was canceled before swap: %w", version, err)
	}
	if !authority.lifecycleUnchanged(captureStagedXrayAuthority()) || !stagedSnap.MatchesCurrent() || !targetMatchesSnapshot(target, targetBefore, targetExisted) {
		return fmt.Errorf("xray %s was not installed because panel core state changed during validation; retry the update", version)
	}
	if waitedForGeofiles {
		curEpoch, curRevocationGen := xrayState.currentBuildState()
		if curEpoch != freshConfigEpoch || curRevocationGen != freshRevocationGen {
			return fmt.Errorf("xray %s was not installed because panel configuration changed during validation; retry the update", version)
		}
	}
	return nil
}

// syslogTimeout keeps a stalled journalctl from hanging the Syslog request (#6629).
var syslogTimeout = 15 * time.Second

func (s *ServerService) GetLogs(count string, level string, syslog string) []string {
	c, _ := strconv.Atoi(count)
	var lines []string

	if syslog == "true" {
		// Check if running on Windows - journalctl is not available
		if runtime.GOOS == "windows" {
			return []string{"Syslog is not supported on Windows. Please use application logs instead by unchecking the 'Syslog' option."}
		}

		// Validate and sanitize count parameter
		countInt, err := strconv.Atoi(count)
		if err != nil || countInt < 1 || countInt > 10000 {
			return []string{"Invalid count parameter - must be a number between 1 and 10000"}
		}

		// Validate level parameter - only allow valid syslog levels
		validLevels := map[string]bool{
			"0": true, "emerg": true,
			"1": true, "alert": true,
			"2": true, "crit": true,
			"3": true, "err": true,
			"4": true, "warning": true,
			"5": true, "notice": true,
			"6": true, "info": true,
			"7": true, "debug": true,
		}
		if !validLevels[level] {
			return []string{"Invalid level parameter - must be a valid syslog level"}
		}

		// Use hardcoded command with validated parameters
		ctx, cancel := context.WithTimeout(context.Background(), syslogTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "journalctl", "-u", "x-ui", "--no-pager", "-n", strconv.Itoa(countInt), "-p", level)
		var out bytes.Buffer
		cmd.Stdout = &out
		err = cmd.Run()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return []string{"journalctl did not answer in time. Try a smaller line count or a less strict level."}
		}
		if err != nil {
			return []string{"Failed to run journalctl command! Make sure systemd is available and x-ui service is registered."}
		}
		lines = strings.Split(out.String(), "\n")
	} else {
		lines = logger.GetLogs(c, level)
	}

	return lines
}

// parseAccessLogFields extracts the structured fields from one Xray access-log
// line. Lines are attacker-influenced (a client's requested destination lands in
// the log verbatim) and may be truncated, so every positional lookup is length
// guarded: a malformed line yields a partial entry rather than panicking.
func parseAccessLogFields(line string) LogEntry {
	var entry LogEntry
	parts := strings.Fields(line)

	for i, part := range parts {

		if i == 0 && len(parts) > 1 {
			dateTime, err := time.ParseInLocation("2006/01/02 15:04:05.999999", parts[0]+" "+parts[1], time.Local)
			if err != nil {
				continue
			}
			entry.DateTime = dateTime.UTC()
		}

		if part == "from" && i+1 < len(parts) {
			entry.FromAddress = strings.TrimLeft(parts[i+1], "/")
		} else if part == "accepted" && i+1 < len(parts) {
			entry.ToAddress = strings.TrimLeft(parts[i+1], "/")
		} else if strings.HasPrefix(part, "[") {
			entry.Inbound = part[1:]
		} else if strings.HasSuffix(part, "]") {
			entry.Outbound = part[:len(part)-1]
		} else if part == "email:" && i+1 < len(parts) {
			entry.Email = parts[i+1]
		}
	}

	return entry
}

// PeerActivity is one peer's live embedded-Device-reported state, the
// counterpart of an Xray access-log entry: a tunnel logs no requests, only
// handshakes and bytes.
type PeerActivity struct {
	Interface  string `json:"interface" example:"awg1"`
	Tag        string `json:"tag" example:"inbound-51820"`
	InboundId  int    `json:"inboundId" example:"1"`
	Email      string `json:"email" example:"peer@example.com"`
	Endpoint   string `json:"endpoint" example:"203.0.113.9:51820"`
	AllowedIPs string `json:"allowedIPs" example:"10.8.1.2/32"`
	// Handshake is unix milliseconds, 0 when the peer has never connected.
	Handshake int64 `json:"handshake" example:"1735732800000"`
	Up        int64 `json:"up" example:"1048576"`
	Down      int64 `json:"down" example:"4194304"`
	Online    bool  `json:"online" example:"true"`
}

// amneziawgOnlineWindow mirrors the standard WireGuard convention (and this
// fork's own prior kernel-module behavior): a handshake this recent counts
// as online.
const amneziawgOnlineWindow = 180 * time.Second

// AmneziaWGLogs is what the overview's AmneziaWG log view renders: the live
// per-peer activity of every running embedded interface, plus the panel's
// own recent AmneziaWG lifecycle log lines that explain a peer being absent
// from Peers at all.
type AmneziaWGLogs struct {
	Peers   []PeerActivity `json:"peers"`
	Events  []string       `json:"events" example:"[\"2025/01/01 12:00:00 amneziawg: started interface awg1 for inbound 1\"]"`
	Running bool           `json:"running" example:"true"`
}

// amneziawgEventMarker selects the panel's own AmneziaWG log lines: every
// logger call in internal/amneziawg, internal/amneziawgnet and their jobs
// prefixes its message with it.
const amneziawgEventMarker = "amneziawg"

// amneziawgLogActivity gathers live PeerActivity rows across every enabled,
// non-node-hosted AmneziaWG inbound, newest handshake first. An inbound
// amneziawgnet has no running Device for yet (not reconciled, disabled,
// errored) contributes no rows -- not reported as an error, since the
// caller (GetAmneziaWGLogs) already has a device-agnostic Running flag from
// amneziawgnet.GetManager().HasRunning() for that.
// clampUint64ToInt64 saturates at math.MaxInt64 instead of wrapping negative,
// for a live uint64 byte counter (amneziawgnet's own UAPI-dump snapshot, not
// a DB-accumulated total) going into an int64 API field -- unreachable in
// practice at real traffic volumes, but a silent negative value would be
// worse than a saturated one if it were ever hit.
func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

func amneziawgLogActivity() []PeerActivity {
	var inbounds []*model.Inbound
	if err := database.GetDB().
		Where("protocol = ? AND enable = ? AND node_id IS NULL", model.AmneziaWG, true).
		Find(&inbounds).Error; err != nil {
		logger.Warning("amneziawg logs: list inbounds failed:", err)
		return nil
	}

	now := time.Now()
	var out []PeerActivity
	for _, inbound := range inbounds {
		inst, ok := amneziawg.InstanceFromInbound(inbound)
		if !ok {
			continue
		}
		diag := amneziawgnet.Diagnose(inbound.Id, inst.Peers)
		if !diag.Running {
			continue
		}
		for _, cd := range diag.Clients {
			var handshakeMs int64
			online := false
			if !cd.LastHandshake.IsZero() {
				handshakeMs = cd.LastHandshake.UnixMilli()
				online = now.Sub(cd.LastHandshake) < amneziawgOnlineWindow
			}
			out = append(out, PeerActivity{
				Interface:  inst.InterfaceName,
				Tag:        inbound.Tag,
				InboundId:  inbound.Id,
				Email:      cd.Email,
				Endpoint:   cd.Endpoint,
				AllowedIPs: cd.AllowedIPs,
				Handshake:  handshakeMs,
				Up:         clampUint64ToInt64(cd.RxBytes),
				Down:       clampUint64ToInt64(cd.TxBytes),
				Online:     online,
			})
		}
	}
	slices.SortFunc(out, func(a, b PeerActivity) int {
		if a.Handshake != b.Handshake {
			return cmp.Compare(b.Handshake, a.Handshake)
		}
		return strings.Compare(a.Email, b.Email)
	})
	return out
}

// GetAmneziaWGLogs returns at most count peer rows and count event lines,
// optionally narrowed to rows whose text contains filter (case-insensitive),
// mirroring GetXrayLogs' own count+filter contract.
func (s *ServerService) GetAmneziaWGLogs(count string, filter string) *AmneziaWGLogs {
	limit, err := strconv.Atoi(count)
	if err != nil || limit < 1 || limit > 10000 {
		limit = 100
	}
	needle := strings.ToLower(strings.TrimSpace(filter))

	logs := &AmneziaWGLogs{Peers: []PeerActivity{}, Events: []string{}, Running: amneziawgnet.GetManager().HasRunning()}

	for _, peer := range amneziawgLogActivity() {
		if len(logs.Peers) >= limit {
			break
		}
		if needle != "" && !strings.Contains(strings.ToLower(peer.Email+" "+peer.Tag+" "+peer.Interface+" "+peer.Endpoint+" "+peer.AllowedIPs), needle) {
			continue
		}
		logs.Peers = append(logs.Peers, peer)
	}

	for _, line := range logger.GetLogs(10000, "debug") {
		if len(logs.Events) >= limit {
			break
		}
		if !strings.Contains(strings.ToLower(line), amneziawgEventMarker) {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(line), needle) {
			continue
		}
		logs.Events = append(logs.Events, line)
	}
	return logs
}

// Xray's HTTP inbound logs the requested URL whole, so an access-log line has
// no length bound; GetXrayLogs keeps this much of a line's start and of its end.
const (
	maxAccessLogLineBytes = 64 << 10
	accessLogLineEndBytes = 1 << 10
)

// readAccessLogLine returns the next line of r. A line longer than r's buffer
// loses its middle and keeps its end (route, email) instead of failing the read.
func readAccessLogLine(r *bufio.Reader) (string, error) {
	chunk, more, err := r.ReadLine()
	if err != nil {
		return "", err
	}
	line := string(chunk)

	var end []byte
	for more {
		chunk, more, err = r.ReadLine()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		end = append(end, chunk...)
		end = end[max(0, len(end)-accessLogLineEndBytes):]
	}
	return line + string(end), nil
}

func (s *ServerService) GetXrayLogs(
	count string,
	filter string,
	showDirect string,
	showBlocked string,
	showProxy string,
	freedoms []string,
	blackholes []string,
) []LogEntry {
	const (
		Direct = iota
		Blocked
		Proxied
	)

	countInt, err := strconv.Atoi(count)
	if err != nil || countInt < 1 || countInt > 10000 {
		countInt = 100
	}
	var entries []LogEntry

	pathToAccessLog, err := xray.GetAccessLogPath()
	if err != nil {
		return nil
	}

	file, err := os.Open(pathToAccessLog)
	if err != nil {
		return nil
	}
	defer file.Close()

	reader := bufio.NewReaderSize(file, maxAccessLogLineBytes)

	for {
		line, err := readAccessLogLine(reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil
		}
		line = strings.TrimSpace(line)

		if line == "" || strings.Contains(line, "api -> api") {
			// skipping empty lines and api calls
			continue
		}

		if filter != "" && !strings.Contains(line, filter) {
			// applying filter if it's not empty
			continue
		}

		entry := parseAccessLogFields(line)

		if logEntryContains(line, freedoms) {
			if showDirect == "false" {
				continue
			}
			entry.Event = Direct
		} else if logEntryContains(line, blackholes) {
			if showBlocked == "false" {
				continue
			}
			entry.Event = Blocked
		} else {
			if showProxy == "false" {
				continue
			}
			entry.Event = Proxied
		}

		// Anyone reaching an inbound port adds lines here, so only the newest
		// countInt entries are kept while reading, not one per line of the file.
		entries = append(entries, entry)
		if len(entries) > countInt {
			entries = entries[1:]
		}
	}

	return entries
}

// isVirtualInterface returns true for loopback and virtual/tunnel interfaces
// that should be excluded from network traffic statistics.
func isVirtualInterface(name string) bool {
	// Exact matches
	if name == "lo" || name == "lo0" {
		return true
	}
	// Prefix matches for virtual/tunnel interfaces
	virtualPrefixes := []string{
		"loopback",
		"docker",
		"br-",
		"veth",
		"virbr",
		"tun",
		"tap",
		"wg",
		"tailscale",
		"zt",
	}
	for _, prefix := range virtualPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func logEntryContains(line string, suffixes []string) bool {
	for _, sfx := range suffixes {
		if strings.Contains(line, sfx+"]") {
			return true
		}
	}
	return false
}

func (s *ServerService) GetConfigJson() (any, error) {
	config, err := s.xrayService.GetRedactedXrayConfig()
	if err != nil {
		return nil, err
	}
	contents, err := json.MarshalIndent(config.Redacted(), "", "  ")
	if err != nil {
		return nil, err
	}

	var jsonData any
	err = json.Unmarshal(contents, &jsonData)
	if err != nil {
		return nil, err
	}

	return jsonData, nil
}

func (s *ServerService) GetDb() ([]byte, error) {
	if database.IsPostgres() {
		return s.exportPostgresDB()
	}
	backupPath, cleanup, err := s.backupSQLite()
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return os.ReadFile(backupPath)
}

func (s *ServerService) backupSQLite() (string, func(), error) {
	backupDir, err := os.MkdirTemp(filepath.Dir(config.GetDBPath()), ".x-ui-backup-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(backupDir) }
	backupPath := filepath.Join(backupDir, "backup.db")
	if err := database.BackupSQLite(backupPath); err != nil {
		cleanup()
		return "", nil, err
	}
	return backupPath, cleanup, nil
}

// BackupFilename returns the filename for a database backup, named after the
// panel's address so a downloaded or Telegram-sent backup identifies the server
// it came from, followed by the current date and time (_YYYY-MM-DD_HHMMSS) so
// files accumulated in Telegram chat history group by server then sort
// chronologically and same-day backups stay distinct. requestHost is the
// browser's address: the getDb handler passes c.Request.Host so a panel download
// is named after whatever address the user reached the panel with, no Listen
// Domain needed. The Telegram bot has no request and passes "", falling back to
// the configured Listen Domain (webDomain) and then the public IP. The extension
// is .dump on PostgreSQL and .db on SQLite; the base falls back to "x-ui" when
// no address is known.
func (s *ServerService) BackupFilename(requestHost string) string {
	ext := ".db"
	if database.IsPostgres() {
		ext = ".dump"
	}
	return s.backupHost(requestHost) + backupDateSuffix(time.Now()) + ext
}

// backupDateSuffix returns the _YYYY-MM-DD_HHMMSS chronological suffix appended
// after the host in backup filenames. Uses server-local time for consistency
// with the timestamp printed in the Telegram backup message body.
func backupDateSuffix(now time.Time) string {
	return "_" + now.Format("2006-01-02_150405")
}

// backupHost picks the address used to name backup files: the browser's request
// host (port stripped) when available, otherwise the configured Listen Domain
// (webDomain) and then the resolved public IP (IPv4 before IPv6), reduced to safe
// filename characters. The public IP is resolved directly rather than read from
// LastStatus so callers whose ServerService never runs the status ticker —
// notably the Telegram bot — still get a real address instead of the "x-ui"
// fallback.
func (s *ServerService) backupHost(requestHost string) string {
	host := extractHostname(strings.TrimSpace(requestHost))
	if host == "" {
		if domain, err := s.settingService.GetWebDomain(); err == nil {
			host = strings.TrimSpace(domain)
		}
	}
	if host == "" {
		s.resolvePublicIPs()
		ipv4, ipv6 := s.publicIPs()
		if ipv4 != "" && ipv4 != "N/A" {
			host = ipv4
		} else if ipv6 != "" && ipv6 != "N/A" {
			host = ipv6
		}
	}
	return sanitizeBackupHost(host)
}

// sanitizeBackupHost reduces a host to characters safe in a download filename
// (the getDb handler enforces ^[a-zA-Z0-9_\-.]+$). IPv6 brackets are stripped
// and any other character — such as the colons in an IPv6 address — becomes a
// hyphen. Returns "x-ui" when nothing usable remains.
func sanitizeBackupHost(host string) string {
	host = strings.Trim(host, "[]")
	var b strings.Builder
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		return "x-ui"
	}
	return out
}

// GetMigration produces a cross-engine migration file plus its filename: on a
// SQLite panel it returns a portable .dump (SQL text), and on a PostgreSQL panel
// it returns a .db SQLite database built from the live data. Either output can
// then seed a panel running on the other backend.
func (s *ServerService) GetMigration() ([]byte, string, error) {
	if database.IsPostgres() {
		tmp, err := os.CreateTemp("", "x-ui-migration-*.db")
		if err != nil {
			return nil, "", err
		}
		tmpPath := tmp.Name()
		tmp.Close()
		defer os.Remove(tmpPath)

		err = s.withPostgresBackupProtection(func(*os.File) error {
			return database.ExportPostgresToSQLite(config.GetDBDSN(), tmpPath)
		})
		if err != nil {
			return nil, "", err
		}
		data, err := os.ReadFile(tmpPath)
		if err != nil {
			return nil, "", err
		}
		return data, "x-ui.db", nil
	}

	backupPath, cleanup, err := s.backupSQLite()
	if err != nil {
		return nil, "", err
	}
	defer cleanup()
	data, err := database.DumpSQLiteToBytes(backupPath)
	if err != nil {
		return nil, "", err
	}
	return data, "x-ui.dump", nil
}

// hostBoundSettingKeys are the settings that describe *this* machine rather
// than the configuration being carried: where the panel and the subscription
// service listen, the certificates they present, and the identity this panel
// uses towards its nodes. An import that overwrites them leaves the
// destination unreachable on its own address, or impersonating the source.
var hostBoundSettingKeys = []string{
	"webListen", "webDomain", "webPort", "webCertFile", "webKeyFile", "webBasePath",
	"subListen", "subDomain", "subPort", "subCertFile", "subKeyFile", "subURI", "subJsonURI",
	"secret", "panelGuid",
	"networkTrafficMode", "networkTrafficInterface",
	"nodeMtlsCaCertPem", "nodeMtlsCaKeyPem", "nodeMtlsClientCertPem",
	"nodeMtlsClientKeyPem", "nodeMtlsClientCertSha256", "nodeMtlsClientCAPem",
}

// hostBoundSnapshot records this machine's values, and just as importantly
// which keys it had no row for: an absent row means the built-in default is in
// force, and leaving the imported row in place would silently adopt the source
// machine's certificate path or listen address.
type hostBoundSnapshot struct {
	values  map[string]string
	present map[string]struct{}
	taken   bool
}

func captureHostBoundSettings() hostBoundSnapshot {
	db := database.GetDB()
	if db == nil {
		return hostBoundSnapshot{}
	}
	var rows []model.Setting
	if err := db.Model(&model.Setting{}).Where("key IN ?", hostBoundSettingKeys).Find(&rows).Error; err != nil {
		logger.Warningf("Import: could not read this machine's settings, they will come from the uploaded file: %v", err)
		return hostBoundSnapshot{}
	}
	snap := hostBoundSnapshot{
		values:  make(map[string]string, len(rows)),
		present: make(map[string]struct{}, len(rows)),
		taken:   true,
	}
	for _, row := range rows {
		snap.values[row.Key] = row.Value
		snap.present[row.Key] = struct{}{}
	}
	return snap
}

func restoreHostBoundSettings(snap hostBoundSnapshot) {
	restoreHostBoundSettingsOn(database.GetDB(), snap)
}

func restoreHostBoundSettingsOn(db *gorm.DB, snap hostBoundSnapshot) {
	if !snap.taken || db == nil {
		return
	}
	for _, key := range hostBoundSettingKeys {
		if _, had := snap.present[key]; !had {
			// Absent because it is minted on demand, not because a default applied:
			// the imported copy is the only one that exists, so keep it (#6227).
			if lazilyMintedSettingKeys[key] {
				continue
			}
			if err := db.Where("key = ?", key).Delete(&model.Setting{}).Error; err != nil {
				logger.Warningf("Import: could not drop imported setting %q: %v", key, err)
			} else {
				InvalidateSettingKey(key)
			}
			continue
		}
		// saveSetting rather than Assign(struct): GORM drops zero-valued fields from
		// the assignment map, so an empty local value never overwrote the import.
		if err := saveSettingOn(db, key, snap.values[key]); err != nil {
			logger.Warningf("Import: could not restore setting %q for this machine: %v", key, err)
		}
	}
}

// Minted on demand, so a fresh install has no row: dropping the imported copy
// would destroy the only one that exists, CA private key included.
var lazilyMintedSettingKeys = map[string]bool{
	"nodeMtlsCaCertPem":     true,
	"nodeMtlsCaKeyPem":      true,
	"nodeMtlsClientCertPem": true,
	"nodeMtlsClientKeyPem":  true,
	"nodeMtlsClientCAPem":   true,
}

var databaseImportMu sync.Mutex

func (s *ServerService) ImportDB(file multipart.File, keepHostSettings bool) error {
	return s.ImportDBContext(context.Background(), file, keepHostSettings)
}

// ImportDBContext honors cancellation during PostgreSQL archive preparation.
func (s *ServerService) ImportDBContext(ctx context.Context, file multipart.File, keepHostSettings bool) error {
	if !databaseImportMu.TryLock() {
		return ErrDatabaseRestoring
	}
	defer databaseImportMu.Unlock()
	if database.IsPostgres() {
		return s.importPostgresDB(ctx, file, keepHostSettings)
	}
	kind, err := sniffUploadKind(file)
	if err != nil {
		return common.NewErrorf("Error reading uploaded file: %v", err)
	}
	switch kind {
	case importKindSQLiteDB, importKindSQLiteDump:
	case importKindPgDump:
		return common.NewError("This file is a PostgreSQL backup; it can only be restored on a panel running PostgreSQL")
	default:
		return common.NewError("Invalid file: expected a SQLite database (.db) from Back Up or a SQLite migration dump (.dump)")
	}

	livePath, err := database.SQLiteDatabasePath(config.GetDBPath())
	if err != nil {
		return fmt.Errorf("resolve SQLite database path: %w", err)
	}
	tempPath := livePath + ".temp"

	if _, err := os.Stat(tempPath); err == nil {
		if errRemove := os.Remove(tempPath); errRemove != nil {
			return common.NewErrorf("Error removing existing temporary db file: %v", errRemove)
		}
	}
	defer func() {
		if _, err := os.Stat(tempPath); err == nil {
			if rerr := os.Remove(tempPath); rerr != nil {
				logger.Warningf("Warning: failed to remove temp file: %v", rerr)
			}
		}
	}()

	if err := stageSQLiteUpload(file, kind, tempPath); err != nil {
		return err
	}

	if err = database.ValidateSQLiteDB(tempPath); err != nil {
		return common.NewErrorf("Invalid or corrupt db file: %v", err)
	}
	if err = database.PrepareSQLiteForMigration(tempPath); err != nil {
		return common.NewErrorf("This file cannot be imported: %v", err)
	}

	var keptSettings hostBoundSnapshot
	if keepHostSettings {
		keptSettings = captureHostBoundSettings()
	}
	if err = checkSQLiteRestoreListeners(tempPath, keptSettings); err != nil {
		return err
	}

	xrayStopped := false
	defer func() {
		if xrayStopped {
			if errR := s.restartXrayService(XrayOriginDatabaseRestore); errR != nil {
				logger.Warningf("Failed to restart Xray after DB import error: %v", errR)
			}
		}
	}()
	_, releaseRestore, err := beginDatabaseRestore()
	if err != nil {
		return err
	}
	keepMaintenance := false
	defer func() {
		if !keepMaintenance {
			if err := releaseRestore(); err != nil {
				xrayStopped = false
				logger.Warning("release database restore lock:", err)
			}
		}
	}()
	history, err := database.ReadInboundMoveRestoreHistory(database.GetDB())
	if err != nil {
		return err
	}
	if err := history.CheckSQLite(tempPath); err != nil {
		return err
	}
	xrayStopped = true
	if errStop := s.stopXrayService(XrayOriginDatabaseRestore); errStop != nil {
		logger.Warningf("Failed to stop Xray before DB import: %v", errStop)
	}

	if errClose := database.CloseDB(); errClose != nil {
		keepMaintenance, xrayStopped = true, false
		return fmt.Errorf("close database before replacement: %w", errClose)
	}

	// Registered after the xray-restart defer so it runs first (LIFO): every
	// error return below leaves a database file at the configured path, and the
	// restart needs an open pool to build the xray config from it.
	dbReopened := false
	defer func() {
		if dbReopened || keepMaintenance {
			return
		}
		if errReopen := database.InitDB(livePath); errReopen != nil {
			logger.Warningf("Failed to reopen the database after import error: %v", errReopen)
			keepMaintenance, xrayStopped = true, false
		}
	}()

	// Backup the current database for fallback
	fallbackPath := livePath + ".backup"

	// Remove the existing fallback file (if any)
	if _, err := os.Stat(fallbackPath); err == nil {
		if errRemove := os.Remove(fallbackPath); errRemove != nil {
			return common.NewErrorf("Error removing existing fallback db file: %v", errRemove)
		}
	}

	// Move the current database to the fallback location
	if err = os.Rename(livePath, fallbackPath); err != nil {
		return common.NewErrorf("Error backing up current db file: %v", err)
	}

	// Move temp to DB path
	if err = os.Rename(tempPath, livePath); err != nil {
		// Restore from fallback
		if errRename := os.Rename(fallbackPath, livePath); errRename != nil {
			keepMaintenance, xrayStopped = true, false
			return common.NewErrorf("Error moving db file and restoring fallback: %v", errRename)
		}
		return common.NewErrorf("Error moving db file: %v", err)
	}

	// Open & migrate new DB
	if err = database.InitDB(livePath); err != nil {
		// A failed InitDB still holds the imported file open; close before the
		// rename or Windows refuses to replace it.
		if errClose := database.CloseDB(); errClose != nil {
			logger.Warningf("Failed to close the imported DB before restoring fallback: %v", errClose)
		}
		if errRename := os.Rename(fallbackPath, livePath); errRename != nil {
			keepMaintenance, xrayStopped = true, false
			return common.NewErrorf("Error migrating db and restoring fallback: %v", errRename)
		}
		return common.NewErrorf("Error migrating db: %v", err)
	}
	dbReopened = true

	restoreHostBoundSettings(keptSettings)

	if err := s.inboundService.MigrateDB(); err != nil {
		rollbackErr := database.CloseDB()
		if rollbackErr == nil {
			rollbackErr = os.Rename(fallbackPath, livePath)
		}
		if rollbackErr != nil {
			keepMaintenance, xrayStopped = true, false
			return common.NewErrorf("Inbound migration failed: %v; restoring the original database also failed: %v", err, rollbackErr)
		}
		dbReopened = false
		return common.NewErrorf("Inbound migration failed and the original database was restored: %v", err)
	}
	if err := saveSettingOn(database.GetDB(), pgmaintenance.EnabledSettingKey, "false"); err != nil {
		return common.NewErrorf("Imported DB but failed to disable automatic maintenance: %v", err)
	}

	if err := releaseRestore(); err != nil {
		return err
	}
	xrayStopped = false
	if err = s.restartXrayService(XrayOriginDatabaseRestore); err != nil {
		return common.NewErrorf("Imported DB but failed to start Xray: %v; the previous database was kept at %s", err, fallbackPath)
	}

	if _, err := os.Stat(fallbackPath); err == nil {
		if rerr := os.Remove(fallbackPath); rerr != nil {
			logger.Warningf("Warning: failed to remove fallback file: %v", rerr)
		}
	}
	return nil
}

// pgConnEnv turns the configured PostgreSQL DSN into the PG* environment used by
// pg_dump/pg_restore, keeping the password out of the process argument list.
func pgConnEnv(dsn string) (env []string, dbname string, err error) {
	u, err := url.Parse(strings.TrimSpace(dsn))
	if err != nil {
		return nil, "", err
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return nil, "", common.NewErrorf("unsupported DSN scheme %q", u.Scheme)
	}
	dbname = strings.TrimPrefix(u.Path, "/")
	if dbname == "" {
		return nil, "", common.NewError("PostgreSQL DSN is missing a database name")
	}
	host := u.Hostname()
	if host == "" {
		host = "127.0.0.1"
	}
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	env = append(os.Environ(), "PGHOST="+host, "PGPORT="+port, "PGDATABASE="+dbname)
	if user := u.User.Username(); user != "" {
		env = append(env, "PGUSER="+user)
	}
	if pass, ok := u.User.Password(); ok {
		env = append(env, "PGPASSWORD="+pass)
	}
	if sslmode := u.Query().Get("sslmode"); sslmode != "" {
		env = append(env, "PGSSLMODE="+sslmode)
	}
	return env, dbname, nil
}

// pgDumpTimeout bounds one pg_dump run: a server that stops answering would hang the
// download and, through SkipIfStillRunning, silently skip every later scheduled backup.
var pgDumpTimeout = time.Hour

func (s *ServerService) exportPostgresDB() ([]byte, error) {
	bin, err := exec.LookPath("pg_dump")
	if err != nil {
		return nil, common.NewError("pg_dump not found on the server; install the postgresql-client package to back up a PostgreSQL database")
	}
	env, dbname, err := pgConnEnv(config.GetDBDSN())
	if err != nil {
		return nil, common.NewErrorf("invalid PostgreSQL DSN: %v", err)
	}
	var out bytes.Buffer
	err = s.withPostgresBackupProtection(func(hostLock *os.File) error {
		ctx, cancel := context.WithTimeout(context.Background(), pgDumpTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "--format=custom", "--no-owner", "--no-privileges",
			"--exclude-schema="+database.PostgresMaintenanceSchema, "--dbname", dbname)
		cmd.Env = env
		if hostLock != nil {
			cmd.ExtraFiles = []*os.File{hostLock}
		}
		// Stop waiting for the output pipes shortly after pg_dump is killed.
		cmd.WaitDelay = 10 * time.Second
		var stderr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return common.NewErrorf("pg_dump did not finish within %s; check that the PostgreSQL server is responding", pgDumpTimeout)
			}
			return common.NewErrorf("pg_dump failed: %v: %s", err, strings.TrimSpace(stderr.String()))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

var (
	pgUnsupportedDumpVersionPattern = regexp.MustCompile(`unsupported version \((\d+\.\d+)\) in file header`)
	pgToolVersionPattern            = regexp.MustCompile(`\d+(?:\.\d+)+`)
)

var pgArchiveVersionIntroducedIn = map[string]int{
	"1.15": 16,
	"1.16": 17,
}

// checkPgRestoreCanRead probes the dump with pg_restore --list (reads only the
// TOC, no database connection) so an unreadable file fails before Xray is stopped.
func checkPgRestoreCanRead(ctx context.Context, bin, dumpPath string) error {
	cmd := exec.CommandContext(ctx, bin, "--list", dumpPath)
	cmd.Stdout = io.Discard
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if cmd.Run() == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return pgRestoreReadFailureError(strings.TrimSpace(stderr.String()), pgRestoreVersion(ctx, bin))
}

func pgRestoreReadFailureError(probeOutput, localVersion string) error {
	m := pgUnsupportedDumpVersionPattern.FindStringSubmatch(probeOutput)
	if m == nil {
		return common.NewErrorf("pg_restore cannot read this dump file: %s", probeOutput)
	}
	if localVersion == "" {
		localVersion = "unknown"
	}
	if major, known := pgArchiveVersionIntroducedIn[m[1]]; known {
		return common.NewErrorf("This backup was created by pg_dump from PostgreSQL %d or newer, but the server's pg_restore is version %s and cannot read it; run 'x-ui pgclient %d' on the server (or upgrade the postgresql-client package to version %d or newer), then retry the import", major, localVersion, major, major)
	}
	return common.NewErrorf("This backup was created by a newer pg_dump than the server's pg_restore (version %s) can read; upgrade the postgresql-client package and retry the import", localVersion)
}

func pgRestoreVersion(ctx context.Context, bin string) string {
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return ""
	}
	return parsePgToolVersion(string(out))
}

func parsePgToolVersion(versionOutput string) string {
	return pgToolVersionPattern.FindString(versionOutput)
}

func supportsRestrictedPgRestore(version string) bool {
	majorText, minorText, _ := strings.Cut(version, ".")
	major, majorErr := strconv.Atoi(majorText)
	minor, minorErr := strconv.Atoi(minorText)
	if majorErr != nil || minorErr != nil {
		return false
	}
	// Plain-format archive execution needs the corrected psql restricted mode.
	// https://www.postgresql.org/support/security/CVE-2026-18408/
	minimum := map[int]int{14: 24, 15: 19, 16: 15, 17: 11, 18: 6}
	required, known := minimum[major]
	return major > 18 || (known && minor >= required)
}

func checkRestrictedRestoreSQL(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(io.LimitReader(file, 8<<10))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "--") {
			continue
		}
		if strings.HasPrefix(line, `\restrict `) {
			return nil
		}
		break
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read rendered PostgreSQL restore: %w", err)
	}
	return errors.New("pg_restore did not produce a restricted SQL script")
}

// writePgRestoreListPreservingHostExtensions bypasses DROP/CREATE only for
// the two installed, host-owned maintenance extensions.
func writePgRestoreListPreservingHostExtensions(ctx context.Context, bin, dumpPath, listPath string) error {
	cmd := exec.CommandContext(ctx, bin, "--list", dumpPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	list, err := cmd.Output()
	if err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return fmt.Errorf("read PostgreSQL restore list: %w", contextErr)
		}
		return fmt.Errorf("read PostgreSQL restore list: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var installed []restoreExtension
	if err := database.GetDB().WithContext(ctx).Raw(`SELECT e.extname AS name,
		pg_catalog.pg_has_role(e.extowner, 'USAGE') AS owned,
		EXISTS (SELECT 1 FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_proc p ON p.oid = d.objid
			JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
			WHERE d.refclassid = 'pg_catalog.pg_extension'::pg_catalog.regclass AND d.refobjid = e.oid
			  AND d.classid = 'pg_catalog.pg_proc'::pg_catalog.regclass AND d.deptype = 'e'
			  AND ((e.extname = 'pg_repack' AND n.nspname = 'repack' AND p.proname = 'repack_swap'
			        AND p.proargtypes[0] = 'pg_catalog.oid'::pg_catalog.regtype AND p.pronargs = 1)
			    OR (e.extname = 'pgstattuple' AND p.proname = 'pgstattuple_approx'
			        AND p.proargtypes[0] = 'pg_catalog.regclass'::pg_catalog.regtype AND p.pronargs = 1))
		) AS compatible
		FROM pg_catalog.pg_extension e`).Scan(&installed).Error; err != nil {
		return fmt.Errorf("inspect destination extensions: %w", err)
	}
	destination := make(map[string]restoreExtension, len(installed))
	for _, e := range installed {
		destination[e.Name] = e
	}
	filtered, err := filterPgRestoreList(list, destination)
	if err != nil {
		return err
	}
	if err := os.WriteFile(listPath, filtered, 0o600); err != nil {
		return fmt.Errorf("write PostgreSQL restore list: %w", err)
	}
	return nil
}

func extensionRestoreEntry(line string) (name string, definition bool) {
	if strings.HasPrefix(strings.TrimSpace(line), ";") {
		return "", false
	}
	_, entry, ok := strings.Cut(line, ";")
	if !ok {
		return "", false
	}
	fields := strings.Fields(entry)
	if len(fields) < 5 {
		return "", false
	}
	entry = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(entry), fields[0]))
	entry = strings.TrimSpace(strings.TrimPrefix(entry, fields[1]))
	if name, ok := strings.CutPrefix(entry, "EXTENSION - "); ok {
		return strings.TrimSpace(name), true
	}
	if name, ok := strings.CutPrefix(entry, "COMMENT - EXTENSION "); ok {
		return strings.TrimSpace(name), false
	}
	return "", false
}

type restoreExtension struct {
	Name       string
	Owned      bool
	Compatible bool
}

func filterPgRestoreList(list []byte, destination map[string]restoreExtension) ([]byte, error) {
	var out strings.Builder
	lines := strings.Split(strings.ReplaceAll(string(list), "\r\n", "\n"), "\n")
	preserve := make(map[string]bool, 2)
	for _, line := range lines {
		name, definition := extensionRestoreEntry(line)
		if !definition || (name != "pg_repack" && name != "pgstattuple") {
			continue
		}
		extension, installed := destination[name]
		if !installed {
			return nil, fmt.Errorf("restore requires PostgreSQL extension %q on the destination", name)
		}
		if !extension.Owned {
			if !extension.Compatible {
				return nil, fmt.Errorf("restore requires a compatible host-managed PostgreSQL extension %q", name)
			}
			preserve[name] = true
		}
	}
	for _, line := range lines {
		name, _ := extensionRestoreEntry(line)
		if !preserve[name] {
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	return []byte(out.String()), nil
}

const (
	importKindUnknown = iota
	importKindPgDump
	importKindSQLiteDB
	importKindSQLiteDump
)

// sniffImportKind classifies an uploaded restore file by its leading bytes:
// a pg_dump custom archive, a raw SQLite database, or a SQLite SQL text dump.
func sniffImportKind(header []byte) int {
	if bytes.HasPrefix(header, []byte("PGDMP")) {
		return importKindPgDump
	}
	if bytes.HasPrefix(header, []byte("SQLite format 3\x00")) {
		return importKindSQLiteDB
	}
	text := bytes.TrimLeft(bytes.TrimPrefix(header, []byte("\xef\xbb\xbf")), " \t\r\n")
	if bytes.HasPrefix(text, []byte("PRAGMA")) || bytes.HasPrefix(text, []byte("BEGIN TRANSACTION")) {
		return importKindSQLiteDump
	}
	return importKindUnknown
}

func sniffUploadKind(file multipart.File) (int, error) {
	header := make([]byte, 64)
	n, err := file.ReadAt(header, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return importKindUnknown, err
	}
	if _, err := file.Seek(0, 0); err != nil {
		return importKindUnknown, err
	}
	return sniffImportKind(header[:n]), nil
}

var postgresImportMu sync.Mutex

func (s *ServerService) importPostgresDB(ctx context.Context, file multipart.File, keepHostSettings bool) error {
	postgresImportMu.Lock()
	defer postgresImportMu.Unlock()

	kind, err := sniffUploadKind(file)
	if err != nil {
		return common.NewErrorf("Error reading uploaded file: %v", err)
	}
	switch kind {
	case importKindPgDump:
		return s.restorePostgresDump(ctx, file, keepHostSettings)
	case importKindSQLiteDB:
		return s.migrateSQLiteIntoPostgres(file, false, keepHostSettings)
	case importKindSQLiteDump:
		return s.migrateSQLiteIntoPostgres(file, true, keepHostSettings)
	default:
		return common.NewError("Invalid file: expected a PostgreSQL custom-format dump (.dump) from this panel's Back Up, a SQLite database (.db), or a SQLite migration dump")
	}
}

func (s *ServerService) reopenPostgresAfterImport(lease *database.MaintenanceLease, imported bool, keptSettings hostBoundSnapshot) error {
	var migrationErr error
	err := lease.InitDB(config.GetDBPath(), func(db *gorm.DB) error {
		if imported {
			restoreHostBoundSettingsOn(db, keptSettings)
		}
		// Jobs and requests still see the closed pool. Another process may
		// briefly hold locks, so retry only lock acquisition, before any writes.
		deadline := time.Now().Add(10 * time.Second)
		for {
			migrationErr = s.inboundService.MigrateDBOn(db)
			if !errors.Is(migrationErr, errInboundMigrationBusy) || time.Now().After(deadline) {
				break
			}
			select {
			case <-db.Statement.Context.Done():
				return db.Statement.Context.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		if migrationErr != nil {
			return migrationErr
		}
		if imported {
			if err := saveSettingOn(db, pgmaintenance.EnabledSettingKey, "false"); err != nil {
				return err
			}
		}
		return database.ClearPostgresRestorePending(db)
	})
	if migrationErr != nil {
		return fmt.Errorf("database data was imported, but inbound migration failed: %w", migrationErr)
	}
	if err != nil {
		return fmt.Errorf("reopening PostgreSQL after import failed: %w", err)
	}
	return nil
}

func (s *ServerService) restorePostgresDump(ctx context.Context, file multipart.File, keepHostSettings bool) error {
	prepare, cancelPrepare := context.WithTimeout(ctx, time.Hour)
	defer cancelPrepare()
	bin, err := exec.LookPath("pg_restore")
	if err != nil {
		return common.NewError("pg_restore not found on the server; install the postgresql-client package to restore a PostgreSQL database")
	}
	psql, err := exec.LookPath("psql")
	if err != nil {
		return common.NewError("psql not found on the server; install the postgresql-client package to restore a PostgreSQL database")
	}
	env, dbname, err := pgConnEnv(config.GetDBDSN())
	if err != nil {
		return common.NewErrorf("invalid PostgreSQL DSN: %v", err)
	}

	tempFile, err := os.CreateTemp("", "x-ui-pg-restore-*.dump")
	if err != nil {
		return common.NewErrorf("Error creating temporary dump file: %v", err)
	}
	tempPath := tempFile.Name()
	defer os.Remove(tempPath)
	if _, err := io.Copy(tempFile, file); err != nil {
		tempFile.Close()
		return common.NewErrorf("Error saving dump: %v", err)
	}
	if err := tempFile.Close(); err != nil {
		return common.NewErrorf("Error closing temporary dump file: %v", err)
	}

	if err := checkPgRestoreCanRead(prepare, bin, tempPath); err != nil {
		return err
	}
	for _, tool := range []string{bin, psql} {
		if version := pgRestoreVersion(prepare, tool); !supportsRestrictedPgRestore(version) {
			return fmt.Errorf("%s %s does not support safe restricted archive restore; update postgresql-client", filepath.Base(tool), version)
		}
	}

	var keptSettings hostBoundSnapshot
	if keepHostSettings {
		keptSettings = captureHostBoundSettings()
	}
	if err := checkPgDumpRestoreListeners(prepare, bin, tempPath, keptSettings); err != nil {
		return err
	}
	sqlFile, err := os.CreateTemp("", "x-ui-pg-restore-*.sql")
	if err != nil {
		return fmt.Errorf("stage PostgreSQL restore: %w", err)
	}
	defer os.Remove(sqlFile.Name())
	if err := sqlFile.Close(); err != nil {
		return err
	}
	listFile, err := os.CreateTemp("", "x-ui-pg-restore-*.list")
	if err != nil {
		return fmt.Errorf("stage PostgreSQL restore list: %w", err)
	}
	listPath := listFile.Name()
	if err := listFile.Close(); err != nil {
		_ = os.Remove(listPath)
		return err
	}
	defer os.Remove(listPath)
	if err := writePgRestoreListPreservingHostExtensions(prepare, bin, tempPath, listPath); err != nil {
		return err
	}
	// Render completely before opening a transaction. If archive decoding fails,
	// no partly emitted SQL can reach the destination.
	render := exec.CommandContext(prepare, bin, "--clean", "--if-exists", "--no-owner", "--no-privileges",
		"--exclude-schema="+database.PostgresMaintenanceSchema, "--use-list="+listPath, "--file", sqlFile.Name(), tempPath)
	var stderr bytes.Buffer
	render.Stderr = &stderr
	if err := render.Run(); err != nil {
		if contextErr := prepare.Err(); contextErr != nil {
			return fmt.Errorf("render PostgreSQL restore: %w", contextErr)
		}
		return fmt.Errorf("render PostgreSQL restore: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if err := checkRestrictedRestoreSQL(sqlFile.Name()); err != nil {
		return err
	}
	if err := prepare.Err(); err != nil {
		return err
	}

	// Once mutation starts, finish recovery under the database lease even if
	// the HTTP client disconnects.
	xrayStopped := false
	defer func() {
		if xrayStopped {
			if errR := s.restartXrayService(XrayOriginDatabaseRestore); errR != nil {
				logger.Warningf("Failed to restart Xray after DB restore error: %v", errR)
			}
		}
	}()
	lease, releaseRestore, err := beginDatabaseRestore()
	if err != nil {
		return err
	}
	keepMaintenance := false
	defer func() {
		if !keepMaintenance {
			if err := releaseRestore(); err != nil {
				xrayStopped = false
				logger.Warning("release database restore lock:", err)
			}
		}
	}()
	moveHistory, err := database.ReadInboundMoveRestoreHistory(database.GetDB())
	if err != nil {
		return err
	}
	clearHistory, verifyHistory, err := moveHistory.PostgresCommands()
	if err != nil {
		return err
	}
	if err := lease.WithPostgresWork(database.GetDB(), database.MarkPostgresRestorePending); err != nil {
		return fmt.Errorf("persist PostgreSQL restore marker: %w", err)
	}
	xrayStopped = true
	if errStop := s.stopXrayService(XrayOriginDatabaseRestore); errStop != nil {
		logger.Warningf("Failed to stop Xray before DB restore: %v", errStop)
	}

	if errClose := database.CloseDB(); errClose != nil {
		keepMaintenance, xrayStopped = true, false
		return fmt.Errorf("close database before restore: %w", errClose)
	}

	fence, err := lease.PostgresFence()
	if err != nil {
		keepMaintenance, xrayStopped = true, false
		return err
	}
	psqlArgs := []string{
		"--no-psqlrc", "--quiet",
		"--single-transaction", "--set=ON_ERROR_STOP=1", "--dbname", dbname,
		"--command", fence.TransactionFenceSQL(),
	}
	if clearHistory != "" {
		psqlArgs = append(psqlArgs, "--command", clearHistory)
	}
	psqlArgs = append(psqlArgs, "--file", sqlFile.Name())
	if verifyHistory != "" {
		psqlArgs = append(psqlArgs, "--command", verifyHistory)
	}
	cmd := exec.CommandContext(fence.Context, psql, psqlArgs...)
	cmd.Env = env
	stderr.Reset()
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	if err := s.reopenPostgresAfterImport(lease, runErr == nil, keptSettings); err != nil {
		keepMaintenance, xrayStopped = true, false
		return err
	}

	if runErr != nil {
		return common.NewErrorf("PostgreSQL restore failed: %v: %s", runErr, strings.TrimSpace(stderr.String()))
	}
	if err := releaseRestore(); err != nil {
		return err
	}
	xrayStopped = false
	if err := s.restartXrayService(XrayOriginDatabaseRestore); err != nil {
		return common.NewErrorf("Restored DB but failed to start Xray: %v", err)
	}
	return nil
}

func (s *ServerService) migrateSQLiteIntoPostgres(file multipart.File, isSQLDump, keepHostSettings bool) error {
	tempDir, err := os.MkdirTemp("", "x-ui-pg-migrate-*")
	if err != nil {
		return common.NewErrorf("Error creating temporary folder: %v", err)
	}
	defer os.RemoveAll(tempDir)

	uploadPath := filepath.Join(tempDir, "upload.db")
	if isSQLDump {
		uploadPath = filepath.Join(tempDir, "upload.dump")
	}
	if err := saveUploadedFile(file, uploadPath); err != nil {
		return common.NewErrorf("Error saving uploaded file: %v", err)
	}

	dbPath := uploadPath
	if isSQLDump {
		dbPath = filepath.Join(tempDir, "restored.db")
		if err := database.RestoreSQLite(uploadPath, dbPath); err != nil {
			return common.NewErrorf("Error rebuilding a SQLite database from the migration dump: %v", err)
		}
	}
	if err := database.ValidateSQLiteDB(dbPath); err != nil {
		return common.NewErrorf("Invalid or corrupt db file: %v", err)
	}
	if err := database.PrepareSQLiteForMigration(dbPath); err != nil {
		return common.NewErrorf("This file cannot be imported: %v", err)
	}

	var keptSettings hostBoundSnapshot
	if keepHostSettings {
		keptSettings = captureHostBoundSettings()
	}
	if err := checkSQLiteRestoreListeners(dbPath, keptSettings); err != nil {
		return err
	}

	xrayStopped := false
	defer func() {
		if xrayStopped {
			if errR := s.restartXrayService(XrayOriginDatabaseRestore); errR != nil {
				logger.Warningf("Failed to restart Xray after DB restore error: %v", errR)
			}
		}
	}()
	lease, releaseRestore, err := beginDatabaseRestore()
	if err != nil {
		return err
	}
	keepMaintenance := false
	defer func() {
		if !keepMaintenance {
			if err := releaseRestore(); err != nil {
				xrayStopped = false
				logger.Warning("release database restore lock:", err)
			}
		}
	}()
	history, err := database.ReadInboundMoveRestoreHistory(database.GetDB())
	if err != nil {
		return err
	}
	if err := history.CheckSQLite(dbPath); err != nil {
		return err
	}
	if err := lease.WithPostgresWork(database.GetDB(), database.MarkPostgresRestorePending); err != nil {
		return fmt.Errorf("persist PostgreSQL restore marker: %w", err)
	}
	xrayStopped = true
	if errStop := s.stopXrayService(XrayOriginDatabaseRestore); errStop != nil {
		logger.Warningf("Failed to stop Xray before DB restore: %v", errStop)
	}

	if errClose := database.CloseDB(); errClose != nil {
		keepMaintenance, xrayStopped = true, false
		return fmt.Errorf("close database before restore: %w", errClose)
	}

	migrateErr := lease.RestoreSQLiteData(dbPath, config.GetDBDSN())

	if err := s.reopenPostgresAfterImport(lease, migrateErr == nil, keptSettings); err != nil {
		keepMaintenance, xrayStopped = true, false
		return err
	}
	if migrateErr != nil {
		return common.NewErrorf("Importing the SQLite data into PostgreSQL failed: %v; the import runs in a single transaction, so the database was left unchanged", migrateErr)
	}
	if err := releaseRestore(); err != nil {
		return err
	}
	xrayStopped = false
	if err := s.restartXrayService(XrayOriginDatabaseRestore); err != nil {
		return common.NewErrorf("Restored DB but failed to start Xray: %v", err)
	}
	return nil
}

func saveUploadedFile(file multipart.File, dstPath string) error {
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, file); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}

func stageSQLiteUpload(file multipart.File, kind int, tempPath string) error {
	if kind == importKindSQLiteDump {
		dumpPath := tempPath + ".dump"
		defer os.Remove(dumpPath)
		if err := saveUploadedFile(file, dumpPath); err != nil {
			return common.NewErrorf("Error saving migration dump: %v", err)
		}
		if err := database.RestoreSQLite(dumpPath, tempPath); err != nil {
			return common.NewErrorf("Error rebuilding a SQLite database from the migration dump: %v", err)
		}
		return nil
	}
	if err := saveUploadedFile(file, tempPath); err != nil {
		return common.NewErrorf("Error saving db: %v", err)
	}
	return nil
}

// IsValidGeofileName validates that the filename is safe for geofile operations.
// It checks for path traversal attempts and ensures the filename contains only safe characters.
func (s *ServerService) IsValidGeofileName(filename string) bool {
	if filename == "" {
		return false
	}

	// Check for path traversal attempts
	if strings.Contains(filename, "..") {
		return false
	}

	// Check for path separators (both forward and backward slash)
	if strings.ContainsAny(filename, `/\`) {
		return false
	}

	// Check for absolute path indicators
	if filepath.IsAbs(filename) {
		return false
	}

	// Additional security: only allow alphanumeric, dots, underscores, and hyphens
	// This is stricter than the general filename regex
	validGeofilePattern := `^[a-zA-Z0-9._-]+\.dat$`
	matched, _ := regexp.MatchString(validGeofilePattern, filename)
	return matched
}

// Repo is the upstream release base and Asset the name it publishes under; all
// three publish "geoip.dat", so only FileName tells the local copies apart.
type geofileEntry struct {
	Repo     string
	Asset    string
	FileName string
}

var geofileAllowlist = map[string]geofileEntry{
	"geoip.dat":      {"https://github.com/Loyalsoldier/v2ray-rules-dat", "geoip.dat", "geoip.dat"},
	"geosite.dat":    {"https://github.com/Loyalsoldier/v2ray-rules-dat", "geosite.dat", "geosite.dat"},
	"geoip_IR.dat":   {"https://github.com/FDeghy/Iran-v2ray-rules", "geoip.dat", "geoip_IR.dat"},
	"geosite_IR.dat": {"https://github.com/FDeghy/Iran-v2ray-rules", "geosite.dat", "geosite_IR.dat"},
	"geoip_RU.dat":   {"https://github.com/runetfreedom/russia-v2ray-rules-dat", "geoip.dat", "geoip_RU.dat"},
	"geosite_RU.dat": {"https://github.com/runetfreedom/russia-v2ray-rules-dat", "geosite.dat", "geosite_RU.dat"},
}

// GeodataSource identifies a file Xray downloads through its geodata configuration.
type GeodataSource struct {
	URL  string `json:"url"`
	File string `json:"file"`
}

// StandardGeodataSources derives the panel presets from the geofile update allowlist.
func StandardGeodataSources() []GeodataSource {
	sources := make([]GeodataSource, 0, len(geofileAllowlist))
	for _, entry := range geofileAllowlist {
		sources = append(sources, GeodataSource{URL: entry.latestURL(), File: entry.FileName})
	}
	slices.SortFunc(sources, func(a, b GeodataSource) int { return strings.Compare(a.File, b.File) })
	return sources
}

func (entry geofileEntry) latestURL() string {
	return entry.Repo + "/releases/latest/download/" + entry.Asset
}

func (entry geofileEntry) taggedURL(tag string) string {
	return entry.Repo + "/releases/download/" + tag + "/" + entry.Asset
}

// branchURL is the copy every upstream pushes to its release branch once a release has
// uploaded, so it still serves the last good file when the newest release has none.
func (entry geofileEntry) branchURL() string {
	raw := strings.Replace(entry.Repo, "https://github.com/", "https://raw.githubusercontent.com/", 1)
	return raw + "/release/" + entry.Asset
}

// stagedGeofile is a verified download waiting to be moved into the asset folder.
type stagedGeofile struct {
	destPath  string
	stagePath string
}

// restartXrayAfterGeofileUpdate is a seam: tests assert that an update which
// installed nothing also restarted nothing.
var restartXrayAfterGeofileUpdate = func(s *ServerService) error {
	return s.restartXrayService(XrayOriginGeodataUpdate)
}

func (s *ServerService) UpdateGeofile(fileName string) error {
	// Strict allowlist check to avoid writing uncontrolled files
	if fileName != "" {
		if _, ok := geofileAllowlist[fileName]; !ok {
			return common.NewErrorf("Invalid geofile name: %q not in allowlist", fileName)
		}
	}

	wanted := geofileAllowlist
	if fileName != "" {
		wanted = map[string]geofileEntry{fileName: geofileAllowlist[fileName]}
	}

	installed, errorMessages := s.installGeofiles(wanted)

	// Nothing changed, so there is no reason to restart the core and drop every
	// client connection.
	if installed > 0 {
		if err := restartXrayAfterGeofileUpdate(s); err != nil {
			errorMessages = append(errorMessages, fmt.Sprintf("Updated Geofiles but Failed to start Xray: %v", err))
		}
	}

	if len(errorMessages) > 0 {
		return common.NewErrorf("%s", strings.Join(errorMessages, "\r\n"))
	}

	return nil
}

// geofileMetadataTimeout bounds small geofile tag and checksum HTTP calls.
var geofileMetadataTimeout = 30 * time.Second

// geofileReadIdleTimeout cancels a geofile download if no bytes arrive in this
// window, while allowing slow links making steady progress to finish.
var geofileReadIdleTimeout = 60 * time.Second

// maxGeofileBytes caps any single downloaded geo database so a misbehaving or
// compromised upstream cannot exhaust disk space.
var maxGeofileBytes int64 = 128 << 20

type idleTimeoutReader struct {
	r        io.Reader
	timer    *time.Timer
	timeout  time.Duration
	timedOut *atomic.Bool
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.timer.Reset(r.timeout)
	}
	if err != nil && !errors.Is(err, io.EOF) && r.timedOut.Load() {
		return n, fmt.Errorf("read stalled for %v: %w", r.timeout, context.DeadlineExceeded)
	}
	return n, err
}

// installGeofiles downloads the wanted databases into the asset folder and reports how
// many it installed, with one message per upstream that failed.
func (s *ServerService) installGeofiles(wanted map[string]geofileEntry) (int, []string) {
	// Atomic per upstream, not across all six: one release's databases belong
	// together, but a failing repo must not discard another repo's good files.
	byRepo := make(map[string][]geofileEntry, len(wanted))
	for _, entry := range wanted {
		byRepo[entry.Repo] = append(byRepo[entry.Repo], entry)
	}
	repos := slices.Sorted(maps.Keys(byRepo))

	binFolder := config.GetBinFolderPath()
	stageDir, err := os.MkdirTemp(binFolder, "geofile-")
	if err != nil {
		return 0, []string{fmt.Sprintf("Failed to create staging folder for Geofiles: %v", err)}
	}
	defer os.RemoveAll(stageDir)

	ctx := context.Background()
	client := s.settingService.NewProxiedHTTPClient(0)
	if client.Transport == nil {
		if transport, ok := http.DefaultTransport.(*http.Transport); ok {
			client.Transport = transport.Clone()
		}
	}
	if client.Transport != nil {
		defer client.CloseIdleConnections()
	}

	var errorMessages []string
	installed := 0
	for _, repo := range repos {
		entries := byRepo[repo]
		slices.SortFunc(entries, func(a, b geofileEntry) int { return strings.Compare(a.FileName, b.FileName) })

		staged, err := s.stageGeofileRelease(ctx, client, entries, binFolder, stageDir)
		if err != nil {
			errorMessages = append(errorMessages, err.Error())
			continue
		}
		for _, file := range staged {
			if err := os.Rename(file.stagePath, file.destPath); err != nil {
				errorMessages = append(errorMessages, fmt.Sprintf("Failed to install Geofile %s: %v", file.destPath, err))
				continue
			}
			installed++
		}
	}
	return installed, errorMessages
}

// stageGeofileRelease downloads one upstream's databases and verifies each against a
// digest from the same source, staging all of them or none.
func (s *ServerService) stageGeofileRelease(ctx context.Context, client *http.Client, entries []geofileEntry, binFolder, stageDir string) ([]stagedGeofile, error) {
	staged, err := s.stageGeofilesFromRelease(ctx, client, entries, binFolder, stageDir)
	if err == nil {
		return staged, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// A release can be published and then fail to upload, leaving `latest` empty.
	staged, branchErr := s.stageGeofiles(ctx, client, entries, binFolder, stageDir, geofileEntry.branchURL)
	if branchErr != nil {
		return nil, fmt.Errorf("%w; the release branch failed as well: %w", err, branchErr)
	}
	logger.Warningf("Geofile release of %s is unusable, used its release branch instead: %v", entries[0].Repo, err)
	return staged, nil
}

func (s *ServerService) stageGeofilesFromRelease(ctx context.Context, client *http.Client, entries []geofileEntry, binFolder, stageDir string) ([]stagedGeofile, error) {
	// Resolve "latest" once. These upstreams publish several times a day, and a
	// release landing mid-batch would check one release's digest against another's bytes.
	tag, err := resolveGeofileTag(ctx, client, entries[0].latestURL())
	if err != nil {
		return nil, fmt.Errorf("Error resolving Geofile release from %s: %w", entries[0].Repo, err)
	}
	return s.stageGeofiles(ctx, client, entries, binFolder, stageDir, func(entry geofileEntry) string {
		return entry.taggedURL(tag)
	})
}

func (s *ServerService) stageGeofiles(ctx context.Context, client *http.Client, entries []geofileEntry, binFolder, stageDir string, assetURL func(geofileEntry) string) ([]stagedGeofile, error) {
	var staged []stagedGeofile
	for _, entry := range entries {
		destPath := filepath.Join(binFolder, entry.FileName)
		stagePath := filepath.Join(stageDir, entry.FileName)
		changed, err := s.stageGeofile(ctx, client, entry, assetURL(entry), destPath, stagePath)
		if err != nil {
			return nil, fmt.Errorf("Error downloading Geofile '%s': %w", entry.FileName, err)
		}
		if changed {
			staged = append(staged, stagedGeofile{destPath: destPath, stagePath: stagePath})
		}
	}
	return staged, nil
}

// resolveGeofileTag reads the immutable release tag a `latest` download
// redirects to, so the asset and its digest cannot come from two releases.
func resolveGeofileTag(ctx context.Context, client *http.Client, latestURL string) (string, error) {
	reqCtx := ctx
	if timeout := geofileMetadataTimeout; timeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, latestURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := pinned.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	location := resp.Header.Get("Location")
	if location == "" {
		return "", common.NewErrorf("expected a redirect to a tagged release, got HTTP %d", resp.StatusCode)
	}
	return geofileTagFromLocation(location)
}

// geofileTagFromLocation pulls <tag> out of a .../releases/download/<tag>/<asset>
// redirect target.
func geofileTagFromLocation(location string) (string, error) {
	const marker = "/releases/download/"
	_, after, ok := strings.Cut(location, marker)
	if !ok {
		return "", common.NewErrorf("unexpected release redirect %q", location)
	}
	tag, _, found := strings.Cut(after, "/")
	if !found || tag == "" {
		return "", common.NewErrorf("unexpected release redirect %q", location)
	}
	return tag, nil
}

// stageGeofile downloads one database into stagePath and checks it against the
// SHA-256 its upstream publishes. It reports false on 304, staging nothing.
func (s *ServerService) stageGeofile(ctx context.Context, client *http.Client, entry geofileEntry, assetURL, destPath, stagePath string) (bool, error) {
	idleTimeout := geofileReadIdleTimeout
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	var idleTimedOut atomic.Bool
	var timer *time.Timer
	if idleTimeout > 0 {
		timer = time.AfterFunc(idleTimeout, func() {
			idleTimedOut.Store(true)
			cancelReq()
		})
		defer timer.Stop()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, assetURL, nil)
	if err != nil {
		return false, common.NewErrorf("Failed to create HTTP request for %s: %v", assetURL, err)
	}

	if fileInfo, err := os.Stat(destPath); err == nil {
		if localFileModTime := fileInfo.ModTime(); !localFileModTime.IsZero() {
			req.Header.Set("If-Modified-Since", localFileModTime.UTC().Format(http.TimeFormat))
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		if idleTimedOut.Load() {
			return false, fmt.Errorf("Failed to download Geofile from %s: stalled for %v: %w", assetURL, idleTimeout, context.DeadlineExceeded)
		}
		return false, fmt.Errorf("Failed to download Geofile from %s: %w", assetURL, err)
	}
	defer resp.Body.Close()
	if timer != nil {
		timer.Reset(idleTimeout)
	}

	// Parse Last-Modified header from server
	var serverModTime time.Time
	if serverModTimeStr := resp.Header.Get("Last-Modified"); serverModTimeStr != "" {
		parsedTime, err := time.Parse(http.TimeFormat, serverModTimeStr)
		if err != nil {
			logger.Warningf("Failed to parse Last-Modified header for %s: %v", assetURL, err)
		} else {
			serverModTime = parsedTime
		}
	}

	// The conditional GET above reads this back, so it must survive the rename.
	setModTime := func(target string) {
		if !serverModTime.IsZero() {
			if err := os.Chtimes(target, serverModTime, serverModTime); err != nil {
				logger.Warningf("Failed to update modification time for %s: %v", target, err)
			}
		}
	}

	// Handle 304 Not Modified
	if resp.StatusCode == http.StatusNotModified {
		setModTime(destPath)
		return false, nil
	}

	if resp.StatusCode != http.StatusOK {
		return false, common.NewErrorf("Failed to download Geofile from %s: received status code %d", assetURL, resp.StatusCode)
	}

	limit := maxGeofileBytes
	if resp.ContentLength > limit {
		return false, common.NewErrorf("Geofile %s exceeds maximum allowed size of %d bytes", entry.FileName, limit)
	}

	file, err := os.Create(stagePath)
	if err != nil {
		return false, common.NewErrorf("Failed to create Geofile %s: %v", stagePath, err)
	}
	var body io.Reader = resp.Body
	if timer != nil {
		body = &idleTimeoutReader{
			r:        resp.Body,
			timer:    timer,
			timeout:  idleTimeout,
			timedOut: &idleTimedOut,
		}
	}
	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(file, hasher), io.LimitReader(body, limit+1))
	if timer != nil {
		timer.Stop()
	}
	if err != nil {
		file.Close()
		_ = os.Remove(stagePath)
		return false, fmt.Errorf("Failed to save Geofile %s: %w", stagePath, err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(stagePath)
		return false, common.NewErrorf("Failed to save Geofile %s: %v", stagePath, err)
	}
	if written > limit {
		_ = os.Remove(stagePath)
		return false, common.NewErrorf("Geofile %s exceeds maximum allowed size of %d bytes", entry.FileName, limit)
	}

	// TLS protects the transport, not the artifact. Xray parses these databases
	// when it builds its routing matchers, so a bad one takes the core down.
	want, err := s.fetchGeofileDigest(ctx, client, assetURL+".sha256sum", entry.Asset)
	if err != nil {
		return false, err
	}
	if got := hex.EncodeToString(hasher.Sum(nil)); !strings.EqualFold(got, want) {
		return false, common.NewErrorf("does not match the published SHA-256 checksum, so the download is corrupted or has been tampered with (expected %s, got %s)", want, got)
	}

	setModTime(stagePath)
	return true, nil
}

// fetchGeofileDigest downloads the .sha256sum sidecar published beside a geo
// database and returns the digest it lists for assetName.
func (s *ServerService) fetchGeofileDigest(ctx context.Context, client *http.Client, sumsURL, assetName string) (string, error) {
	reqCtx := ctx
	if timeout := geofileMetadataTimeout; timeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodGet, sumsURL, nil)
	if reqErr != nil {
		return "", fmt.Errorf("download geofile checksum: %w", reqErr)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download geofile checksum: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download geofile checksum: unexpected HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxXrayDigestBytes))
	if err != nil {
		return "", fmt.Errorf("download geofile checksum: %w", err)
	}
	return parseGeofileDigest(raw, assetName)
}

// parseGeofileDigest returns the SHA-256 hex a sidecar lists for assetName,
// matching on base name since upstreams record "geoip.dat" or "release/geoip.dat".
func parseGeofileDigest(sums []byte, assetName string) (string, error) {
	for line := range strings.SplitSeq(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		// A leading "*" is sha256sum's own binary-mode marker, not part of the name.
		if path.Base(strings.TrimPrefix(fields[1], "*")) != assetName {
			continue
		}
		digest := strings.ToLower(fields[0])
		if _, err := hex.DecodeString(digest); err != nil || len(digest) != sha256.Size*2 {
			return "", fmt.Errorf("geofile checksum: malformed SHA-256 entry for %s", assetName)
		}
		return digest, nil
	}
	return "", fmt.Errorf("geofile checksum: no SHA-256 entry for %s", assetName)
}

// parseXrayKeyPairOutput reads the two-line "Label: value" output that xray's
// key-generation subcommands (x25519, mldsa65, mlkem768) print and returns the
// two values. Short or label-less output yields an error instead of panicking
// on an out-of-range slice index, so a future xray version that changes the
// format degrades to a 500 with a message rather than a crash.
func parseXrayKeyPairOutput(output string) (string, string, error) {
	lines := strings.Split(output, "\n")
	if len(lines) < 2 {
		return "", "", common.NewError("unexpected key generator output")
	}
	first := strings.Split(lines[0], ":")
	second := strings.Split(lines[1], ":")
	if len(first) < 2 || len(second) < 2 {
		return "", "", common.NewError("unexpected key generator output")
	}
	return strings.TrimSpace(first[1]), strings.TrimSpace(second[1]), nil
}

func (s *ServerService) GetNewX25519Cert() (any, error) {
	// Run the command
	cmd := exec.CommandContext(context.Background(), xray.GetBinaryPath(), "x25519")
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if err != nil {
		return nil, err
	}

	privateKey, publicKey, err := parseXrayKeyPairOutput(out.String())
	if err != nil {
		return nil, err
	}

	keyPair := map[string]any{
		"privateKey": privateKey,
		"publicKey":  publicKey,
	}

	return keyPair, nil
}

func (s *ServerService) GetNewmldsa65() (*MLDSA65Response, error) {
	// Run the command
	cmd := exec.CommandContext(context.Background(), xray.GetBinaryPath(), "mldsa65")
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if err != nil {
		return nil, err
	}

	seed, verify, err := parseXrayKeyPairOutput(out.String())
	if err != nil {
		return nil, err
	}

	keyPair := &MLDSA65Response{
		Seed:   seed,
		Verify: verify,
	}

	return keyPair, nil
}

// GetCertHash parses a certificate (from a file path or inline PEM/DER content)
// and returns the hex-encoded SHA-256 over each certificate's raw DER — the
// value xray-core's pinnedPeerCertSha256 (pcs) expects. Lets the panel fill the
// pinned-cert field from the inbound's own certificate without the user
// computing the hash by hand.
func (s *ServerService) GetCertHash(certFile string, certContent string) ([]string, error) {
	var certBytes []byte
	if path := strings.TrimSpace(certFile); path != "" {
		// Guard against path traversal: only hash certificate files the panel
		// already references in its own configuration (an inbound's TLS
		// certificateFile or the panel's own web cert). The path handed to
		// os.ReadFile comes from that allow-list, never directly from the
		// caller-supplied value.
		known, ok := s.resolveKnownCertFile(path)
		if !ok {
			return nil, common.NewError("certificate file is not referenced by any inbound or panel setting")
		}
		if err := xray.CheckCertFile(known); err != nil {
			return nil, err
		}
		b, err := os.ReadFile(known)
		if err != nil {
			return nil, err
		}
		certBytes = b
	} else if strings.TrimSpace(certContent) != "" {
		certBytes = []byte(certContent)
	} else {
		return nil, common.NewError("no certificate provided")
	}

	var certs []*x509.Certificate
	if bytes.Contains(certBytes, []byte("BEGIN")) {
		rest := certBytes
		for {
			block, remain := pem.Decode(rest)
			if block == nil {
				break
			}
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, common.NewError("unable to decode certificate: ", err)
			}
			certs = append(certs, cert)
			rest = remain
		}
	} else {
		parsed, err := x509.ParseCertificates(certBytes)
		if err != nil {
			return nil, common.NewError("unable to parse certificates: ", err)
		}
		certs = parsed
	}

	if len(certs) == 0 {
		return nil, common.NewError("no certificates found")
	}

	hashes := make([]string, 0, len(certs))
	for _, cert := range certs {
		sum := sha256.Sum256(cert.Raw)
		hashes = append(hashes, hex.EncodeToString(sum[:]))
	}
	return hashes, nil
}

// resolveKnownCertFile checks the caller-supplied certificate path against the
// set of certificate files the panel already references (inbound TLS configs
// plus the panel's own web cert) and, on a match, returns the path taken from
// that configuration — not the caller's value. This both confines reads to
// known certificates and breaks the user-input-to-filesystem taint flow.
func (s *ServerService) resolveKnownCertFile(certFile string) (string, bool) {
	want := filepath.Clean(certFile)
	for _, known := range s.knownCertFiles() {
		if filepath.Clean(known) == want {
			return known, true
		}
	}
	return "", false
}

// knownCertFiles collects every certificate file path the panel legitimately
// references: the certificateFile of each inbound's TLS settings and the
// panel's own web TLS certificate.
func (s *ServerService) knownCertFiles() []string {
	var files []string
	if cert, err := s.settingService.GetCertFile(); err == nil {
		if cert = strings.TrimSpace(cert); cert != "" {
			files = append(files, cert)
		}
	}
	if inbounds, err := s.inboundService.GetAllInbounds(); err == nil {
		for _, inbound := range inbounds {
			// A node row's path names a file on the node's host, not on this one.
			if inbound.NodeID != nil {
				continue
			}
			files = collectCertFiles(inbound.StreamSettings, files)
		}
	}
	return files
}

// collectCertFiles walks a stream-settings JSON document and appends the value
// of every "certificateFile" field it finds (TLS settings may nest them under
// several keys depending on the security type).
func collectCertFiles(streamSettings string, out []string) []string {
	streamSettings = strings.TrimSpace(streamSettings)
	if streamSettings == "" {
		return out
	}
	var parsed any
	if err := json.Unmarshal([]byte(streamSettings), &parsed); err != nil {
		return out
	}
	return walkCertFiles(parsed, out)
}

func walkCertFiles(node any, out []string) []string {
	switch v := node.(type) {
	case map[string]any:
		for key, val := range v {
			if key == "certificateFile" {
				if path, ok := val.(string); ok {
					if path = strings.TrimSpace(path); path != "" {
						out = append(out, path)
					}
				}
			}
			out = walkCertFiles(val, out)
		}
	case []any:
		for _, item := range v {
			out = walkCertFiles(item, out)
		}
	}
	return out
}

// GetRemoteCertHash opens a uTLS (Chrome fingerprint) handshake to a remote
// endpoint and returns the hex-encoded SHA-256 of its leaf certificate — the
// value to put in pinnedPeerCertSha256 (pcs) when pinning a server whose
// certificate file you don't hold (a CDN front, a REALITY dest, an external
// proxy). A native handshake replaces the old `xray tls ping` subprocess so the
// real dial/handshake failure (connection refused, timeout, …) surfaces
// verbatim. `server` may be host or host:port; the port defaults to 443.
// sni, when set, replaces the dial host as the SNI, as an outbound's serverName does.
// allowPrivate lifts the SSRF guard for this one probe (the panel's confirmed opt-in).
func (s *ServerService) GetRemoteCertHash(server, sni string, allowPrivate bool) ([]string, error) {
	server = strings.TrimSpace(server)
	if server == "" {
		return nil, common.NewError("no server provided")
	}

	host, port := server, "443"
	if h, p, err := stdnet.SplitHostPort(server); err == nil {
		host, port = h, p
	}
	serverName := strings.TrimSpace(sni)
	if serverName == "" {
		serverName = host
	}

	ctx, cancel := context.WithTimeout(netsafe.ContextWithAllowPrivate(context.Background(), allowPrivate), 10*time.Second)
	defer cancel()
	tcpConn, err := netsafe.SSRFGuardedDialContext(ctx, "tcp", stdnet.JoinHostPort(host, port))
	if err != nil {
		return nil, fmt.Errorf("failed to dial %s: %w", stdnet.JoinHostPort(host, port), err)
	}
	defer tcpConn.Close()
	_ = tcpConn.SetDeadline(time.Now().Add(15 * time.Second))

	tlsConn := utls.UClient(tcpConn, &utls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: true,
		NextProtos:         []string{"h2", "http/1.1"},
	}, utls.HelloChrome_Auto)
	defer tlsConn.Close()
	if err := tlsConn.Handshake(); err != nil {
		return nil, common.NewErrorf("tls handshake with %s failed: %s", host, err)
	}

	certs := tlsConn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, common.NewError("no certificate returned by ", host)
	}
	// PeerCertificates[0] is always the leaf the connection verifies against —
	// robust for IP-only self-signed certs that carry no DNS SANs.
	sum := sha256.Sum256(certs[0].Raw)
	return []string{hex.EncodeToString(sum[:])}, nil
}

func (s *ServerService) GetNewEchCert(sni string) (any, error) {
	// Run the command
	cmd := exec.CommandContext(context.Background(), xray.GetBinaryPath(), "tls", "ech", "--serverName", sni)
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if err != nil {
		return nil, err
	}

	lines := strings.Split(out.String(), "\n")
	if len(lines) < 4 {
		return nil, common.NewError("invalid ech cert")
	}

	configList := lines[1]
	serverKeys := lines[3]

	return map[string]any{
		"echServerKeys": serverKeys,
		"echConfigList": configList,
	}, nil
}

func (s *ServerService) GetNewVlessEnc() (any, error) {
	cmd := exec.CommandContext(context.Background(), xray.GetBinaryPath(), "vlessenc")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, err
	}

	auths := parseVlessEncAuths(out.String())
	auths = append(auths, deriveVlessEncModes(auths)...)

	return map[string]any{
		"auths": auths,
	}, nil
}

func deriveVlessEncModes(auths []map[string]string) []map[string]string {
	var extra []map[string]string
	for _, a := range auths {
		for _, mode := range []string{"xorpub", "random"} {
			dec := strings.Replace(a["decryption"], ".native.", "."+mode+".", 1)
			enc := strings.Replace(a["encryption"], ".native.", "."+mode+".", 1)
			if dec == a["decryption"] && enc == a["encryption"] {
				continue
			}
			extra = append(extra, map[string]string{
				"id":         a["id"] + "_" + mode,
				"label":      a["label"] + " (" + mode + ")",
				"decryption": dec,
				"encryption": enc,
			})
		}
	}
	return extra
}

func parseVlessEncAuths(output string) []map[string]string {
	lines := strings.Split(output, "\n")
	var auths []map[string]string
	var current map[string]string

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Authentication:") {
			if current != nil {
				auths = append(auths, current)
			}
			label := strings.TrimSpace(strings.TrimPrefix(line, "Authentication:"))
			current = map[string]string{
				"id":    vlessEncAuthID(label),
				"label": label,
			}
		} else if strings.HasPrefix(line, `"decryption"`) || strings.HasPrefix(line, `"encryption"`) {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 && current != nil {
				key := strings.Trim(parts[0], `" `)
				val := strings.TrimSpace(parts[1])
				val = strings.TrimSuffix(val, ",")
				val = strings.Trim(val, `" `)
				current[key] = val
			}
		}
	}

	if current != nil {
		auths = append(auths, current)
	}

	return auths
}

func vlessEncAuthID(label string) string {
	normalized := strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(label))
	switch {
	case strings.Contains(normalized, "mlkem768"):
		return "mlkem768"
	case strings.Contains(normalized, "x25519"):
		return "x25519"
	default:
		return normalized
	}
}

func (s *ServerService) GetNewUUID() (*NewUUIDResponse, error) {
	newUUID, err := uuid.NewRandom()
	if err != nil {
		return nil, fmt.Errorf("failed to generate UUID: %w", err)
	}

	return &NewUUIDResponse{
		UUID: newUUID.String(),
	}, nil
}

func (s *ServerService) GetNewmlkem768() (*MLKEM768Response, error) {
	// Run the command
	cmd := exec.CommandContext(context.Background(), xray.GetBinaryPath(), "mlkem768")
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if err != nil {
		return nil, err
	}

	seed, client, err := parseXrayKeyPairOutput(out.String())
	if err != nil {
		return nil, err
	}

	keyPair := &MLKEM768Response{
		Seed:   seed,
		Client: client,
	}

	return keyPair, nil
}
