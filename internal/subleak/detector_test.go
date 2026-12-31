package subleak

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func testKey(id string) Key { return sha256.Sum256([]byte(id)) }

type clock struct{ at time.Time }

func (c *clock) now() time.Time { return c.at }

func newTestDetector(limit int, window time.Duration) (*Detector, *clock) {
	c := &clock{at: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)}
	d := New(limit, window)
	d.now = c.now
	return d, c
}

func drainAll(d *Detector) []Report {
	return d.Drain(func(Report) bool { return true })
}

func observeAll(d *Detector, key Key, ips ...string) {
	for _, ip := range ips {
		d.Observe(key, ip, nil)
	}
}

func TestReportsACrossingOnceUntilTheSubscriptionRecovers(t *testing.T) {
	d, c := newTestDetector(2, 24*time.Hour)
	key := testKey("shared")

	observeAll(d, key, "203.0.113.1", "203.0.113.2")
	if got := drainAll(d); len(got) != 0 {
		t.Fatalf("at the limit: %d reports, want none", len(got))
	}
	observeAll(d, key, "203.0.113.3")
	first := drainAll(d)
	if len(first) != 1 || first[0].DistinctIPs != 3 || first[0].LowerBound {
		t.Fatalf("crossing = %+v, want one report of exactly 3 addresses", first)
	}

	// Still over the limit a day later, from an address it had never used each hour.
	for round := range 24 {
		c.at = c.at.Add(61 * time.Minute)
		observeAll(d, key, fmt.Sprintf("198.51.100.%d", round+1))
		if got := drainAll(d); len(got) != 0 {
			t.Fatalf("round %d: reported again while it never dropped to the limit: %+v", round, got)
		}
	}

	// Everything expires, so it is back under the limit, and then it crosses again.
	c.at = c.at.Add(25 * time.Hour)
	observeAll(d, key, "192.0.2.1")
	if got := drainAll(d); len(got) != 0 {
		t.Fatalf("back under the limit: %+v, want none", got)
	}
	observeAll(d, key, "192.0.2.2", "192.0.2.3")
	if got := drainAll(d); len(got) != 1 {
		t.Fatalf("second episode: %d reports, want 1", len(got))
	}
}

func TestASecondEpisodeWaitsOutTheRepeatTime(t *testing.T) {
	d, c := newTestDetector(2, time.Hour)
	key := testKey("flapping")
	observeAll(d, key, "203.0.113.1", "203.0.113.2", "203.0.113.3")
	if got := drainAll(d); len(got) != 1 {
		t.Fatalf("first episode: %d reports, want 1", len(got))
	}

	// 40 minutes on, only one address is still fresh; two more make it cross within the hour.
	c.at = c.at.Add(40 * time.Minute)
	observeAll(d, key, "203.0.113.3")
	c.at = c.at.Add(21 * time.Minute)
	observeAll(d, key, "203.0.113.3")
	c.at = c.at.Add(time.Minute)
	observeAll(d, key, "198.51.100.1", "198.51.100.2")
	if got := drainAll(d); len(got) != 1 {
		t.Fatalf("it recovered and crossed again after the repeat time: %d reports, want 1", len(got))
	}

	observeAll(d, key, "198.51.100.9")
	if got := drainAll(d); len(got) != 0 {
		t.Fatalf("no recovery since the last report: %+v, want none", got)
	}
}

func TestCountsAnAddressOnceAndIPv6ByItsPrefix(t *testing.T) {
	d, c := newTestDetector(2, time.Hour)
	key := testKey("one-home")
	observeAll(d, key, "203.0.113.1", "203.0.113.1", "::ffff:203.0.113.1")
	c.at = c.at.Add(time.Minute)
	observeAll(d, key, "2001:db8:1:2::10", "2001:db8:1:2:ffff::20", "not-an-address", "", "unknown")
	if got := drainAll(d); len(got) != 0 {
		t.Fatalf("one IPv4 address and one IPv6 /64 are two addresses: %+v", got)
	}
	c.at = c.at.Add(time.Minute)
	observeAll(d, key, "2001:db8:1:3::10")
	got := drainAll(d)
	if len(got) != 1 || got[0].DistinctIPs != 3 {
		t.Fatalf("a second /64 = %+v, want one report of 3 addresses", got)
	}
	if want := []string{"2001:db8:1:3::", "2001:db8:1:2::", "203.0.113.1"}; !slices.Equal(got[0].SampleIPs, want) {
		t.Fatalf("sample = %v, want the newest first: %v", got[0].SampleIPs, want)
	}
}

