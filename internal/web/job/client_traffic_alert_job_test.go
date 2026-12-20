package job

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const alertTestMB = int64(1) << 20

type trafficAlertHarness struct {
	t      *testing.T
	job    *ClientTrafficAlertJob
	clock  time.Time
	events chan eventbus.Event
}

func newTrafficAlertHarness(t *testing.T) *trafficAlertHarness {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	bus := eventbus.New(0)
	previous := EventBus
	EventBus = bus
	t.Cleanup(func() {
		EventBus = previous
		bus.Stop()
	})
	h := &trafficAlertHarness{
		t:      t,
		job:    NewClientTrafficAlertJob(),
		clock:  time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC),
		events: make(chan eventbus.Event, 8),
	}
	h.job.now = func() time.Time { return h.clock }
	bus.Subscribe("traffic-alert-test", func(e eventbus.Event) { h.events <- e })
	return h
}

func (h *trafficAlertHarness) listen(on bool, limitMB, minutes int) {
	h.t.Helper()
	settings := service.SettingService{}
	all, err := settings.GetAllSetting()
	if err != nil {
		h.t.Fatal(err)
	}
	all.SmtpEnable = on
	all.SmtpEnabledEvents = "client.traffic.high"
	all.ClientTrafficAlertMB, all.ClientTrafficAlertMinutes = limitMB, minutes
	if err := settings.UpdateAllSetting(all, service.SecretClears{}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *trafficAlertHarness) addClient(email string, up, down int64) {
	h.t.Helper()
	if err := database.GetDB().Create(&xray.ClientTraffic{Email: email, Enable: true, Up: up, Down: down}).Error; err != nil {
		h.t.Fatal(err)
	}
}

func (h *trafficAlertHarness) use(email string, up, down int64) {
	h.t.Helper()
	res := database.GetDB().Exec("UPDATE client_traffics SET up = up + ?, down = down + ? WHERE email = ?", up, down, email)
	if res.Error != nil || res.RowsAffected != 1 {
		h.t.Fatalf("record usage for %s: %v (%d rows)", email, res.Error, res.RowsAffected)
	}
}

// nextMinute runs one check and returns the alert it published, or nil. The
// sentinel behind it proves an absent alert was not merely still on its way.
func (h *trafficAlertHarness) nextMinute() *eventbus.ClientTrafficData {
	h.t.Helper()
	h.clock = h.clock.Add(time.Minute)
	h.job.Run()
	EventBus.Publish(eventbus.Event{Type: eventbus.EventXrayCrash, Source: "sentinel"})
	var alert *eventbus.ClientTrafficData
	for {
		select {
		case e := <-h.events:
			if e.Source == "sentinel" {
				return alert
			}
			data, ok := e.Data.(*eventbus.ClientTrafficData)
			if e.Type != eventbus.EventClientTrafficHigh || !ok || len(data.Clients) == 0 || e.Source != data.Clients[0].Email {
				h.t.Fatalf("unexpected event %+v", e)
			}
			alert = data
		case <-time.After(5 * time.Second):
			h.t.Fatal("the event bus delivered nothing")
		}
	}
}

func TestClientTrafficAlertJobReportsTheHeaviestClients(t *testing.T) {
	h := newTrafficAlertHarness(t)
	h.listen(true, 100, 5)
	for i := 1; i <= 13; i++ {
		h.addClient(fmt.Sprintf("client-%02d", i), 900*alertTestMB, 4000*alertTestMB)
	}
	if got := h.nextMinute(); got != nil {
		t.Fatalf("lifetime usage from before the first check was reported: %+v", got)
	}

	want := &eventbus.ClientTrafficData{More: 2, LimitMB: 100, Minutes: 5}
	for i := 1; i <= 12; i++ {
		down := int64(60+i) * alertTestMB
		h.use(fmt.Sprintf("client-%02d", i), 40*alertTestMB+1, down)
		if i > 2 {
			want.Clients = append([]eventbus.ClientTrafficUsage{{Email: fmt.Sprintf("client-%02d", i), Bytes: 40*alertTestMB + 1 + down}}, want.Clients...)
		}
	}
	h.use("client-13", 40*alertTestMB, 60*alertTestMB)
	if got := h.nextMinute(); !reflect.DeepEqual(got, want) {
		t.Fatalf("alert = %+v\nwant    %+v", got, want)
	}

	h.use("client-01", alertTestMB, alertTestMB)
	if got := h.nextMinute(); got != nil {
		t.Fatalf("clients already reported were reported again: %+v", got)
	}
}

func TestClientTrafficAlertJobIgnoresUsageFromWhileItWasOff(t *testing.T) {
	h := newTrafficAlertHarness(t)
	h.listen(false, 100, 5)
	h.addClient("heavy", 0, 0)
	if got := h.nextMinute(); got != nil {
		t.Fatalf("alert while no notifier listens: %+v", got)
	}
	h.use("heavy", 0, 500*alertTestMB)
	if got := h.nextMinute(); got != nil {
		t.Fatalf("alert while no notifier listens: %+v", got)
	}

	h.listen(true, 100, 5)
	h.use("heavy", 0, 30*alertTestMB)
	if got := h.nextMinute(); got != nil {
		t.Fatalf("usage from before the alert was switched on was reported: %+v", got)
	}
	h.use("heavy", 0, 101*alertTestMB)
	want := &eventbus.ClientTrafficData{
		Clients: []eventbus.ClientTrafficUsage{{Email: "heavy", Bytes: 101 * alertTestMB}},
		LimitMB: 100,
		Minutes: 5,
	}
	if got := h.nextMinute(); !reflect.DeepEqual(got, want) {
		t.Fatalf("alert = %+v\nwant    %+v", got, want)
	}
}

func TestClientTrafficAlertJobRestartsItsWindowWhenTheWindowChanges(t *testing.T) {
	h := newTrafficAlertHarness(t)
	h.listen(true, 100, 5)
	h.addClient("steady", 0, 0)
	h.nextMinute()
	h.use("steady", 0, 90*alertTestMB)
	if got := h.nextMinute(); got != nil {
		t.Fatalf("alert under the limit: %+v", got)
	}

	h.listen(true, 100, 1)
	h.use("steady", 0, 90*alertTestMB)
	if got := h.nextMinute(); got != nil {
		t.Fatalf("bytes counted for the old window were carried into the new one: %+v", got)
	}
}
