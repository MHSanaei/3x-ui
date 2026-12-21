package sub

import (
	"container/list"
	"sort"
	"sync"
	"time"
)

const (
	subLeakDefaultMaxIPs      = 5
	subLeakMinMaxIPs          = 2
	subLeakMaxMaxIPs          = 100
	subLeakDefaultWindowHours = 24
	subLeakMinWindowHours     = 1
	subLeakMaxWindowHours     = 168
	subLeakMaxKeys            = 4096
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
	mu       sync.Mutex
	limitIPs int
	window   time.Duration
	capacity int
	cooldown time.Duration
	now      func() time.Time

	buckets map[string]*subLeakBucket
	lru     *list.List
}

type subLeakBucket struct {
	ips      map[string]time.Time
	lastSeen time.Time
	lastSent time.Time
	element  *list.Element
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

func (d *subLeakDetector) observe(subID, ip string) (subLeakReport, bool) {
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
	if _, exists := b.ips[ip]; !exists && len(b.ips) >= subLeakMaxIPsPerBucket {
		dropOldestIP(b.ips)
	}
	b.ips[ip] = now
	b.lastSeen = now

	count := len(b.ips)
	if count <= d.limitIPs {
		return subLeakReport{}, false
	}
	if !b.lastSent.IsZero() && now.Sub(b.lastSent) < d.cooldown {
		return subLeakReport{}, false
	}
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
	list := make([]entry, 0, len(ips))
	for ip, ts := range ips {
		list = append(list, entry{ip: ip, ts: ts})
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].ts.Equal(list[j].ts) {
			return list[i].ts.After(list[j].ts)
		}
		return list[i].ip < list[j].ip
	})
	if len(list) > capN {
		list = list[:capN]
	}
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = e.ip
	}
	return out
}
