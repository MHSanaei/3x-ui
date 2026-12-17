package service

import (
	"container/list"
	"context"
	"sync"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	slimSettingsMaxEntries = 2048
	slimSettingsMaxBytes   = 32 << 20
)

type slimSettingsKey struct {
	db       *gorm.DB
	id       int
	revision string
}

type slimSettingsEntry struct {
	key      slimSettingsKey
	settings string
}

var slimSettingsCache = struct {
	sync.Mutex
	recency list.List
	entries map[slimSettingsKey]*list.Element
	bytes   int
}{entries: make(map[slimSettingsKey]*list.Element)}

func cachedSlimSettings(key slimSettingsKey) (string, bool) {
	if key.revision == "" {
		return "", false
	}
	c := &slimSettingsCache
	c.Lock()
	defer c.Unlock()
	entry := c.entries[key]
	if entry == nil {
		return "", false
	}
	c.recency.MoveToFront(entry)
	return entry.Value.(slimSettingsEntry).settings, true
}

func rememberSlimSettings(key slimSettingsKey, settings string) {
	if key.revision == "" || len(settings) > slimSettingsMaxBytes {
		return
	}
	c := &slimSettingsCache
	c.Lock()
	defer c.Unlock()
	if entry := c.entries[key]; entry != nil {
		c.recency.MoveToFront(entry)
		return
	}
	c.entries[key] = c.recency.PushFront(slimSettingsEntry{key, settings})
	c.bytes += len(settings)
	for len(c.entries) > slimSettingsMaxEntries || c.bytes > slimSettingsMaxBytes {
		oldest := c.recency.Back()
		entry := c.recency.Remove(oldest).(slimSettingsEntry)
		delete(c.entries, entry.key)
		c.bytes -= len(entry.settings)
	}
}

// Structural revision triggers invalidate settings projections even for direct SQL edits.
// Counters and other row metadata are still read fresh on every request.
func loadSlimInboundRows(ctx context.Context, db *gorm.DB, userID int, order string) ([]*model.Inbound, error) {
	var rows []*model.Inbound
	userRows := db.WithContext(ctx).Model(&model.Inbound{}).Where("user_id = ?", userID)
	if err := userRows.Session(&gorm.Session{}).Omit("Settings").Order(order).Find(&rows).Error; err != nil {
		return nil, err
	}

	var missing []int
	for _, row := range rows {
		settings, ok := cachedSlimSettings(slimSettingsKey{db, row.Id, row.SnapshotRevision})
		if ok {
			row.Settings = settings
		} else {
			missing = append(missing, row.Id)
		}
	}
	if len(missing) == 0 {
		return rows, nil
	}

	resolved := make(map[int]*model.Inbound, len(missing))
	for _, ids := range chunkInts(missing, sqlInChunk) {
		var full []*model.Inbound
		if err := userRows.Session(&gorm.Session{}).Where("id IN ?", ids).Find(&full).Error; err != nil {
			return nil, err
		}
		for _, row := range full {
			row.Settings = slimSettingsClients(row.Settings)
			rememberSlimSettings(slimSettingsKey{db, row.Id, row.SnapshotRevision}, row.Settings)
			resolved[row.Id] = row
		}
	}

	// A miss is replaced with the whole row from its later read, so its metadata
	// and projection share a revision. Exclude rows removed between the reads.
	next := rows[:0]
	miss := 0
	for _, row := range rows {
		if miss < len(missing) && row.Id == missing[miss] {
			miss++
			row = resolved[row.Id]
		}
		if row != nil {
			next = append(next, row)
		}
	}
	return next, nil
}
