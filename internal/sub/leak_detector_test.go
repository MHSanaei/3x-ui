package sub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestSubLeakDetectorTriggersOnlyPastDistinctIPLimit(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newSubLeakDetector(3, 24*time.Hour)
	d.now = func() time.Time { return now }

	// Same IP repeated must not count as multiple distinct IPs.
	for i := 0; i < 10; i++ {
		if _, hit := d.observe("sub-a", "198.51.100.1"); hit {
			t.Fatalf("repeated IP must not trigger leak alert on hit %d", i)
		}
	}
	if _, hit := d.observe("sub-a", "198.51.100.2"); hit {
		t.Fatal("2 distinct IPs must not trigger when limit is 3")
	}
	if _, hit := d.observe("sub-a", "198.51.100.3"); hit {
		t.Fatal("3 distinct IPs (at limit) must not trigger when limit is 3")
	}

	report, hit := d.observe("sub-a", "198.51.100.4")
	if !hit {
		t.Fatal("4th distinct IP must trigger leak alert when limit is 3")
	}
	if report.distinctIPs != 4 {
		t.Fatalf("expected 4 distinct IPs, got %d", report.distinctIPs)
	}
	if len(report.sampleIPs) != 4 {
		t.Fatalf("expected 4 sample IPs, got %v", report.sampleIPs)
	}
}

func TestSubLeakDetectorCooldownPreventsFloodAndReArms(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newSubLeakDetector(2, 24*time.Hour)
	d.now = func() time.Time { return now }

	d.observe("sub-a", "198.51.100.1")
	d.observe("sub-a", "198.51.100.2")
	if _, hit := d.observe("sub-a", "198.51.100.3"); !hit {
		t.Fatal("crossing limit must alert")
	}

	// Additional new IPs inside cooldown must not spam alerts.
	now = now.Add(10 * time.Minute)
	if _, hit := d.observe("sub-a", "198.51.100.4"); hit {
		t.Fatal("alert inside cooldown must be suppressed")
	}

	// After cooldown expires and a new IP arrives while still over limit, alert fires again.
	now = now.Add(subLeakAlertCooldown)
	report, hit := d.observe("sub-a", "198.51.100.5")
	if !hit {
		t.Fatal("alert must fire again once cooldown expires and count stays over limit")
	}
	if report.distinctIPs != 5 {
		t.Fatalf("expected 5 distinct IPs, got %d", report.distinctIPs)
	}
}

func TestSubLeakDetectorWindowExpiryDropsOldIPs(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newSubLeakDetector(2, 2*time.Hour)
	d.now = func() time.Time { return now }

	d.observe("sub-a", "198.51.100.1")
	d.observe("sub-a", "198.51.100.2")

	// Move past the 2-hour window so previous IPs expire.
	now = now.Add(2*time.Hour + time.Minute)
	if _, hit := d.observe("sub-a", "198.51.100.3"); hit {
		t.Fatal("expired IPs must not count toward the new window")
	}
	if _, hit := d.observe("sub-a", "198.51.100.4"); hit {
		t.Fatal("2 IPs in fresh window must stay under limit 2")
	}
	if _, hit := d.observe("sub-a", "198.51.100.5"); !hit {
		t.Fatal("3rd IP in fresh window must trigger alert")
	}
}

func TestSubLeakDetectorBoundsKeysAndSampleIPs(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newSubLeakDetector(2, 24*time.Hour)
	d.capacity = 2
	d.now = func() time.Time { return now }

	d.observe("sub-1", "198.51.100.1")
	d.observe("sub-2", "198.51.100.1")
	d.observe("sub-3", "198.51.100.1")

	if len(d.buckets) != 2 {
		t.Fatalf("capacity must cap tracked subIDs at 2, got %d", len(d.buckets))
	}
	if _, exists := d.buckets["sub-1"]; exists {
		t.Fatal("LRU eviction must drop oldest sub-1")
	}

	// SampleIPs must stay capped even when many IPs hit one subID.
	d2 := newSubLeakDetector(6, 24*time.Hour)
	d2.now = func() time.Time { return now }
	var last subLeakReport
	var hit bool
	for i := 1; i <= 7; i++ {
		last, hit = d2.observe("sub-many", fmt.Sprintf("198.51.100.%d", i))
	}
	if !hit {
		t.Fatal("7th IP must trigger for limit 6")
	}
	if len(last.sampleIPs) != subLeakSampleIPCap {
		t.Fatalf("sample IPs must be capped at %d, got %d", subLeakSampleIPCap, len(last.sampleIPs))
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
				d.observe(fmt.Sprintf("sub-%d", id%3), fmt.Sprintf("198.51.100.%d", i))
			}
		}(g)
	}
	wg.Wait()
}

func TestSUBControllerCheckSubscriptionLeakPublishesEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var events []eventbus.Event
	ctrl := &SUBController{
		leakDetector:      newSubLeakDetector(2, 12*time.Hour),
		leakPublish:       func(e eventbus.Event) { events = append(events, e) },
		trustedProxyCIDRs: "127.0.0.1/32",
	}
	obs := &subscriptionFetchObservation{
		identities: []service.SubscriptionFetchIdentity{
			{Email: "alice@example.com"},
			{Email: "alice@example.com"},
			{Email: "bob@example.com"},
		},
	}

	for _, clientIP := range []string{"203.0.113.10", "203.0.113.11", "203.0.113.12"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		req := httptest.NewRequest(http.MethodGet, "/sub/leaked-sub", nil)
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("X-Forwarded-For", clientIP)
		c.Request = req
		c.Params = gin.Params{{Key: "subid", Value: "leaked-sub"}}
		ctrl.checkSubscriptionLeak(c, obs)
	}

	if len(events) != 1 {
		t.Fatalf("expected exactly 1 leak event, got %d", len(events))
	}
	if events[0].Type != eventbus.EventSubLeakDetected || events[0].Source != "leaked-sub" {
		t.Fatalf("unexpected event envelope: %+v", events[0])
	}
	data, ok := events[0].Data.(*eventbus.SubLeakData)
	if !ok {
		t.Fatalf("expected *eventbus.SubLeakData, got %T", events[0].Data)
	}
	if data.DistinctIPs != 3 || data.LimitIPs != 2 || data.WindowHours != 12 {
		t.Fatalf("unexpected counts: %+v", data)
	}
	if len(data.Emails) != 2 || data.Emails[0] != "alice@example.com" || data.Emails[1] != "bob@example.com" {
		t.Fatalf("expected deduplicated emails [alice bob], got %v", data.Emails)
	}
}
