package sub

import (
	"container/list"
	"crypto/sha256"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

const (
	subLeakDefaultMaxIPs      = 5
	subLeakMinMaxIPs          = 2
	subLeakMaxMaxIPs          = 100
	subLeakDefaultWindowHours = 24
	subLeakMinWindowHours     = 1
	subLeakMaxWindowHours     = 168
	subLeakMaxKeys            = 32768
	subLeakMaxRetainedIPs     = 65536
	subLeakSampleIPCap        = 5
	subLeakEmailCap           = 5
	subLeakAlertCooldown      = time.Hour
	subLeakAlertBurst         = 5
	subLeakAlertRefillPerMin  = 30.0
	subLeakWarnEvery          = 5 * time.Minute
)

type subLeakReport struct {
	distinctIPs int
	sampleIPs   []string
	lowerBound  bool
}

// subLeakDetector tracks distinct client addresses per subscription hash in a
// sliding window without touching the database.
type subLeakDetector struct {
	mu          sync.Mutex
	limitIPs    int
	window      time.Duration
	capacity    int
	maxIPs      int
	cooldown    time.Duration
	now         func() time.Time
	lastKeyWarn time.Time
	lastIPWarn  time.Time
	totalIPs    int
	admission   leakTokenBucket
	buckets     map[[sha256.Size]byte]*subLeakBucket
	lru         *list.List
}

type leakTokenBucket struct {
	tokens          float64
	burst           float64
	refillPerSecond float64
	last            time.Time
}

func (b *leakTokenBucket) allow(now time.Time) bool {
	if b.burst <= 0 {
		return true
	}
	if b.last.IsZero() || now.Before(b.last) {
		b.last = now
		if b.tokens == 0 {
			b.tokens = b.burst
		}
	}
	if now.After(b.last) {
		b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.refillPerSecond)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

type subLeakBucket struct {
	ips       map[netip.Addr]time.Time
	lastSeen  time.Time
	lastSent  time.Time
	pending   bool
	truncated bool
	element   *list.Element
}

func newSubLeakDetector(limitIPs int, window time.Duration) *subLeakDetector {
	if limitIPs < subLeakMinMaxIPs {
		limitIPs = subLeakMinMaxIPs
	}
	if limitIPs > subLeakMaxMaxIPs {
		limitIPs = subLeakMaxMaxIPs
	}
	if window <= 0 {
		window = time.Duration(subLeakDefaultWindowHours) * time.Hour
	}
	return &subLeakDetector{
		limitIPs: limitIPs,
		window:   window,
		capacity: subLeakMaxKeys,
		maxIPs:   subLeakMaxRetainedIPs,
		cooldown: subLeakAlertCooldown,
		now:      time.Now,
		admission: leakTokenBucket{
			tokens:          subLeakAlertBurst,
			burst:           subLeakAlertBurst,
			refillPerSecond: subLeakAlertRefillPerMin / 60,
		},
		buckets: make(map[[sha256.Size]byte]*subLeakBucket),
		lru:     list.New(),
	}
}

func (d *subLeakDetector) windowHours() int {
	h := int(d.window / time.Hour)
	if h < subLeakMinWindowHours {
		return subLeakMinWindowHours
	}
	return h
}

// normalizeLeakClientKey collapses IPv6 to /64 and rejects parse failures.
func normalizeLeakClientKey(rawIP string) (netip.Addr, bool) {
	trimmed := strings.TrimSpace(rawIP)
	if trimmed == "" || trimmed == "unknown" {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return netip.Addr{}, false
	}
	addr = addr.Unmap()
	if !addr.IsValid() {
		return netip.Addr{}, false
	}
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().Addr(), true
	}
	return addr, true
}

func subLeakFingerprint(key [sha256.Size]byte) string {
	const hexDigits = "0123456789abcdef"
	out := make([]byte, 16)
	for i := range 8 {
		out[i*2] = hexDigits[key[i]>>4]
		out[i*2+1] = hexDigits[key[i]&0x0f]
	}
	return string(out)
}

func (d *subLeakDetector) observe(key [sha256.Size]byte, rawIP string) (subLeakReport, bool) {
	ip, ok := normalizeLeakClientKey(rawIP)
	if !ok || key == ([sha256.Size]byte{}) {
		return subLeakReport{}, false
	}
	d.mu.Lock()
	report, hit, warnings := d.observeLocked(key, ip)
	d.mu.Unlock()
	for _, warning := range warnings {
		logger.Warning(warning)
	}
	return report, hit
}

func (d *subLeakDetector) observeLocked(key [sha256.Size]byte, ip netip.Addr) (subLeakReport, bool, []string) {
	now := d.now()
	d.purgeExpiredLocked(now)
	var warnings []string

	b := d.buckets[key]
	if b == nil {
		if len(d.buckets) >= d.capacity {
			d.evictOldestBucketLocked()
			if d.lastKeyWarn.IsZero() || now.Sub(d.lastKeyWarn) >= subLeakWarnEvery {
				d.lastKeyWarn = now
				warnings = append(warnings, "sub: leak detector reached "+strconv.Itoa(d.capacity)+" tracked subscriptions; evicting oldest window state")
			}
		}
		b = &subLeakBucket{ips: make(map[netip.Addr]time.Time)}
		b.element = d.lru.PushBack(key)
		d.buckets[key] = b
	} else {
		d.lru.MoveToBack(b.element)
	}

	cutoff := now.Add(-d.window)
	for seenIP, ts := range b.ips {
		if ts.Before(cutoff) {
			delete(b.ips, seenIP)
			d.totalIPs--
		}
	}
	if len(b.ips) == 0 {
		b.truncated = false
	}

	_, alreadySeen := b.ips[ip]
	newIP := !alreadySeen
	if newIP {
		maxBucketIPs := d.limitIPs + 1
		if len(b.ips) >= maxBucketIPs && dropOldestIP(b.ips) {
			d.totalIPs--
			b.truncated = true
		}
		if d.totalIPs >= d.maxIPs {
			b.truncated = true
			if d.lastIPWarn.IsZero() || now.Sub(d.lastIPWarn) >= subLeakWarnEvery {
				d.lastIPWarn = now
				warnings = append(warnings, "sub: leak detector retained-address budget "+strconv.Itoa(d.maxIPs)+" reached; new addresses are not tracked until expiry")
			}
		} else {
			b.ips[ip] = now
			d.totalIPs++
		}
	} else {
		b.ips[ip] = now
	}
	b.lastSeen = now

	count := len(b.ips)
	if count <= d.limitIPs {
		b.pending = false
		return subLeakReport{}, false, warnings
	}
	if newIP {
		b.pending = true
	}
	if !b.pending {
		return subLeakReport{}, false, warnings
	}
	if !b.lastSent.IsZero() && now.Sub(b.lastSent) < d.cooldown {
		return subLeakReport{}, false, warnings
	}
	if !d.admission.allow(now) {
		return subLeakReport{}, false, warnings
	}
	b.pending = false
	b.lastSent = now
	return subLeakReport{
		distinctIPs: count,
		sampleIPs:   recentSampleIPs(b.ips, subLeakSampleIPCap),
		lowerBound:  b.truncated,
	}, true, warnings
}

func (d *subLeakDetector) purgeExpiredLocked(now time.Time) {
	cutoff := now.Add(-d.window)
	for d.lru.Len() > 0 {
		front := d.lru.Front()
		key := front.Value.([sha256.Size]byte)
		if !d.buckets[key].lastSeen.Before(cutoff) {
			return
		}
		d.lru.Remove(front)
		d.totalIPs -= len(d.buckets[key].ips)
		delete(d.buckets, key)
	}
}

func (d *subLeakDetector) evictOldestBucketLocked() {
	front := d.lru.Front()
	if front == nil {
		return
	}
	key := front.Value.([sha256.Size]byte)
	d.lru.Remove(front)
	d.totalIPs -= len(d.buckets[key].ips)
	delete(d.buckets, key)
}

func dropOldestIP(ips map[netip.Addr]time.Time) bool {
	var oldestIP netip.Addr
	var oldestTS time.Time
	found := false
	for ip, ts := range ips {
		if !found || ts.Before(oldestTS) || (ts.Equal(oldestTS) && ip.Less(oldestIP)) {
			oldestIP, oldestTS, found = ip, ts, true
		}
	}
	if found {
		delete(ips, oldestIP)
	}
	return found
}

func recentSampleIPs(ips map[netip.Addr]time.Time, capN int) []string {
	type entry struct {
		ip netip.Addr
		ts time.Time
	}
	entries := make([]entry, 0, len(ips))
	for ip, ts := range ips {
		entries = append(entries, entry{ip: ip, ts: ts})
	}
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].ts.Equal(entries[j].ts) {
			return entries[i].ts.After(entries[j].ts)
		}
		return entries[i].ip.Less(entries[j].ip)
	})
	if len(entries) > capN {
		entries = entries[:capN]
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.ip.String()
	}
	return out
}
