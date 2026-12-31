package service

import (
	"container/list"
	"context"
	"encoding/json"
	"slices"
	"sync"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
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

type inboundSummaryProjection struct {
	members         []inboundsummary.FoldedMembership
	network         string
	udpSupported    bool
	fallbackSockets []string
	bytes           int
}

type slimSettingsEntry struct {
	key      slimSettingsKey
	settings string
	hasSlim  bool
	summary  *inboundSummaryProjection
	bytes    int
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
	item := entry.Value.(slimSettingsEntry)
	if !item.hasSlim {
		return "", false
	}
	c.recency.MoveToFront(entry)
	return item.settings, true
}

func rememberSlimSettings(key slimSettingsKey, settings string) {
	if key.revision == "" || len(settings) > slimSettingsMaxBytes {
		return
	}
	c := &slimSettingsCache
	c.Lock()
	defer c.Unlock()
	if elem := c.entries[key]; elem != nil {
		item := elem.Value.(slimSettingsEntry)
		if !item.hasSlim {
			item.settings = settings
			item.hasSlim = true
			nextBytes := len(settings)
			if item.summary != nil {
				nextBytes += item.summary.bytes
			}
			c.bytes += nextBytes - item.bytes
			item.bytes = nextBytes
			elem.Value = item
		}
		c.recency.MoveToFront(elem)
		evictSlimSettingsLocked()
		return
	}
	entry := slimSettingsEntry{key: key, settings: settings, hasSlim: true, bytes: len(settings)}
	c.entries[key] = c.recency.PushFront(entry)
	c.bytes += entry.bytes
	evictSlimSettingsLocked()
}

func cachedSummaryProjection(key slimSettingsKey) (*inboundSummaryProjection, string, bool) {
	if key.revision == "" {
		return nil, "", false
	}
	c := &slimSettingsCache
	c.Lock()
	defer c.Unlock()
	elem := c.entries[key]
	if elem == nil {
		return nil, "", false
	}
	item := elem.Value.(slimSettingsEntry)
	c.recency.MoveToFront(elem)
	if item.summary != nil {
		return item.summary, "", true
	}
	if item.hasSlim {
		return nil, item.settings, false
	}
	return nil, "", false
}

func rememberSummaryProjection(key slimSettingsKey, proj *inboundSummaryProjection) {
	if key.revision == "" || proj == nil || proj.bytes > slimSettingsMaxBytes {
		return
	}
	c := &slimSettingsCache
	c.Lock()
	defer c.Unlock()
	if elem := c.entries[key]; elem != nil {
		item := elem.Value.(slimSettingsEntry)
		if item.summary == nil {
			item.summary = proj
			nextBytes := len(item.settings) + proj.bytes
			c.bytes += nextBytes - item.bytes
			item.bytes = nextBytes
			elem.Value = item
		}
		c.recency.MoveToFront(elem)
		evictSlimSettingsLocked()
		return
	}
	entry := slimSettingsEntry{key: key, summary: proj, bytes: proj.bytes}
	c.entries[key] = c.recency.PushFront(entry)
	c.bytes += entry.bytes
	evictSlimSettingsLocked()
}

func evictSlimSettingsLocked() {
	c := &slimSettingsCache
	for len(c.entries) > slimSettingsMaxEntries || c.bytes > slimSettingsMaxBytes {
		oldest := c.recency.Back()
		if oldest == nil {
			break
		}
		entry := c.recency.Remove(oldest).(slimSettingsEntry)
		delete(c.entries, entry.key)
		c.bytes -= entry.bytes
	}
}

func parseInboundSummaryProjection(protocol model.Protocol, settings string) *inboundSummaryProjection {
	proj := &inboundSummaryProjection{}
	if inboundSummaryTracksClients(protocol) {
		rawMembers, fallbacks := decodeInboundSummarySettings(settings)
		if (protocol == model.VLESS || protocol == model.Trojan) && len(fallbacks) != 0 {
			proj.fallbackSockets = summaryFallbackSockets(fallbacks)
			for _, listen := range proj.fallbackSockets {
				proj.bytes += 16 + len(listen)
			}
		}
		if len(rawMembers) > 0 {
			members := make([]inboundsummary.FoldedMembership, len(rawMembers))
			bytesEstimate := len(rawMembers) * 48
			for i, m := range rawMembers {
				lower := inboundsummary.FoldEmail(m.Email)
				members[i] = inboundsummary.FoldedMembership{Email: m.Email, LowerEmail: lower, Enabled: m.Enabled}
				bytesEstimate += len(m.Email)
				if lower != m.Email {
					bytesEstimate += len(lower)
				}
			}
			proj.members = members
			proj.bytes += bytesEstimate
		}
	}
	switch protocol {
	case model.Shadowsocks, model.Tunnel, model.Mixed:
		var parsed struct {
			Network        string `json:"network"`
			AllowedNetwork string `json:"allowedNetwork"`
			UDP            bool   `json:"udp"`
		}
		_ = json.Unmarshal([]byte(settings), &parsed)
		switch protocol {
		case model.Shadowsocks:
			proj.network = parsed.Network
		case model.Tunnel:
			proj.network = parsed.AllowedNetwork
		case model.Mixed:
			proj.udpSupported = parsed.UDP
		}
		proj.bytes += len(proj.network) + 32
	}
	if proj.bytes == 0 {
		proj.bytes = 32
	}
	return proj
}

// loadSummaryInboundRows reuses the revision-keyed LRU to return pre-parsed summary projections.
func loadSummaryInboundRows(ctx context.Context, db *gorm.DB, userID int, order string) ([]*model.Inbound, []*inboundSummaryProjection, error) {
	var rows []*model.Inbound
	userRows := db.WithContext(ctx).Model(&model.Inbound{}).Where("user_id = ?", userID)
	if err := userRows.Session(&gorm.Session{}).Omit("Settings").Order(order).Find(&rows).Error; err != nil {
		return nil, nil, err
	}

	projections := make([]*inboundSummaryProjection, len(rows))
	var missing []int
	for i, row := range rows {
		key := slimSettingsKey{db, row.Id, row.SnapshotRevision}
		proj, cachedSlim, ok := cachedSummaryProjection(key)
		if ok {
			projections[i] = proj
			continue
		}
		if cachedSlim != "" {
			proj = parseInboundSummaryProjection(row.Protocol, cachedSlim)
			rememberSummaryProjection(key, proj)
			projections[i] = proj
			continue
		}
		missing = append(missing, row.Id)
	}
	if len(missing) == 0 {
		return rows, projections, nil
	}

	resolvedRows := make(map[int]*model.Inbound, len(missing))
	resolvedProj := make(map[int]*inboundSummaryProjection, len(missing))
	for _, ids := range chunkInts(missing, sqlInChunk) {
		var full []*model.Inbound
		if err := userRows.Session(&gorm.Session{}).Where("id IN ?", ids).Find(&full).Error; err != nil {
			return nil, nil, err
		}
		for _, row := range full {
			// Match the Slim projection even when Summary is the first reader.
			proj := parseInboundSummaryProjection(row.Protocol, slimSettingsClients(row.Settings))
			rememberSummaryProjection(slimSettingsKey{db, row.Id, row.SnapshotRevision}, proj)
			row.Settings = ""
			resolvedRows[row.Id] = row
			resolvedProj[row.Id] = proj
		}
	}

	nextRows := rows[:0]
	nextProj := projections[:0]
	miss := 0
	for i, row := range rows {
		proj := projections[i]
		if miss < len(missing) && row.Id == missing[miss] {
			miss++
			proj = resolvedProj[row.Id]
			row = resolvedRows[row.Id]
		}
		if row != nil {
			nextRows = append(nextRows, row)
			nextProj = append(nextProj, proj)
		}
	}
	return nextRows, nextProj, nil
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
	return slices.Clip(next), nil
}
