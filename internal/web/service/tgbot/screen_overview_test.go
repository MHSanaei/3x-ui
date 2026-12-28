package tgbot

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestHomeSummaryTellsUploadFromDownload(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	localizeWithRealBundle(t)
	for i, usage := range [][2]int64{{1 << 30, 5 << 30}, {2 << 30, 4 << 30}} {
		inbound := &model.Inbound{UserId: 1, Tag: fmt.Sprint("in-", i), Port: 4400 + i, Protocol: model.VLESS, Settings: `{"clients":[]}`, Up: usage[0], Down: usage[1]}
		if err := database.GetDB().Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
	}
	if got := (&Tgbot{}).homeSummary(); !strings.Contains(got, "12.00GB (↑3.00GB,↓9.00GB)") {
		t.Fatalf("summary = %q, want 3 GB up and 9 GB down", got)
	}
}

// The screen names the inbound of each client. Looking them up one at a time loaded an inbound with all of its
// clients for every line.
func TestOnlinesScreenLooksItsInboundsUpAtOnce(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	localizeWithRealBundle(t)
	tb, calls := newScreenTgbot(t, false)
	db := database.GetDB()
	ids := make([]int, 3)
	for i, remark := range []string{"Berlin", "<Oslo>", ""} {
		inbound := &model.Inbound{UserId: 1, Tag: fmt.Sprint("in-", i), Remark: remark, Port: 4410 + i, Protocol: model.VLESS, Settings: `{"clients":[]}`}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		ids[i] = inbound.Id
	}
	var emails []string
	for _, client := range []struct {
		email string
		// counted is the inbound its usage row names, on the ones it is attached to.
		counted int
		on      []int
	}{
		{"one", ids[0], []int{ids[0]}},
		{"both", ids[1], []int{ids[0], ids[1]}},
		{"moved", 999, []int{ids[1]}},
		{"unnamed", ids[2], []int{ids[2]}},
		{"unknown", ids[0], nil},
	} {
		emails = append(emails, client.email)
		record := (&model.Client{Email: client.email, Enable: true}).ToRecord()
		if err := db.Create(record).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&xray.ClientTraffic{InboundId: client.counted, Email: client.email, Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
		for _, id := range client.on {
			if err := db.Create(&model.ClientInbound{ClientId: record.Id, InboundId: id}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	tb.inboundService.RefreshLocalOnlineClients(emails, nil)

	var queries atomic.Int64
	if err := db.Callback().Query().After("gorm:query").Register("test:count", func(*gorm.DB) { queries.Add(1) }); err != nil {
		t.Fatal(err)
	}
	tb.screenOnlines(555)
	if err := db.Callback().Query().Remove("test:count"); err != nil {
		t.Fatal(err)
	}

	var lines []string
	for _, call := range calls() {
		for line := range strings.Lines(call.text()) {
			if entry, ok := strings.CutPrefix(strings.TrimSpace(line), "• "); ok {
				lines = append(lines, entry)
			}
		}
	}
	slices.Sort(lines)
	want := []string{"both · &lt;Oslo&gt;", "moved · &lt;Oslo&gt;", "one · Berlin", "unknown", "unnamed"}
	if !slices.Equal(lines, want) {
		t.Fatalf("the screen lists %q, want %q", lines, want)
	}
	if got := queries.Load(); got > 2 {
		t.Fatalf("%d queries for %d clients, want one for all", got, len(emails))
	}
}
