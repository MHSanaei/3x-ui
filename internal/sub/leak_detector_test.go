package sub

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func leakTestKey(id string) [sha256.Size]byte {
	return sha256.Sum256([]byte(id))
}

func newUnthrottledLeakDetector(limit int, window time.Duration) *subLeakDetector {
	d := newSubLeakDetector(limit, window)
	d.admission = leakTokenBucket{}
	return d
}

func assertLeakAccounting(t *testing.T, d *subLeakDetector) {
	t.Helper()
	total := 0
	for _, b := range d.buckets {
		total += len(b.ips)
	}
	if d.totalIPs != total {
		t.Fatalf("totalIPs = %d, want sum of buckets %d", d.totalIPs, total)
	}
	if d.totalIPs > d.maxIPs {
		t.Fatalf("totalIPs = %d exceeds budget %d", d.totalIPs, d.maxIPs)
	}
}

func TestSubLeakDetectorThresholds(t *testing.T) {
	for _, limit := range []int{2, 5, 100} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
			d := newUnthrottledLeakDetector(limit, 24*time.Hour)
			d.now = func() time.Time { return now }
			key := leakTestKey("sub-threshold")

			for i := 0; i < limit; i++ {
				if _, hit := d.observe(key, fmt.Sprintf("198.51.%d.%d", i/250, i%250+1)); hit {
					t.Fatalf("hit at %d distinct addresses, limit %d", i+1, limit)
				}
			}
			report, hit := d.observe(key, fmt.Sprintf("198.51.%d.%d", limit/250, limit%250+1))
			if !hit || report.distinctIPs != limit+1 {
				t.Fatalf("crossing limit %d: hit=%v report=%+v", limit, hit, report)
			}
			assertLeakAccounting(t, d)
		})
	}
}

func TestSubLeakDetectorRepeatedIPAndIPv6Prefix(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newUnthrottledLeakDetector(2, 24*time.Hour)
	d.now = func() time.Time { return now }

	key := leakTestKey("sub-a")
	for i := 0; i < 10; i++ {
		if _, hit := d.observe(key, "198.51.100.1"); hit {
			t.Fatalf("repeated IP triggered on hit %d", i)
		}
	}
	if _, hit := d.observe(key, "198.51.100.2"); hit {
		t.Fatal("2 distinct IPs triggered with limit 2")
	}
	for _, ip := range []string{
		"2001:db8:abcd:1::1", "2001:db8:abcd:1::2",
		"2001:db8:abcd:1:1234:5678::9", "2001:db8:abcd:1:ffff::1",
	} {
		if _, hit := d.observe(leakTestKey("sub-v6"), ip); hit {
			t.Fatalf("same IPv6 /64 (%s) triggered", ip)
		}
	}
	if _, hit := d.observe(leakTestKey("sub-v6"), "2001:db8:abcd:2::1"); hit {
		t.Fatal("2 distinct /64 prefixes triggered with limit 2")
	}
	report, hit := d.observe(leakTestKey("sub-v6"), "2001:db8:abcd:3::1")
	if !hit || report.distinctIPs != 3 {
		t.Fatalf("third /64: hit=%v report=%+v", hit, report)
	}
}

func TestSubLeakDetectorCooldownAndRecrossing(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newUnthrottledLeakDetector(2, 30*time.Minute)
	d.now = func() time.Time { return now }
	key := leakTestKey("sub-a")

	for _, ip := range []string{"198.51.100.1", "198.51.100.2", "198.51.100.3"} {
		d.observe(key, ip)
	}
	now = now.Add(15 * time.Minute)
	d.observe(key, "198.51.100.3") // keep bucket and lastSent alive
	now = now.Add(16 * time.Minute)
	d.observe(key, "198.51.100.4") // fresh window: 1 live address
	if _, hit := d.observe(key, "198.51.100.5"); hit {
		t.Fatal("2 addresses in fresh window triggered with limit 2")
	}
	if _, hit := d.observe(key, "198.51.100.6"); hit {
		t.Fatal("re-crossing inside cooldown bypassed lastSent cooldown")
	}
	if _, hit := d.observe(key, "198.51.100.4"); hit {
		t.Fatal("known-address fetch fired inside cooldown")
	}
	now = now.Add(30 * time.Minute)
	report, hit := d.observe(key, "198.51.100.4")
	if !hit || report.distinctIPs != 3 {
		t.Fatalf("deferred re-crossing after cooldown: hit=%v report=%+v", hit, report)
	}
}

