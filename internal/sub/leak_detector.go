package sub

import (
	"container/list"
	"net/netip"
	"sort"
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
	subLeakMaxIPsPerBucket    = 128
	subLeakSampleIPCap        = 5
	subLeakEmailCap           = 5
	subLeakAlertCooldown      = time.Hour
)

type subLeakReport struct {
	distinctIPs int
	sampleIPs   []string
}

// subLeakDetector tracks distinct client IPs per subID in a sliding window to
// spot leaked subscription links without writing to the database.
type subLeakDetector struct {
	mu            sync.Mutex
	limitIPs      int
	window        time.Duration
	capacity      int
	cooldown      time.Duration
	now           func() time.Time
	warnEvictOnce sync.Once

	buckets map[string]*subLeakBucket
	lru     *list.List
}

type subLeakBucket struct {
	ips             map[string]time.Time
	lastSeen        time.Time
	lastSent        time.Time
	alerted         bool
	dirtySinceAlert bool
	element         *list.Element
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
		cooldown: subLeakAlertCooldown,
		now:      time.Now,
		buckets:  make(map[string]*subLeakBucket),
		lru:      list.New(),
	}
}

func (d *subLeakDetector) windowHours() int {
	h := int(d.window / time.Hour)
	if h < subLeakMinWindowHours {
		return subLeakMinWindowHours
	}
	return h
}

// normalizeLeakClientKey collapses IPv6 addresses to their /64 prefix so
// RFC 4941 temporary address rotation on one device counts as one client.
func normalizeLeakClientKey(rawIP string) string {
	trimmed := strings.TrimSpace(rawIP)
	if trimmed == "" {
		return ""
	}
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return trimmed
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

// maskSubID redacts the middle of a subscription secret before sending it to
// external notification channels.
func maskSubID(subID string) string {
	n := len(subID)
	switch {
	case n > 8:
		return subID[:4] + "…" + subID[n-4:]
	case n > 4:
		return subID[:2] + "…" + subID[n-2:]
	case n > 0:
		return "***"
	default:
		return ""
	}
}

func (d *subLeakDetector) observe(subID, rawIP string) (subLeakReport, bool) {
	ip := normalizeLeakClientKey(rawIP)
	if subID == "" || ip == "" {
		return subLeakReport{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.now()
	d.purgeExpiredLocked(now)

	b := d.buckets[subID]
	if b == nil {
		if len(d.buckets) >= d.capacity {
			d.evictOldestLocked()
			d.warnEvictOnce.Do(func() {
				logger.Warningf("sub: leak detector reached %d tracked subscriptions; older entries are being evicted before the configured window expires", d.capacity)
			})
		}
		b = &subLeakBucket{ips: make(map[string]time.Time)}
		b.element = d.lru.PushBack(subID)
		d.buckets[subID] = b
	} else {
		d.lru.MoveToBack(b.element)
	}

	cutoff := now.Add(-d.window)
	for seenIP, ts := range b.ips {
		if ts.Before(cutoff) {
			delete(b.ips, seenIP)
		}
	}
	_, alreadySeen := b.ips[ip]
	if !alreadySeen && len(b.ips) >= subLeakMaxIPsPerBucket {
		dropOldestIP(b.ips)
	}
	b.ips[ip] = now
	b.lastSeen = now
	if !alreadySeen && b.alerted {
		b.dirtySinceAlert = true
	}

	count := len(b.ips)
	if count <= d.limitIPs {
		b.alerted = false
		b.dirtySinceAlert = false
		return subLeakReport{}, false
	}
	if b.alerted && (!b.dirtySinceAlert || now.Sub(b.lastSent) < d.cooldown) {
		return subLeakReport{}, false
	}
	b.alerted = true
	b.dirtySinceAlert = false
	b.lastSent = now
	return subLeakReport{
		distinctIPs: count,
		sampleIPs:   recentSampleIPs(b.ips, subLeakSampleIPCap),
	}, true
}

func (d *subLeakDetector) purgeExpiredLocked(now time.Time) {
	cutoff := now.Add(-d.window)
	for d.lru.Len() > 0 {
		front := d.lru.Front()
		key := front.Value.(string)
		if d.buckets[key].lastSeen.After(cutoff) {
			return
		}
		d.lru.Remove(front)
		delete(d.buckets, key)
	}
}

func (d *subLeakDetector) evictOldestLocked() {
	front := d.lru.Front()
	if front == nil {
		return
	}
	key := front.Value.(string)
	d.lru.Remove(front)
	delete(d.buckets, key)
}

func dropOldestIP(ips map[string]time.Time) {
	var oldestIP string
	var oldestTS time.Time
	first := true
	for ip, ts := range ips {
		if first || ts.Before(oldestTS) {
			oldestIP = ip
			oldestTS = ts
			first = false
		}
	}
	if !first {
		delete(ips, oldestIP)
	}
}

func recentSampleIPs(ips map[string]time.Time, capN int) []string {
	type entry struct {
		ip string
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
		return entries[i].ip < entries[j].ip
	})
	if len(entries) > capN {
		entries = entries[:capN]
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.ip
	}
	return out
}
