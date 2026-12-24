package job

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"testing"
	"time"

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

func TestSubLeakAlertNamesEverySubscriptionOfACheckInOneEvent(t *testing.T) {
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
	if len(alert.Subscriptions) != 10 || alert.More != 2 || alert.LimitIPs != 2 || alert.WindowHours != 1 {
		t.Fatalf("alert lists %d subscriptions, +%d more, limit %d within %dh; want 10, +2, 2, 1",
			len(alert.Subscriptions), alert.More, alert.LimitIPs, alert.WindowHours)
	}
	first := alert.Subscriptions[0]
	if first.DistinctIPs != 3 || len(first.Emails) != 1 || len(first.SampleIPs) != 3 || len(first.Label) != 16 {
		t.Fatalf("first entry = %+v, want 3 addresses, its client and an opaque label", first)
	}

	h.fetch("sub-00", 3)
	if again := h.check(); again != nil {
		t.Fatalf("the same subscriptions were reported again: %+v", again)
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
