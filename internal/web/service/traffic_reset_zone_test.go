package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The name goes to a server that knows nothing of this one's /etc/localtime.
func TestResetZoneNameMeansTheSameElsewhere(t *testing.T) {
	summer, winter := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	zones := filepath.Join(dir, "zoneinfo.default", "Europe")
	link, copied := filepath.Join(dir, "linked"), filepath.Join(dir, "copied")
	if err := os.MkdirAll(zones, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{filepath.Join(zones, "Berlin"), copied} {
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(zones, "Berlin"), link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	system := func(offset int) *time.Location { return time.FixedZone("Local", offset) }
	for _, tc := range []struct {
		name string
		loc  *time.Location
		file string
		now  time.Time
		want string
	}{
		{"chosen in the settings", berlin, link, summer, "Europe/Berlin"},
		{"the system's, linked", system(7200), link, summer, "Europe/Berlin"},
		{"the system's, copied", system(12600), copied, winter, "+03:30"},
		{"the system's, west and without a file", system(-34200), filepath.Join(dir, "none"), winter, "-09:30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := resetZoneName(tc.loc, tc.now, tc.file)
			if name != tc.want {
				t.Fatalf("name = %q, want %q", name, tc.want)
			}
			there, err := ResetZoneLocation(name)
			if err != nil {
				t.Fatal(err)
			}
			_, here := tc.now.In(tc.loc).Zone()
			if _, offset := tc.now.In(there).Zone(); offset != here {
				t.Fatalf("%q is %ds from UTC on the other server, %ds here", name, offset, here)
			}
		})
	}
}

// A node in another zone has to begin a period when its panel does, or a cap is spent twice in each.
func TestNodeRunsResetSchedulesByThePanelsClock(t *testing.T) {
	setZone := func(t *testing.T, n *syncedNode, zone string) {
		t.Helper()
		if err := (&SettingService{}).saveSetting("timeLocation", zone); err != nil {
			t.Fatal(err)
		}
		if err := n.svc.AlignResetZones(); err != nil {
			t.Fatal(err)
		}
		n.sync()
	}
	zones := func(t *testing.T, n *syncedNode, panel, node string) {
		t.Helper()
		if got := n.row("daily").TrafficResetZone; got != panel {
			t.Fatalf("the panel runs the schedule in %q, want %q", got, panel)
		}
		if got := n.remote.inbounds()[0].TrafficResetZone; got != node {
			t.Fatalf("the node runs the schedule in %q, want %q", got, node)
		}
		if reloadNode(t, n.node.Id).ConfigDirty {
			t.Fatal("the node stays pending")
		}
	}
	scheduled := identityInbound("in-42001-tcp", 42001, "daily", oursUUID, 0)
	scheduled.TrafficReset = "daily"

	t.Run("from creation on", func(t *testing.T) {
		n := newSyncedNode(t, "all", nil)
		setZone(t, n, "Asia/Tehran")
		fresh := scheduled
		fresh.NodeID, fresh.UserId, fresh.TrafficResetZone = &n.node.Id, 1, "America/New_York"
		if _, _, err := n.svc.AddInbound(&fresh); err != nil {
			t.Fatal(err)
		}
		n.sync()
		zones(t, n, "Asia/Tehran", "Asia/Tehran")
	})
	t.Run("one adopted without a zone, and when the panel's changes", func(t *testing.T) {
		n := newSyncedNode(t, "all", nil, scheduled)
		setZone(t, n, "Asia/Tehran")
		zones(t, n, "Asia/Tehran", "Asia/Tehran")
		setZone(t, n, "Europe/Berlin")
		zones(t, n, "Europe/Berlin", "Europe/Berlin")
	})
	t.Run("one that follows another panel", func(t *testing.T) {
		theirs := scheduled
		theirs.TrafficResetZone = "America/New_York"
		n := newSyncedNode(t, "all", nil, theirs)
		setZone(t, n, "Asia/Tehran")
		n.edit("daily", func(ib *model.Inbound) { ib.TrafficResetZone, ib.Total = "Asia/Tokyo", 5 })
		n.sync()
		setZone(t, n, "Europe/Berlin")
		zones(t, n, "America/New_York", "America/New_York")
		n.remote.change(1, func(ib *model.Inbound) { ib.TrafficResetZone = "America/Chicago" })
		n.sync()
		zones(t, n, "America/Chicago", "America/Chicago")
	})
	t.Run("one of a server below the node, whose panel had this panel's zone", func(t *testing.T) {
		below := scheduled
		below.OriginNodeGuid, below.TrafficResetZone = "guid-below", "Asia/Tehran"
		n := newSyncedNode(t, "all", nil, below)
		setZone(t, n, "Asia/Tehran")
		setZone(t, n, "Europe/Berlin")
		zones(t, n, "Asia/Tehran", "Asia/Tehran")
	})
	for _, schedule := range []string{"daily", "never"} {
		t.Run("a node that is upgraded later, schedule "+schedule, func(t *testing.T) {
			theirs := scheduled
			theirs.TrafficReset = schedule
			n := newSyncedNode(t, "all", nil, theirs)
			n.remote.oldSchedules = true
			setZone(t, n, "Asia/Tehran")
			zones(t, n, "Asia/Tehran", "")
			n.remote.oldSchedules = false
			n.sync()
			n.sync()
			zones(t, n, "Asia/Tehran", "Asia/Tehran")
		})
	}
	t.Run("a schedule changed on the node, which runs it by its own clock until told", func(t *testing.T) {
		n := newSyncedNode(t, "all", nil, scheduled)
		setZone(t, n, "Asia/Tehran")
		n.remote.change(1, func(ib *model.Inbound) { ib.TrafficReset, ib.TrafficResetZone = "weekly", "" })
		n.sync()
		n.sync()
		zones(t, n, "Asia/Tehran", "Asia/Tehran")
		if got := n.row("daily").TrafficReset + " " + n.remote.inbounds()[0].TrafficReset; got != "weekly weekly" {
			t.Fatalf("panel and node run it %s, want the node's change", got)
		}
	})
	t.Run("one without a schedule, as its clients may have theirs", func(t *testing.T) {
		n := newSyncedNode(t, "all", nil, identityInbound("in-42001-tcp", 42001, "daily", oursUUID, 0))
		setZone(t, n, "Asia/Tehran")
		zones(t, n, "Asia/Tehran", "Asia/Tehran")
	})
}

// A push from a build before this one names no zone, which takes none away.
func TestPushWithoutAResetZoneKeepsIt(t *testing.T) {
	setupConflictDB(t)
	stored := identityInbound("in-42001-tcp", 42001, "daily", oursUUID, 0)
	stored.UserId, stored.TrafficReset, stored.TrafficResetZone = 1, "daily", "Asia/Tehran"
	if err := database.GetDB().Create(&stored).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, sent, want string }{
		{"none", "", "Asia/Tehran"},
		{"another", "Europe/Berlin", "Europe/Berlin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			push := stored
			push.TrafficResetZone = tc.sent
			if _, _, err := (&InboundService{FromNodeSync: true}).UpdateInbound(&push); err != nil {
				t.Fatal(err)
			}
			var row model.Inbound
			if err := database.GetDB().Take(&row, stored.Id).Error; err != nil || row.TrafficResetZone != tc.want {
				t.Fatalf("zone = %q (%v), want %q", row.TrafficResetZone, err, tc.want)
			}
		})
	}
}