func TestSubLeakDetectorDefersNewAddressUntilCooldown(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newUnthrottledLeakDetector(2, 24*time.Hour)
	d.now = func() time.Time { return now }
	key := leakTestKey("sub-a")

	d.observe(key, "198.51.100.1")
	d.observe(key, "198.51.100.2")
	if _, hit := d.observe(key, "198.51.100.3"); !hit {
		t.Fatal("crossing limit must alert")
	}
	now = now.Add(subLeakAlertCooldown + time.Minute)
	if _, hit := d.observe(key, "198.51.100.1"); hit {
		t.Fatal("known address without new signal must not re-alert")
	}
	if _, hit := d.observe(key, "198.51.100.4"); !hit {
		t.Fatal("new address after cooldown must alert")
	}
	now = now.Add(10 * time.Minute)
	if _, hit := d.observe(key, "198.51.100.5"); hit {
		t.Fatal("new address inside cooldown was not deferred")
	}
	now = now.Add(subLeakAlertCooldown)
	report, hit := d.observe(key, "198.51.100.1")
	if !hit || report.distinctIPs != 3 || !report.lowerBound {
		t.Fatalf("deferred new address: hit=%v report=%+v", hit, report)
	}
}

func TestSubLeakDetectorWindowExpiryAndAccounting(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newUnthrottledLeakDetector(2, time.Hour)
	d.now = func() time.Time { return now }
	key := leakTestKey("sub-a")

	d.observe(key, "198.51.100.1")
	d.observe(key, "198.51.100.2")
	now = now.Add(2*time.Hour + time.Minute)
	if _, hit := d.observe(key, "198.51.100.3"); hit {
		t.Fatal("expired IPs counted toward the new window")
	}
	if _, hit := d.observe(key, "198.51.100.4"); hit {
		t.Fatal("2 live IPs triggered with limit 2")
	}
	if _, hit := d.observe(key, "198.51.100.5"); !hit {
		t.Fatal("third live IP did not trigger")
	}
	assertLeakAccounting(t, d)
}

func TestSubLeakDetectorBudgetCapacityAndChurnAccounting(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newUnthrottledLeakDetector(2, time.Hour)
	d.now = func() time.Time { return now }
	d.capacity = 2
	d.maxIPs = 4
	k1, k2, k3 := leakTestKey("sub-1"), leakTestKey("sub-2"), leakTestKey("sub-3")

	// Bucket cap is limit+1=3; the fourth address drops the oldest and marks lower bound.
	for i := 1; i <= 4; i++ {
		d.observe(k1, fmt.Sprintf("198.51.100.%d", i))
	}
	assertLeakAccounting(t, d)
	if d.totalIPs != 3 {
		t.Fatalf("bucket cap totalIPs = %d, want 3", d.totalIPs)
	}
	if !d.buckets[k1].truncated {
		t.Fatal("bucket cap did not mark truncated")
	}

	// Global budget skips new addresses and keeps accounting exact.
	d.observe(k2, "203.0.113.1")
	if d.totalIPs != 4 {
		t.Fatalf("totalIPs = %d, want 4 after budget fill", d.totalIPs)
	}
	d.observe(k2, "203.0.113.2")
	d.observe(k2, "203.0.113.3")
	assertLeakAccounting(t, d)
	if d.totalIPs != 4 {
		t.Fatalf("totalIPs = %d, want budget 4 after skipped addresses", d.totalIPs)
	}
	if !d.buckets[k2].truncated {
		t.Fatal("budget skip did not mark bucket lower bound")
	}

	// Expiry releases all retained addresses from evicted buckets.
	now = now.Add(2*time.Hour + time.Minute)
	d.observe(k3, "203.0.113.9")
	if d.totalIPs != 1 || len(d.buckets) != 1 {
		t.Fatalf("expiry accounting: totalIPs=%d buckets=%d, want 1/1", d.totalIPs, len(d.buckets))
	}

	// Key capacity evicts the LRU bucket and its addresses.
	d.capacity = 1
	d.observe(k1, "203.0.113.10")
	d.observe(k2, "203.0.113.11")
	if _, ok := d.buckets[k3]; ok {
		t.Fatal("key capacity did not evict LRU bucket")
	}
	assertLeakAccounting(t, d)
}

