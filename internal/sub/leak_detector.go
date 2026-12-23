package sub

import (
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"slices"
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
	labelKey    [sha256.Size]byte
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

type subLeakAddress struct {
	ip   netip.Addr
	seen time.Time
}

type subLeakBucket struct {
	ips       []subLeakAddress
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
	d := &subLeakDetector{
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
	// crypto/rand.Read terminates on a system RNG failure, so an unkeyed label is never used.
	rand.Read(d.labelKey[:])
	return d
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

func (d *subLeakDetector) fingerprint(key [sha256.Size]byte) string {
	mac := hmac.New(sha256.New, d.labelKey[:])
	_, _ = mac.Write(key[:])
	return hex.EncodeToString(mac.Sum(nil)[:8])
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
		b = &subLeakBucket{}
		b.element = d.lru.PushBack(key)
		d.buckets[key] = b
	} else {
		d.lru.MoveToBack(b.element)
	}

	cutoff := now.Add(-d.window)
	before := len(b.ips)
	b.ips = slices.DeleteFunc(b.ips, func(entry subLeakAddress) bool { return entry.seen.Before(cutoff) })
	d.totalIPs -= before - len(b.ips)
	if len(b.ips) == 0 {
		b.ips = nil
		b.truncated = false
	} else if cap(b.ips) > 2*len(b.ips) {
		b.ips = append(make([]subLeakAddress, 0, len(b.ips)), b.ips...)
	}

	match, oldest := -1, 0
	for i, entry := range b.ips {
		if entry.ip == ip {
			match = i
			break
		}
		prior := b.ips[oldest]
		if entry.seen.Before(prior.seen) || entry.seen.Equal(prior.seen) && entry.ip.Less(prior.ip) {
			oldest = i
		}
	}
	maxBucketIPs := d.limitIPs + 1
	newIP := match < 0
	entry := subLeakAddress{ip: ip, seen: now}
	switch {
	case !newIP:
		b.ips[match] = entry
	case len(b.ips) >= maxBucketIPs:
		b.ips[oldest] = entry
		b.truncated = true
	case d.totalIPs >= d.maxIPs:
		b.truncated = true
		if d.lastIPWarn.IsZero() || now.Sub(d.lastIPWarn) >= subLeakWarnEvery {
			d.lastIPWarn = now
			warnings = append(warnings, "sub: leak detector retained-address budget "+strconv.Itoa(d.maxIPs)+" reached; new addresses are not tracked until expiry")
		}
	default:
		if len(b.ips) == cap(b.ips) {
			next := make([]subLeakAddress, 0, min(maxBucketIPs, max(1, 2*cap(b.ips))))
			b.ips = append(next, b.ips...)
		}
		b.ips = append(b.ips, entry)
		d.totalIPs++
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

func recentSampleIPs(ips []subLeakAddress, limit int) []string {
	entries := slices.Clone(ips)
	slices.SortFunc(entries, func(a, b subLeakAddress) int {
		if order := b.seen.Compare(a.seen); order != 0 {
			return order
		}
		return a.ip.Compare(b.ip)
	})
	out := make([]string, min(limit, len(entries)))
	for i := range out {
		out[i] = entries[i].ip.String()
	}
	return out
}