// An inbound kept from a panel that no longer manages it went on resetting by that panel's clock for good.
func TestAScheduleSetOnTheNodeRunsByTheClockThere(t *testing.T) {
	setupConflictDB(t)
	stored := identityInbound("in-42001-tcp", 42001, "daily", oursUUID, 0)
	stored.UserId, stored.TrafficReset, stored.TrafficResetDay, stored.TrafficResetZone = 1, "monthly", 1, "Asia/Tehran"
	if err := database.GetDB().Create(&stored).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(ib *model.Inbound)
		push bool
		want string
	}{
		{"an edit of something else", func(ib *model.Inbound) { ib.Remark = "renamed" }, false, "Asia/Tehran"},
		{"the managing panel's change of it", func(ib *model.Inbound) { ib.TrafficReset = "weekly" }, true, "Asia/Tehran"},
		{"another period", func(ib *model.Inbound) { ib.TrafficReset = "daily" }, false, ""},
		{"another day", func(ib *model.Inbound) { ib.TrafficResetDay = 15 }, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := database.GetDB().Save(&stored).Error; err != nil {
				t.Fatal(err)
			}
			edited := stored
			tc.edit(&edited)
			edited.TrafficResetZone = ""
			if _, _, err := (&InboundService{FromNodeSync: tc.push}).UpdateInbound(&edited); err != nil {
				t.Fatal(err)
			}
			var row model.Inbound
			if err := database.GetDB().Take(&row, stored.Id).Error; err != nil || row.TrafficResetZone != tc.want {
				t.Fatalf("zone = %q (%v), want %q", row.TrafficResetZone, err, tc.want)
			}
		})
	}
}