func TestSubLeakDetectorBoundsSamplesAndInvalidIP(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newUnthrottledLeakDetector(6, 24*time.Hour)
	d.now = func() time.Time { return now }
	var last subLeakReport
	var hit bool
	for i := 1; i <= 7; i++ {
		last, hit = d.observe(leakTestKey("sub-many"), fmt.Sprintf("198.51.100.%d", i))
	}
	if !hit || len(last.sampleIPs) != subLeakSampleIPCap {
		t.Fatalf("sample cap: hit=%v sample=%v", hit, last.sampleIPs)
	}
	if _, hit := d.observe(leakTestKey("sub-x"), "unknown"); hit {
		t.Fatal("unknown address sentinel was counted")
	}
	if _, hit := d.observe(leakTestKey("sub-x"), "not-an-ip"); hit {
		t.Fatal("invalid address was counted")
	}
}

func TestSubLeakDetectorConcurrentAccess(t *testing.T) {
	d := newSubLeakDetector(5, time.Hour)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				d.observe(leakTestKey(fmt.Sprintf("sub-%d", id%3)), fmt.Sprintf("198.51.100.%d", i))
			}
		}(g)
	}
	wg.Wait()
	assertLeakAccounting(t, d)
}

func TestSubLeakDetectorAdmissionBurstAndCriticalEvent(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newSubLeakDetector(2, time.Hour)
	d.now = func() time.Time { return now }
	hits := 0
	for i := 0; i < 300; i++ {
		key := leakTestKey(fmt.Sprintf("sub-burst-%d", i))
		d.observe(key, "198.51.100.1")
		d.observe(key, "198.51.100.2")
		if _, hit := d.observe(key, "198.51.100.3"); hit {
			hits++
		}
	}
	if hits != subLeakAlertBurst {
		t.Fatalf("admitted hits = %d, want burst %d with frozen clock", hits, subLeakAlertBurst)
	}
	if !d.buckets[leakTestKey("sub-burst-299")].pending {
		t.Fatal("throttled alert must keep pending state")
	}
	now = now.Add(2 * time.Second)
	if _, hit := d.observe(leakTestKey("sub-burst-299"), "198.51.100.3"); !hit {
		t.Fatal("throttled alert did not retry after admission refill")
	}

	bus := eventbus.New(0)
	defer bus.Stop()
	release := make(chan struct{})
	open := sync.OnceFunc(func() { close(release) })
	defer open()
	slowEntered := make(chan struct{}, 1)
	slowReceived := make(chan eventbus.EventType, 256)
	bus.Subscribe("slow-leak", func(e eventbus.Event) {
		if e.Type == eventbus.EventSubLeakDetected {
			select {
			case slowEntered <- struct{}{}:
			default:
			}
			<-release
		}
		slowReceived <- e.Type
	})
	dispatched := make(chan eventbus.EventType, 256)
	bus.Subscribe("fast", func(e eventbus.Event) { dispatched <- e.Type })
	publish := func(kind eventbus.EventType) {
		t.Helper()
		bus.Publish(eventbus.Event{Type: kind})
		select {
		case got := <-dispatched:
			if got != kind {
				t.Fatalf("fast subscriber got %s, want %s", got, kind)
			}
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for fast subscriber")
		}
	}
	publish(eventbus.EventSubLeakDetected)
	select {
	case <-slowEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("slow subscriber did not receive first leak event")
	}
	for i := range 70 {
		now = now.Add(2 * time.Second)
		key := leakTestKey(fmt.Sprintf("queued-leak-%d", i))
		d.observe(key, "198.51.100.1")
		d.observe(key, "198.51.100.2")
		if _, hit := d.observe(key, "198.51.100.3"); !hit {
			t.Fatal("expected an admitted leak alert on each tick")
		}
		publish(eventbus.EventSubLeakDetected)
	}
	publish(eventbus.EventXrayCrash)
	publish(eventbus.EventNodeDown)
	open()
	for _, want := range []eventbus.EventType{
		eventbus.EventSubLeakDetected, eventbus.EventSubLeakDetected, eventbus.EventSubLeakDetected,
		eventbus.EventXrayCrash, eventbus.EventNodeDown,
	} {
		select {
		case got := <-slowReceived:
			if got != want {
				t.Fatalf("slow subscriber got %s, want %s", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("slow subscriber missed %s", want)
		}
	}
}

func TestSUBControllerCheckSubscriptionLeakPublishesOpaqueData(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var events []eventbus.Event
	d := newUnthrottledLeakDetector(2, 12*time.Hour)
	ctrl := &SUBController{
		leakDetector:      d,
		leakPublish:       func(e eventbus.Event) { events = append(events, e) },
		trustedProxyCIDRs: "127.0.0.1/32",
	}
	const subID = "abcde"
	key := subscriptionFetchKey(subID)
	if another := d.fingerprint(subscriptionFetchKey("abcdf")); another == d.fingerprint(key) {
		t.Fatal("distinct subscriptions collided on fingerprint")
	}
	label := d.fingerprint(key)
	if label != d.fingerprint(key) || label == fmt.Sprintf("%x", key[:8]) {
		t.Fatal("external fingerprint is unstable or exposes the internal digest")
	}
	other := newSubLeakDetector(2, 12*time.Hour)
	if label == other.fingerprint(key) {
		t.Fatal("different detector lifetimes used the same fingerprint")
	}
	obs := &subscriptionFetchObservation{
		key: key,
		identities: []service.SubscriptionFetchIdentity{
			{Email: "alice@example.com"},
			{Email: "alice@example.com"},
			{Email: "bob@example.com"},
		},
		omitted: 7,
	}
	for _, clientIP := range []string{"203.0.113.10", "203.0.113.11", "203.0.113.12"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		req := httptest.NewRequest(http.MethodGet, "/sub/"+subID, nil)
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("X-Forwarded-For", clientIP)
		c.Request = req
		c.Params = gin.Params{{Key: "subid", Value: subID}}
		ctrl.checkSubscriptionLeak(c, obs)
	}
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	e := events[0]
	wantFingerprint := d.fingerprint(key)
	if e.Source != wantFingerprint || strings.Contains(e.Source, subID) {
		t.Fatalf("Source = %q, want opaque %q", e.Source, wantFingerprint)
	}
	data := e.Data.(*eventbus.SubLeakData)
	if data.Fingerprint != wantFingerprint || strings.Contains(data.Fingerprint, subID) || utf8.RuneCountInString(data.Fingerprint) != 16 {
		t.Fatalf("Fingerprint = %q, want bounded opaque %q", data.Fingerprint, wantFingerprint)
	}
	if len(data.Emails) != 2 || data.Emails[0] != "alice@example.com" || data.Emails[1] != "bob@example.com" {
		t.Fatalf("Emails = %v", data.Emails)
	}
	if data.MoreEmails != 7 || !data.MoreEmailsApprox {
		t.Fatalf("approximate overflow = %d approx=%v, want 7/true", data.MoreEmails, data.MoreEmailsApprox)
	}
	if data.DistinctIPs != 3 || data.LimitIPs != 2 || data.WindowHours != 12 || len(data.SampleIPs) != 3 {
		t.Fatalf("unexpected event data: %+v", data)
	}
}

func TestUniqueCappedEmailsCleansAndCapsLabels(t *testing.T) {
	long := strings.Repeat("x", 400)
	raw := []string{
		"  alice\n@example.com ", "alice @example.com", "bob", "carol", "dave", "erin", "frank", long, "",
	}
	got, more := uniqueCappedEmails(raw, subLeakEmailCap)
	if len(got) != subLeakEmailCap || more != 2 {
		t.Fatalf("got %d emails more=%d, want %d/2", len(got), more, subLeakEmailCap)
	}
	for _, label := range got {
		if strings.ContainsAny(label, "\r\n\t") || utf8.RuneCountInString(label) > 129 {
			t.Fatalf("label not normalized/bounded: %q", label)
		}
	}
}
