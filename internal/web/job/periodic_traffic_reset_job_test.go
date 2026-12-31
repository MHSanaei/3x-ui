package job

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func moment(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func scheduledInbound(t *testing.T, period, zone string, day int) *model.Inbound {
	t.Helper()
	ib := &model.Inbound{
		UserId: 1, Enable: true, Port: 41201, Protocol: model.VLESS, Tag: "scheduled", Settings: `{"clients":[],"decryption":"none"}`,
		TrafficReset: period, TrafficResetDay: day, TrafficResetZone: zone,
	}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	return ib
}

func setInboundUsage(t *testing.T, ib *model.Inbound, up int64) {
	t.Helper()
	if err := database.GetDB().Model(ib).Update("up", up).Error; err != nil {
		t.Fatal(err)
	}
}

func inboundUsage(t *testing.T, ib *model.Inbound) int64 {
	t.Helper()
	var got model.Inbound
	if err := database.GetDB().First(&got, ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	return got.Up
}

// Both servers of an inbound have to begin its period at the same moment, whatever their clocks show, and no
// period may be skipped or begin twice because the clocks are put forward or back.
func TestResetPeriodsBegin(t *testing.T) {
	// The panel runs on UTC and looks every quarter of an hour, a moment after it has begun.
	for _, tc := range []struct {
		name   string
		period string
		zone   string
		day    int
		now    string
		want   bool
	}{
		{"midnight", "daily", "", 1, "2026-07-01T00:00:00Z", true},
		{"a step after midnight", "daily", "", 1, "2026-07-01T00:15:00Z", false},
		{"an hour", "hourly", "", 1, "2026-07-01T05:00:00Z", true},
		{"within an hour", "hourly", "", 1, "2026-07-01T05:30:00Z", false},
		{"Sunday", "weekly", "", 1, "2026-07-05T00:00:00Z", true},
		{"Monday", "weekly", "", 1, "2026-07-06T00:00:00Z", false},
		{"no day of the month", "monthly", "", 0, "2026-07-01T00:00:00Z", true},
		{"the day of the month", "monthly", "", 15, "2026-07-15T00:00:00Z", true},
		{"the day before it", "monthly", "", 15, "2026-07-14T00:00:00Z", false},
		{"the 31st", "monthly", "", 31, "2026-01-31T00:00:00Z", true},
		{"the 31st of a short month", "monthly", "", 31, "2026-02-28T00:00:00Z", true},
		{"the day after that", "monthly", "", 31, "2026-03-01T00:00:00Z", false},
		{"the 31st of a leap February", "monthly", "", 31, "2028-02-29T00:00:00Z", true},
		{"the day before that", "monthly", "", 31, "2028-02-28T00:00:00Z", false},

		{"own midnight, panel elsewhere", "daily", "Asia/Tehran", 1, "2026-07-01T00:00:00Z", false},
		{"the panel's midnight", "daily", "Asia/Tehran", 1, "2026-06-30T20:30:00Z", true},
		{"the panel's midnight by offset", "daily", "-09:30", 1, "2026-07-01T09:30:00Z", true},
		{"the panel's hour at half past", "hourly", "Asia/Kolkata", 1, "2026-07-01T04:30:00Z", true},
		{"own hour, the panel's at half past", "hourly", "Asia/Kolkata", 1, "2026-07-01T04:00:00Z", false},
		{"the panel's hour west of Greenwich", "hourly", "-09:30", 1, "2026-07-01T04:30:00Z", true},
		{"the panel's Sunday", "weekly", "Asia/Tehran", 1, "2026-07-04T20:30:00Z", true},
		{"the panel's Monday", "weekly", "Asia/Tehran", 1, "2026-07-05T20:30:00Z", false},
		{"the panel's day of the month", "monthly", "Asia/Tehran", 15, "2026-07-14T20:30:00Z", true},
		{"own day of the month", "monthly", "Asia/Tehran", 15, "2026-07-15T20:30:00Z", false},
		{"a zone this server does not know", "daily", "Mars/Olympus", 1, "2026-07-01T00:00:00Z", true},

		{"a day that begins at one", "daily", "Africa/Cairo", 1, "2026-04-23T22:00:00Z", true},
		{"a month whose day begins at one", "monthly", "America/Santiago", 6, "2026-09-06T04:00:00Z", true},
		{"one o'clock put back to midnight", "daily", "America/Havana", 1, "2026-11-01T05:00:00Z", false},
		{"midnight put back to eleven", "daily", "Africa/Cairo", 1, "2026-10-29T21:00:00Z", false},
		{"the midnight after that", "daily", "Africa/Cairo", 1, "2026-10-29T22:00:00Z", true},
		{"an hour that is run through twice", "hourly", "Europe/Berlin", 1, "2026-10-25T01:00:00Z", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initResetJobDB(t)
			ib := scheduledInbound(t, tc.period, tc.zone, tc.day)
			setInboundUsage(t, ib, 600)
			runResetsAt(t, moment(t, tc.now).Add(40*time.Millisecond))
			if got := inboundUsage(t, ib) == 0; got != tc.want {
				t.Fatalf("reset = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPeriodicTrafficResetReenablesQuotaDisabledInbound(t *testing.T) {
	cases := []struct {
		name       string
		total      int64
		expiryTime int64
		want       bool
	}{
		{"switched off by its own quota", 1000, 0, true},
		{"switched off by hand below its quota", 100000, 0, false},
		{"over quota but expired", 1000, time.Now().Add(-time.Hour).UnixMilli(), false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			initResetJobDB(t)
			db := database.GetDB()
			ib := model.Inbound{
				UserId: 1, Enable: true, Port: 41201 + i, Protocol: model.VLESS, Tag: "inbound-quota",
				TrafficReset: "daily", Total: tc.total, ExpiryTime: tc.expiryTime, Up: 600, Down: 500,
				Settings: `{"clients":[],"decryption":"none"}`,
			}
			if err := db.Create(&ib).Error; err != nil {
				t.Fatalf("create inbound: %v", err)
			}
			if err := db.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("enable", false).Error; err != nil {
				t.Fatalf("disable inbound: %v", err)
			}

			runResetsAt(t, midnight(10))

			var got model.Inbound
			if err := db.First(&got, ib.Id).Error; err != nil {
				t.Fatalf("reload inbound: %v", err)
			}
			if got.Up != 0 || got.Down != 0 {
				t.Fatalf("inbound traffic not reset: up=%d down=%d", got.Up, got.Down)
			}
			if got.Enable != tc.want {
				t.Fatalf("inbound enable = %v after its reset, want %v", got.Enable, tc.want)
			}
		})
	}
}

// A panel that was down when a period began has to make up for it, and only for that.
func TestResetsMissedWhileThePanelWasDown(t *testing.T) {
	for _, tc := range []struct {
		name          string
		last, now     string
		period        string
		olderBuildRan string
		want          bool
	}{
		{"midnight", "2026-07-01T23:45:00Z", "2026-07-02T02:07:00Z", "daily", "", true},
		{"midnight a moment ago", "2026-07-01T23:58:00Z", "2026-07-02T00:01:00Z", "daily", "", true},
		{"a month", "2026-06-20T10:00:00Z", "2026-07-02T02:07:00Z", "monthly", "", true},
		{"no beginning", "2026-07-02T00:15:00Z", "2026-07-02T23:07:00Z", "daily", "", false},
		{"the first start of a build that keeps count", "", "2026-07-02T00:01:00Z", "daily", "", false},
		{"an older build ran at midnight", "2026-06-20T10:00:00Z", "2026-07-02T02:07:00Z", "daily", "2026-07-02T00:00:00Z", false},
		{"it ran only the day before", "2026-06-20T10:00:00Z", "2026-07-02T02:07:00Z", "daily", "2026-07-01T00:00:00Z", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initResetJobDB(t)
			seedClientOnCycle(t, 41202, seededClient{email: "own", cycle: tc.period, day: 1, recordEnable: true, quotaEnable: true})
			ib := scheduledInbound(t, tc.period, "", 1)
			setInboundUsage(t, ib, 600)
			if tc.last != "" {
				if err := service.SaveTrafficResets(moment(t, tc.last), service.OwedTrafficResets{}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.olderBuildRan != "" {
				stamp := moment(t, tc.olderBuildRan).UnixMilli()
				if err := database.GetDB().Model(&model.Inbound{}).Where("1 = 1").Update("last_traffic_reset_time", stamp).Error; err != nil {
					t.Fatal(err)
				}
			}
			job, now := NewPeriodicTrafficResetJob(time.UTC), moment(t, tc.now)
			job.runAt(now)
			if inbound, client := inboundUsage(t, ib) == 0, trafficFor(t, "own").Up == 0; inbound != tc.want || client != tc.want {
				t.Fatalf("reset of the inbound = %v and of the client = %v, want %v", inbound, client, tc.want)
			}
			setInboundUsage(t, ib, 70)
			job.runAt(now.Add(time.Second))
			if got := inboundUsage(t, ib); got != 70 {
				t.Fatalf("the period began twice: %d left of 70", got)
			}
		})
	}
}

// A backup is put back, and a node tells of the reset it made by itself before this panel makes up for its own.
func TestNodesOwnResetIsNotTakenForThePanels(t *testing.T) {
	initResetJobDB(t)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{}))
	t.Cleanup(func() { runtime.SetManager(nil) })
	db := database.GetDB()
	node := &model.Node{Name: "n", Address: "127.0.0.1", Port: 9, AllowPrivateAddress: true, Enable: true, Status: "online", Guid: "g", InboundSyncMode: "all"}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	report := func(used, epoch int64, resetAt string) {
		t.Helper()
		snap := &runtime.TrafficSnapshot{StructuralRevision: resetAt, Inbounds: []*model.Inbound{{
			Id: 7, Tag: "in-1", Port: 443, Protocol: model.VLESS, Enable: true, StreamSettings: `{"network":"tcp"}`, TrafficReset: "daily",
			Settings:             `{"clients":[{"email":"c","id":"11111111-1111-4111-8111-111111111111","enable":true,"subId":"s-c","totalGB":1000}],"decryption":"none"}`,
			LastTrafficResetTime: moment(t, resetAt).UnixMilli(), Up: used, CounterEpoch: epoch,
			ClientStats: []xray.ClientTraffic{{Email: "c", Enable: true, Up: used, Total: 1000, CounterEpoch: epoch}},
		}}}
		if _, err := (&service.InboundService{}).SetRemoteTraffic(node.Id, snap, false, false); err != nil {
			t.Fatal(err)
		}
	}
	report(900, 1, "2026-07-01T00:00:01Z")
	if err := service.SaveTrafficResets(moment(t, "2026-07-01T18:00:00Z"), service.OwedTrafficResets{}); err != nil {
		t.Fatal(err)
	}
	report(50, 2, "2026-07-02T00:00:01Z")
	NewPeriodicTrafficResetJob(time.UTC).runAt(moment(t, "2026-07-02T09:07:00Z"))
	report(150, 2, "2026-07-02T00:00:01Z")
	var ib model.Inbound
	if err := db.Take(&ib).Error; err != nil {
		t.Fatal(err)
	}
	// What the node had counted since midnight goes with the late reset; yesterday's 900 must not stay.
	if client := trafficFor(t, "c").Up; ib.Up != 100 || client != 100 {
		t.Fatalf("after the missed reset the inbound has used %d and its client %d, want 100", ib.Up, client)
	}
}

// A reset can fail while the database is busy. It is owed then, and what was reset must not be reset with it again.
func TestFailedResetsAreMadeUp(t *testing.T) {
	for _, tc := range []struct {
		name, trigger string
		// kept is what stays of the usage at midnight, in the order inbound, its client, client on its own.
		kept [3]int64
	}{
		{"the inbound", `BEFORE UPDATE OF up ON inbounds`, [3]int64{600, 0, 0}},
		{"the clients of the inbound", `BEFORE UPDATE OF up ON client_traffics WHEN OLD.email = 'shared'`, [3]int64{0, 500, 0}},
		{"a client with a period of its own", `BEFORE UPDATE OF up ON client_traffics WHEN OLD.email = 'own'`, [3]int64{0, 0, 500}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initResetJobDB(t)
			db := database.GetDB()
			seedClientOnCycle(t, 41202, seededClient{email: "own", cycle: "monthly", day: 1, recordEnable: true, quotaEnable: true})
			seedClientOnCycle(t, 41204, seededClient{email: "shared", day: 1, recordEnable: true, quotaEnable: true, inboundCycle: "monthly"})
			var ib model.Inbound
			if err := db.Where("port = ?", 41204).Take(&ib).Error; err != nil {
				t.Fatal(err)
			}
			setInboundUsage(t, &ib, 600)
			usage := func() [3]int64 {
				return [3]int64{inboundUsage(t, &ib), trafficFor(t, "shared").Up, trafficFor(t, "own").Up}
			}
			if err := db.Exec("CREATE TRIGGER busy " + tc.trigger + " BEGIN SELECT RAISE(FAIL, 'database is locked'); END").Error; err != nil {
				t.Fatal(err)
			}
			if err := service.SaveTrafficResets(moment(t, "2026-06-30T23:45:00Z"), service.OwedTrafficResets{}); err != nil {
				t.Fatal(err)
			}
			job := NewPeriodicTrafficResetJob(time.UTC)
			job.runAt(moment(t, "2026-07-01T00:00:00Z"))
			if got := usage(); got != tc.kept {
				t.Fatalf("usage after midnight = %v, want %v", got, tc.kept)
			}
			job.runAt(moment(t, "2026-07-01T00:15:00Z"))
			if err := db.Exec("DROP TRIGGER busy").Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("UPDATE inbounds SET up = up + 7 WHERE port = 41204").Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("UPDATE client_traffics SET up = up + 7").Error; err != nil {
				t.Fatal(err)
			}
			// Another process takes over in between.
			job = NewPeriodicTrafficResetJob(time.UTC)
			want := [3]int64{7, 7, 7}
			for i, kept := range tc.kept {
				if kept > 0 {
					want[i] = 0
				}
			}
			job.runAt(moment(t, "2026-07-01T00:30:00Z"))
			if got := usage(); got != want {
				t.Fatalf("usage once the database answers = %v, want %v", got, want)
			}
			setInboundUsage(t, &ib, 9)
			job.runAt(moment(t, "2026-07-01T00:45:00Z"))
			if got := inboundUsage(t, &ib); got != 9 {
				t.Fatalf("the reset was made again: %d left of 9", got)
			}
		})
	}
}

// The clients of a node's inbound may have a period of their own, and both servers have to begin it at once.
func TestClientPeriodFollowsThePanelsZone(t *testing.T) {
	initResetJobDB(t)
	seedClientOnCycle(t, 41203, seededClient{email: "own", cycle: "daily", day: 1, recordEnable: true, quotaEnable: true})
	if err := database.GetDB().Model(&model.Inbound{}).Where("port = ?", 41203).Update("traffic_reset_zone", "Asia/Tehran").Error; err != nil {
		t.Fatal(err)
	}
	runResetsAt(t, moment(t, "2026-07-01T00:00:00Z"))
	if got := trafficFor(t, "own").Up; got != 500 {
		t.Fatalf("usage = %d after this server's midnight, want 500", got)
	}
	runResetsAt(t, moment(t, "2026-07-01T20:30:00Z"))
	if got := trafficFor(t, "own").Up; got != 0 {
		t.Fatalf("usage = %d after the panel's midnight, want 0", got)
	}
}

func TestResetsAndAClockThatWasPutBack(t *testing.T) {
	initResetJobDB(t)
	ib := scheduledInbound(t, "daily", "", 1)
	setInboundUsage(t, ib, 600)
	last := moment(t, "2026-07-01T23:45:00Z")
	if err := service.SaveTrafficResets(last, service.OwedTrafficResets{}); err != nil {
		t.Fatal(err)
	}
	reset := func(job *PeriodicTrafficResetJob, now string, want bool) {
		t.Helper()
		job.runAt(moment(t, now))
		if got := inboundUsage(t, ib) == 0; got != want {
			t.Fatalf("reset at %s = %v, want %v", now, got, want)
		}
		setInboundUsage(t, ib, 600)
	}
	booted := NewPeriodicTrafficResetJob(time.UTC)
	reset(booted, "1970-01-01T00:00:10Z", false)
	reset(booted, "2026-07-01T23:55:00Z", false)
	reset(booted, "2026-07-02T00:05:00Z", true)

	corrected := NewPeriodicTrafficResetJob(time.UTC)
	reset(corrected, "2026-06-20T22:15:00Z", false)
	reset(corrected, "2026-06-20T23:15:00Z", false)
	reset(corrected, "2026-06-21T00:00:00Z", true)
}