func TestDrainNamesClientsOnlyOfWhatCrossedAndTakesAsManyAsAsked(t *testing.T) {
	d, _ := newTestDetector(2, time.Hour)
	asked := 0
	labels := func(email string) func() Labels {
		return func() Labels {
			asked++
			return Labels{Emails: []string{email}, More: 1}
		}
	}
	for i := range 2 {
		d.Observe(testKey("quiet"), fmt.Sprintf("203.0.113.%d", i+1), labels("quiet@x"))
	}
	for _, sub := range []string{"first", "second", "third"} {
		for i := range 3 {
			d.Observe(testKey(sub), fmt.Sprintf("198.51.100.%d", i+1), labels(sub+"@x"))
		}
	}
	if asked != 3 {
		t.Fatalf("client names were asked for %d times, want once per subscription that crossed", asked)
	}

	// The caller takes two; the third waits for the next call instead of being dropped.
	taken := 0
	got := d.Drain(func(Report) bool { taken++; return taken <= 2 })
	if len(got) != 2 || got[0].Labels.Emails[0] != "first@x" || got[1].Labels.Emails[0] != "second@x" || got[0].Labels.More != 1 {
		t.Fatalf("first drain = %+v, want the first two in the order they crossed", got)
	}
	if rest := drainAll(d); len(rest) != 1 || rest[0].Labels.Emails[0] != "third@x" {
		t.Fatalf("second drain = %+v, want the one that was left waiting", rest)
	}
	if again := drainAll(d); len(again) != 0 {
		t.Fatalf("reported twice: %+v", again)
	}

	// Past limit+1 the detector retains no more addresses, so the count is a lower bound.
	wide, _ := newTestDetector(4, time.Hour)
	for i := range 6 {
		wide.Observe(testKey("six"), fmt.Sprintf("192.0.2.%d", i+1), nil)
	}
	sixth := drainAll(wide)
	if len(sixth) != 1 || sixth[0].DistinctIPs != 5 || !sixth[0].LowerBound {
		t.Fatalf("six addresses over a limit of four = %+v, want 5 marked as a lower bound", sixth)
	}
	if got[0].Label == got[1].Label || len(got[0].Label) != 16 {
		t.Fatalf("labels %q and %q, want a distinct 16-digit label per subscription", got[0].Label, got[1].Label)
	}
}

func TestKeepsItsMemoryWithinTheBudget(t *testing.T) {
	d, c := newTestDetector(2, time.Hour)
	d.capacity, d.maxIPs = 4, 6

	for i := range 3 {
		observeAll(d, testKey(fmt.Sprintf("sub-%d", i)), "203.0.113.1", "203.0.113.2")
	}
	if d.totalIPs != 6 {
		t.Fatalf("retained %d addresses, want 6", d.totalIPs)
	}
	// The address budget is spent: a third address for sub-0 is not tracked, so it cannot cross.
	observeAll(d, testKey("sub-0"), "203.0.113.3")
	if got := drainAll(d); len(got) != 0 || d.totalIPs != 6 {
		t.Fatalf("past the budget: %+v with %d addresses retained, want no report and 6", got, d.totalIPs)
	}

	// A fifth subscription evicts the one seen longest ago, with its addresses.
	c.at = c.at.Add(time.Minute)
	observeAll(d, testKey("sub-3"))
	observeAll(d, testKey("sub-1"), "203.0.113.1")
	observeAll(d, testKey("sub-2"), "203.0.113.1")
	observeAll(d, testKey("sub-0"), "203.0.113.1")
	d.Observe(testKey("sub-4"), "203.0.113.9", nil)
	d.Observe(testKey("sub-5"), "203.0.113.9", nil)
	if len(d.buckets) > 4 {
		t.Fatalf("tracking %d subscriptions, want at most 4", len(d.buckets))
	}
	sum := 0
	for _, b := range d.buckets {
		sum += len(b.ips)
	}
	if sum != d.totalIPs {
		t.Fatalf("address count %d disagrees with what the buckets hold, %d", d.totalIPs, sum)
	}

	// A window later nothing is left.
	c.at = c.at.Add(2 * time.Hour)
	observeAll(d, testKey("later"), "203.0.113.1")
	if len(d.buckets) != 1 || d.totalIPs != 1 {
		t.Fatalf("after the window: %d subscriptions and %d addresses, want 1 and 1", len(d.buckets), d.totalIPs)
	}
}

func TestTheActiveDetectorFollowsItsRule(t *testing.T) {
	t.Cleanup(Disable)
	key := testKey("live")
	feed := func() {
		for i := range 3 {
			Observe(key, fmt.Sprintf("203.0.113.%d", i+1), nil)
		}
	}

	Disable()
	feed()
	first := Use(2, time.Hour)
	if got := drainAll(first); len(got) != 0 {
		t.Fatalf("fetches seen while the alert was off were reported: %+v", got)
	}
	feed()
	if same := Use(2, time.Hour); same != first {
		t.Fatal("an unchanged rule started a new detector and lost the window")
	}
	if got := drainAll(first); len(got) != 1 {
		t.Fatalf("with the alert on: %d reports, want 1", len(got))
	}
	if changed := Use(3, time.Hour); changed == first || changed.Limit() != 3 {
		t.Fatal("a changed limit kept counting against the old one")
	}
}

// Fetches arrive on request goroutines while the job drains; the race detector judges this one.
func TestObserveAndDrainShareTheDetector(t *testing.T) {
	d := New(2, time.Hour)
	done := make(chan struct{})
	reported := 0
	go func() {
		defer close(done)
		for range 200 {
			reported += len(drainAll(d))
		}
	}()
	var feeders sync.WaitGroup
	for worker := range 8 {
		feeders.Go(func() {
			for i := range 200 {
				d.Observe(testKey(fmt.Sprintf("sub-%d", i%5)), fmt.Sprintf("203.0.%d.%d", worker, i%7),
					func() Labels { return Labels{Emails: []string{"a@x"}} })
			}
		})
	}
	feeders.Wait()
	<-done
	if reported += len(drainAll(d)); reported != 5 {
		t.Fatalf("five subscriptions crossed the limit once each, %d reports", reported)
	}
}
