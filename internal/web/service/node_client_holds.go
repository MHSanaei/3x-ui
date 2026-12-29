package service

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

const (
	firstLiftPause = time.Minute
	maxLiftPause   = 30 * time.Minute
)

// nodeLifts paces how often a node hears that clients it keeps off are allowed here: it can have a reason this
// panel does not see, but a cut-off by mistake has to heal too (#6870).
type nodeLifts struct {
	keptOff map[string]time.Time
	pause   time.Duration
	next    time.Time
}

// due reports whether to tell the node again: at once for a client that was not off before, else after a pause
// that grows each time.
func (l *nodeLifts) due(emails []string, now time.Time) bool {
	if len(emails) == 0 {
		return false
	}
	maps.DeleteFunc(l.keptOff, func(_ string, seen time.Time) bool { return now.Sub(seen) > maxLiftPause })
	if len(l.keptOff) == 0 {
		*l = nodeLifts{keptOff: map[string]time.Time{}, pause: firstLiftPause, next: now.Add(firstLiftPause)}
	}
	due := false
	for _, email := range emails {
		if _, known := l.keptOff[email]; !known {
			due = true
		}
		l.keptOff[email] = now
	}
	if !now.Before(l.next) {
		due = true
		l.pause = min(2*l.pause, maxLiftPause)
		l.next = now.Add(l.pause)
	}
	return due
}

// clientsOnlyKeptOff names the clients of settings, as a node reports them, that differ from their rows here in
// nothing but being off there. ok is false when another client differs, or one in more than that.
func clientsOnlyKeptOff(settings string, trafficByEmail map[string]*xray.ClientTraffic, cache *nodeSettingsCache) (emails []string, ok bool) {
	for _, m := range cache.rawMeta(settings).meta {
		expiry, enable, changed := nodeLifecycleLift(m, trafficByEmail)
		if !changed {
			continue
		}
		if !enable || expiry != m.expiryTime {
			return nil, false
		}
		emails = append(emails, m.email)
	}
	return emails, true
}

// pushedSwitchOff is a client that a panel's push switched off here.
type pushedSwitchOff struct {
	master string
	at     time.Time
}

// pushedSwitchOffs holds the last such push per client. A restart forgets them, and the panel concerned then
// switches a client that another one put back off again; one that is gone stops counting after a day.
var pushedSwitchOffs = struct {
	sync.Mutex
	byEmail map[string]pushedSwitchOff
}{byEmail: map[string]pushedSwitchOff{}}

func notePushedSwitchOffs(master string, emails []string) {
	if master == "" || len(emails) == 0 {
		return
	}
	now := time.Now()
	pushedSwitchOffs.Lock()
	defer pushedSwitchOffs.Unlock()
	maps.DeleteFunc(pushedSwitchOffs.byEmail, func(_ string, off pushedSwitchOff) bool {
		return now.Sub(off.at) > globalTrafficFreshWindow
	})
	for _, email := range emails {
		pushedSwitchOffs.byEmail[email] = pushedSwitchOff{master: master, at: now}
	}
}

func forgetPushedSwitchOffs(emails []string) {
	pushedSwitchOffs.Lock()
	defer pushedSwitchOffs.Unlock()
	for _, email := range emails {
		delete(pushedSwitchOffs.byEmail, email)
	}
}

func switchedOffByAnother(master, email string) bool {
	pushedSwitchOffs.Lock()
	defer pushedSwitchOffs.Unlock()
	off, ok := pushedSwitchOffs.byEmail[email]
	return ok && off.master != master && time.Since(off.at) <= globalTrafficFreshWindow
}

// clientsKeptOff picks, out of switched-off clients pushed as on, those that stay off: the pushed limits cut them
// off, or another panel or this one's admin did unknown to the push. undone had been switched off by that admin.
func clientsKeptOff(tx *gorm.DB, master string, known map[string]int64, clients []model.Client) (kept map[string]struct{}, undone []string, err error) {
	kept = make(map[string]struct{})
	emails := make([]string, 0, len(clients))
	for i := range clients {
		emails = append(emails, clients[i].Email)
		if switchedOffByAnother(master, clients[i].Email) {
			kept[clients[i].Email] = struct{}{}
		}
	}
	used := make(map[string]xray.ClientTraffic, len(clients))
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []xray.ClientTraffic
		if err := tx.Select("email", "up", "down", "switched_at", "switched_off").Where("email IN ?", batch).Find(&rows).Error; err != nil {
			return nil, nil, err
		}
		for _, row := range rows {
			used[row.Email] = row
		}
	}
	rows := make([]xray.ClientTraffic, 0, len(clients))
	for i := range clients {
		row := used[clients[i].Email]
		if row.SwitchedOff && known != nil && known[row.Email] < row.SwitchedAt {
			kept[row.Email] = struct{}{}
		}
		row.Email, row.Total, row.ExpiryTime = clients[i].Email, clients[i].TotalGB, clients[i].ExpiryTime
		rows = append(rows, row)
	}
	depleted, err := depletedByAnyServer(tx, rows)
	for _, email := range depleted {
		kept[email] = struct{}{}
	}
	for email, row := range used {
		if _, off := kept[email]; !off && row.SwitchedOff {
			undone = append(undone, email)
		}
	}
	return kept, undone, err
}

// pushedSwitches is what a push does to the switches of clients here.
type pushedSwitches struct {
	// off are the clients it switches off, undone those it switches on that this panel's own admin had off.
	off, undone []string
	// kept are the ones it lists as on that stay off.
	kept map[string]struct{}
}

// judgePushedSwitches keeps clients off, in entries and in the returned list, that a push may not switch on.
func judgePushedSwitches(tx *gorm.DB, master string, known map[string]int64, entries []any, pushed, stored []model.Client) ([]model.Client, pushedSwitches, error) {
	var judged pushedSwitches
	wasOn := make(map[string]bool, len(stored))
	for i := range stored {
		wasOn[stored[i].Email] = stored[i].Enable
	}
	var switchedOn, added []model.Client
	for i := range pushed {
		switch on, listed := wasOn[pushed[i].Email]; {
		case pushed[i].Email == "":
		case !listed:
			added = append(added, pushed[i])
		case on == pushed[i].Enable:
		case on:
			judged.off = append(judged.off, pushed[i].Email)
		default:
			switchedOn = append(switchedOn, pushed[i])
		}
	}
	offHere, err := clientsOffHere(tx, added)
	if err != nil {
		return pushed, judged, err
	}
	switchedOn = append(switchedOn, offHere...)
	if len(switchedOn) == 0 {
		return pushed, judged, nil
	}
	if judged.kept, judged.undone, err = clientsKeptOff(tx, master, known, switchedOn); err != nil || len(judged.kept) == 0 {
		return pushed, judged, err
	}
	clients := slices.Clone(pushed)
	for i := range clients {
		if _, off := judged.kept[clients[i].Email]; off {
			clients[i].Enable = false
		}
	}
	for _, entry := range entries {
		m, email := clientEntryEmail(entry)
		if _, off := judged.kept[email]; off {
			m["enable"] = false
		}
	}
	return clients, judged, nil
}
