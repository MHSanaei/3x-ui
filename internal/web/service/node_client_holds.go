package service

import (
	"maps"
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

// clientsKeptOff picks, out of switched-off clients a panel pushes as on, those that stay off: within the pushed
// limits this panel would cut them off at its next tick, or another panel switched them off.
func clientsKeptOff(tx *gorm.DB, master string, clients []model.Client) (map[string]struct{}, error) {
	kept := make(map[string]struct{})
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
		if err := tx.Select("email", "up", "down").Where("email IN ?", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			used[row.Email] = row
		}
	}
	rows := make([]xray.ClientTraffic, 0, len(clients))
	for i := range clients {
		row := used[clients[i].Email]
		row.Email, row.Total, row.ExpiryTime = clients[i].Email, clients[i].TotalGB, clients[i].ExpiryTime
		rows = append(rows, row)
	}
	depleted, err := depletedByAnyServer(tx, rows)
	for _, email := range depleted {
		kept[email] = struct{}{}
	}
	return kept, err
}

// judgePushedSwitches keeps clients off, in entries and in the returned list, that a push may not switch on. It
// also names the ones the push switched off.
func judgePushedSwitches(tx *gorm.DB, master string, entries []any, pushed, stored []model.Client) (clients []model.Client, switchedOff []string, changed bool, err error) {
	wasOn := make(map[string]bool, len(stored))
	for i := range stored {
		wasOn[stored[i].Email] = stored[i].Enable
	}
	var switchedOn []model.Client
	for i := range pushed {
		switch on, known := wasOn[pushed[i].Email]; {
		case !known || on == pushed[i].Enable || pushed[i].Email == "":
		case on:
			switchedOff = append(switchedOff, pushed[i].Email)
		default:
			switchedOn = append(switchedOn, pushed[i])
		}
	}
	if len(switchedOn) == 0 {
		return pushed, switchedOff, false, nil
	}
	kept, err := clientsKeptOff(tx, master, switchedOn)
	if err != nil || len(kept) == 0 {
		return pushed, switchedOff, false, err
	}
	clients = append(clients, pushed...)
	for i := range clients {
		if _, off := kept[clients[i].Email]; off {
			clients[i].Enable = false
		}
	}
	for _, entry := range entries {
		m, email := clientEntryEmail(entry)
		if _, off := kept[email]; off {
			m["enable"] = false
		}
	}
	return clients, switchedOff, true, nil
}
