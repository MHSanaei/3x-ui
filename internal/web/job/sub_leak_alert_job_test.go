package job

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/subleak"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

type subLeakHarness struct {
	t      *testing.T
	job    *SubLeakAlertJob
	events chan eventbus.Event
}

func newSubLeakHarness(t *testing.T) *subLeakHarness {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	bus := eventbus.New(0)
	previous := EventBus
	EventBus = bus
	t.Cleanup(func() {
		EventBus = previous
		bus.Stop()
		subleak.Disable()
	})
	h := &subLeakHarness{t: t, job: NewSubLeakAlertJob(), events: make(chan eventbus.Event, 8)}
	bus.Subscribe("sub-leak-test", func(e eventbus.Event) { h.events <- e })
	return h
}

// rule stores the switch, the limit and whether a notifier listens for the event.
func (h *subLeakHarness) rule(enabled, listening bool, maxIPs int) {
	h.t.Helper()
	settings := service.SettingService{}
	all, err := settings.GetAllSetting()
	if err != nil {
		h.t.Fatal(err)
	}
	all.SubLeakAlertEnable = &enabled
	all.SubLeakAlertMaxIPs, all.SubLeakAlertWindowHours = maxIPs, 1
	all.SmtpEnable = listening
	all.SmtpEnabledEvents = string(eventbus.EventSubLeakDetected)
	if err := settings.UpdateAllSetting(all, service.SecretClears{}); err != nil {
		h.t.Fatal(err)
	}
}

// fetch feeds the detector the way the subscription server does.
func (h *subLeakHarness) fetch(subscription string, addresses int) {
	for i := range addresses {
		subleak.Observe(sha256.Sum256([]byte(subscription)), fmt.Sprintf("203.0.113.%d", i+1), func() subleak.Labels {
			return subleak.Labels{Emails: []string{subscription + "@x"}}
		})
	}
}

// check runs the job once and returns the alert it published, or nil. The sentinel behind it
// proves an absent alert was not merely still on its way.
func (h *subLeakHarness) check() *eventbus.SubLeakData {
	h.t.Helper()
	h.job.Run()
	EventBus.Publish(eventbus.Event{Type: eventbus.EventXrayCrash})
	select {
	case e := <-h.events:
		if e.Type != eventbus.EventSubLeakDetected {
			return nil
		}
		<-h.events
		return e.Data.(*eventbus.SubLeakData)
	case <-time.After(2 * time.Second):
		h.t.Fatal("the event bus delivered nothing")
		return nil
	}
}

func TestSubLeakAlertNamesEverySubscriptionOnceTenPerCheck(t *testing.T) {
	h := newSubLeakHarness(t)
	h.rule(true, true, 2)
	if alert := h.check(); alert != nil {
		t.Fatalf("nothing was fetched yet, got %+v", alert)
	}

	for i := range 12 {
		h.fetch(fmt.Sprintf("sub-%02d", i), 3)
	}
	h.fetch("within-limit", 2)
	alert := h.check()
	if alert == nil {
		t.Fatal("twelve subscriptions crossed the limit and no alert was published")
	}
	if len(alert.Subscriptions) != 10 || alert.LimitIPs != 2 || alert.WindowHours != 1 {
		t.Fatalf("alert lists %d subscriptions, limit %d within %dh; want 10, 2, 1",
			len(alert.Subscriptions), alert.LimitIPs, alert.WindowHours)
	}
	first := alert.Subscriptions[0]
	if first.DistinctIPs != 3 || len(first.SampleIPs) != 3 || len(first.Label) != 16 || len(first.Emails) != 1 || first.Emails[0] != "sub-00@x" {
		t.Fatalf("first entry = %+v, want the first to cross: 3 addresses, its client, an opaque label", first)
	}

	// The two that did not fit are named by the next check, not counted and forgotten.
	h.fetch("sub-00", 3)
	rest := h.check()
	if rest == nil || len(rest.Subscriptions) != 2 || rest.Subscriptions[0].Emails[0] != "sub-10@x" || rest.Subscriptions[1].Emails[0] != "sub-11@x" {
		t.Fatalf("second check = %+v, want the two subscriptions the first one left out", rest)
	}
	if again := h.check(); again != nil {
		t.Fatalf("a subscription was reported twice: %+v", again)
	}
}

// One alert has to fit a single Telegram message, which is refused past 4096 characters.
func TestSubLeakAlertStopsListingBeforeAMessageGetsTooLong(t *testing.T) {
	h := newSubLeakHarness(t)
	h.rule(true, true, 2)
	h.job.Run()
	long := strings.Repeat("x", 120) + "@example.test"
	for i := range 6 {
		for address := range 3 {
			subleak.Observe(sha256.Sum256([]byte{byte(i)}), fmt.Sprintf("203.0.113.%d", address+1), func() subleak.Labels {
				return subleak.Labels{Emails: []string{"a" + long, "b" + long, "c" + long, "d" + long, "e" + long}}
			})
		}
	}
	listed := 0
	for range 6 {
		alert := h.check()
		if alert == nil {
			break
		}
		runes := 0
		for _, sub := range alert.Subscriptions {
			runes += utf8.RuneCountInString(sub.Clients()) + utf8.RuneCountInString(sub.Addresses())
		}
		if len(alert.Subscriptions) == 0 || runes > subLeakAlertRunes {
			t.Fatalf("an alert carries %d subscriptions and %d runes of client text, want at least one and at most %d", len(alert.Subscriptions), runes, subLeakAlertRunes)
		}
		listed += len(alert.Subscriptions)
	}
	if listed != 6 {
		t.Fatalf("%d of 6 subscriptions were named across the checks", listed)
	}
}

func TestSubLeakAlertRecordsNothingWhileNobodyWantsIt(t *testing.T) {
	for _, tc := range []struct {
		name               string
		enabled, listening bool
	}{
		{"the switch is off", false, true},
		{"no notifier selected the event", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSubLeakHarness(t)
			h.rule(tc.enabled, tc.listening, 2)
			h.job.Run()
			h.fetch("shared", 3)
			if alert := h.check(); alert != nil {
				t.Fatalf("published %+v", alert)
			}

			// Turned on afterwards, what was fetched before is not held against the subscription.
			h.rule(true, true, 2)
			if alert := h.check(); alert != nil {
				t.Fatalf("fetches from before the alert was wanted were reported: %+v", alert)
			}
			h.fetch("shared", 3)
			if alert := h.check(); alert == nil || len(alert.Subscriptions) != 1 {
				t.Fatalf("with the alert wanted: %+v, want the one subscription", alert)
			}
		})
	}
}
