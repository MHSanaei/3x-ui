// Package subleak finds subscriptions fetched from more distinct addresses than a limit within
// a sliding window: the request path only records, a periodic check drains what crossed.
package subleak

import (
	"cmp"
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
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

const (
	MinLimit       = 2
	MaxLimit       = 100
	DefaultLimit   = 5
	MinWindowHours = 1
	MaxWindowHours = 168
	DefaultWindow  = 24 * time.Hour

	maxKeys        = 32768
	maxRetainedIPs = 65536
	sampleIPCap    = 5
	warnEvery      = 5 * time.Minute
)

// minRepeat is the shortest time between two reports of the same subscription.
const minRepeat = time.Hour

// Key identifies a subscription without holding its bearer id.
type Key = [sha256.Size]byte

// Labels name the clients of a subscription in an alert; More counts those left out.
type Labels struct {
	Emails     []string
	More       int
	MoreApprox bool
}

// Report is one subscription over the limit, with what the alert shows of it.
type Report struct {
	Label       string
	Labels      Labels
	DistinctIPs int
	// LowerBound says the count stopped at what the detector retains.
	LowerBound bool
	SampleIPs  []string
}

type address struct {
	ip   netip.Addr
	seen time.Time
}

type bucket struct {
	ips        []address
	lastSeen   time.Time
	reportedAt time.Time
	recovered  bool
	queued     bool
	truncated  bool
	labels     Labels
	element    *list.Element
}

// Detector holds the window of every subscription in memory; a restart empties it.
type Detector struct {
	mu          sync.Mutex
	limit       int
	window      time.Duration
	repeat      time.Duration
	capacity    int
	maxIPs      int
	now         func() time.Time
	lastKeyWarn time.Time
	lastIPWarn  time.Time
	totalIPs    int
	labelKey    [sha256.Size]byte
	buckets     map[Key]*bucket
	lru         *list.List
	crossed     []Key
}

// New returns a detector for limit distinct addresses within window.
func New(limit int, window time.Duration) *Detector {
	limit = min(max(limit, MinLimit), MaxLimit)
	if window <= 0 {
		window = DefaultWindow
	}
	d := &Detector{
		limit:    limit,
		window:   window,
		repeat:   max(window, minRepeat),
		capacity: maxKeys,
		maxIPs:   maxRetainedIPs,
		now:      time.Now,
		buckets:  make(map[Key]*bucket),
		lru:      list.New(),
	}
	// crypto/rand.Read terminates on a system RNG failure, so an unkeyed label is never used.
	rand.Read(d.labelKey[:])
	return d
}

// Limit is the number of distinct addresses a subscription may be fetched from.
func (d *Detector) Limit() int { return d.limit }

// WindowHours is the window in whole hours, at least one.
func (d *Detector) WindowHours() int {
	return max(int(d.window/time.Hour), MinWindowHours)
}

// normalizeAddress collapses IPv6 to its /64 and rejects what does not parse.
func normalizeAddress(rawIP string) (netip.Addr, bool) {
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

// label names a subscription in an alert by a keyed digest that changes with every detector,
// so neither the bearer id nor a guessable hash of it leaves the panel.
func (d *Detector) label(key Key) string {
	mac := hmac.New(sha256.New, d.labelKey[:])
	_, _ = mac.Write(key[:])
	return hex.EncodeToString(mac.Sum(nil)[:8])
}

// Observe records one fetch. labels is asked only when the subscription has to be reported,
// and under the detector's lock: it must only read what the caller already holds.
func (d *Detector) Observe(key Key, rawIP string, labels func() Labels) {
	ip, ok := normalizeAddress(rawIP)
	if !ok || key == (Key{}) {
		return
	}
	d.mu.Lock()
	b, warnings := d.recordLocked(key, ip)
	if len(b.ips) > d.limit && !b.queued && d.reportableLocked(b) {
		b.queued = true
		if labels != nil {
			b.labels = labels()
		}
		d.crossed = append(d.crossed, key)
	}
	d.mu.Unlock()
	for _, warning := range warnings {
		logger.Warning(warning)
	}
}

// reportableLocked is the episode rule: once reported, a subscription is reported again only
// after it dropped to the limit and the repeat time passed.
func (d *Detector) reportableLocked(b *bucket) bool {
	return b.reportedAt.IsZero() || (b.recovered && d.now().Sub(b.reportedAt) >= d.repeat)
}

func (d *Detector) recordLocked(key Key, ip netip.Addr) (*bucket, []string) {
	now := d.now()
	d.purgeExpiredLocked(now)
	var warnings []string

	b := d.buckets[key]
	if b == nil {
		if len(d.buckets) >= d.capacity {
			d.evictOldestLocked()
			if d.lastKeyWarn.IsZero() || now.Sub(d.lastKeyWarn) >= warnEvery {
				d.lastKeyWarn = now
				warnings = append(warnings, "sub: sharing detector reached "+strconv.Itoa(d.capacity)+" tracked subscriptions; evicting oldest window state")
			}
		}
		b = &bucket{}
		b.element = d.lru.PushBack(key)
		d.buckets[key] = b
	} else {
		d.lru.MoveToBack(b.element)
	}

	cutoff := now.Add(-d.window)
	before := len(b.ips)
	b.ips = slices.DeleteFunc(b.ips, func(entry address) bool { return entry.seen.Before(cutoff) })
	d.totalIPs -= before - len(b.ips)
	if len(b.ips) == 0 {
		b.ips = nil
		b.truncated = false
	} else if cap(b.ips) > 2*len(b.ips) {
		b.ips = append(make([]address, 0, len(b.ips)), b.ips...)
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
	// One address past the limit is all a report needs, so no bucket retains more.
	retained := d.limit + 1
	entry := address{ip: ip, seen: now}
	switch {
	case match >= 0:
		b.ips[match] = entry
	case len(b.ips) >= retained:
		b.ips[oldest] = entry
		b.truncated = true
	case d.totalIPs >= d.maxIPs:
		b.truncated = true
		if d.lastIPWarn.IsZero() || now.Sub(d.lastIPWarn) >= warnEvery {
			d.lastIPWarn = now
			warnings = append(warnings, "sub: sharing detector retained-address budget "+strconv.Itoa(d.maxIPs)+" reached; new addresses are not tracked until expiry")
		}
	default:
		if len(b.ips) == cap(b.ips) {
			next := make([]address, 0, min(retained, max(1, 2*cap(b.ips))))
			b.ips = append(next, b.ips...)
		}
		b.ips = append(b.ips, entry)
		d.totalIPs++
	}
	b.lastSeen = now
	if len(b.ips) <= d.limit {
		b.recovered = true
	}
	return b, warnings
}

// Drain returns the subscriptions that went over the limit, in the order they crossed it, and
// marks them reported. It stops at the first one take declines: that one and the rest wait.
func (d *Detector) Drain(take func(Report) bool) []Report {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	var reports []Report
	for len(d.crossed) > 0 {
		key := d.crossed[0]
		b := d.buckets[key]
		if b != nil && b.queued && len(b.ips) > d.limit {
			report := Report{
				Label:       d.label(key),
				Labels:      b.labels,
				DistinctIPs: len(b.ips),
				LowerBound:  b.truncated,
				SampleIPs:   recentAddresses(b.ips, sampleIPCap),
			}
			if !take(report) {
				break
			}
			b.reportedAt, b.recovered, b.labels = now, false, Labels{}
			reports = append(reports, report)
		}
		if b != nil {
			b.queued = false
		}
		d.crossed = d.crossed[1:]
	}
	if len(d.crossed) == 0 {
		d.crossed = nil
	}
	return reports
}

func (d *Detector) purgeExpiredLocked(now time.Time) {
	cutoff := now.Add(-d.window)
	for d.lru.Len() > 0 {
		front := d.lru.Front()
		key := front.Value.(Key)
		if !d.buckets[key].lastSeen.Before(cutoff) {
			return
		}
		d.dropLocked(front, key)
	}
}

func (d *Detector) evictOldestLocked() {
	if front := d.lru.Front(); front != nil {
		d.dropLocked(front, front.Value.(Key))
	}
}

func (d *Detector) dropLocked(element *list.Element, key Key) {
	d.lru.Remove(element)
	d.totalIPs -= len(d.buckets[key].ips)
	delete(d.buckets, key)
}

func recentAddresses(ips []address, limit int) []string {
	entries := slices.Clone(ips)
	slices.SortFunc(entries, func(a, b address) int {
		return cmp.Or(b.seen.Compare(a.seen), a.ip.Compare(b.ip))
	})
	out := make([]string, min(limit, len(entries)))
	for i := range out {
		out[i] = entries[i].ip.String()
	}
	return out
}

// active is the detector the subscription server feeds; nil while the alert is off.
var active atomic.Pointer[Detector]

// Use returns the active detector for this rule, starting an empty one when the rule changed.
func Use(limit int, window time.Duration) *Detector {
	limit = min(max(limit, MinLimit), MaxLimit)
	if d := active.Load(); d != nil && d.limit == limit && d.window == window {
		return d
	}
	d := New(limit, window)
	active.Store(d)
	return d
}

// Disable drops the active detector and what it recorded, so nothing from the time the alert
// was off is reported later.
func Disable() { active.Store(nil) }

// Observe records a fetch in the active detector; while the alert is off it does nothing.
func Observe(key Key, rawIP string, labels func() Labels) {
	if d := active.Load(); d != nil {
		d.Observe(key, rawIP, labels)
	}
}
