package service

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-json"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const inboundMetaCacheTTL = 10 * time.Second

// InboundMeta stores inbound metadata and settings with "clients" stripped so
// link generation and tunnel checks skip reading multi-megabyte client arrays.
type InboundMeta struct {
	SnapshotRevision      string
	Id                    int
	UserId                int
	Up                    int64
	Down                  int64
	Total                 int64
	Remark                string
	SubSortIndex          int
	ExcludeFromSub        bool
	Enable                bool
	ExpiryTime            int64
	TrafficReset          string
	TrafficResetDay       int
	TrafficResetZone      string
	LastTrafficResetTime  int64
	PreserveClientTraffic *bool
	Listen                string
	Port                  int
	Protocol              model.Protocol
	StreamSettings        string
	Tag                   string
	Sniffing              string
	NodeID                *int
	ShareAddrStrategy     string
	ShareAddr             string
	DisableFlow           bool
	OriginNodeGuid        string
	SettingsNoClients     string
}

// ToInboundShell returns a fresh *model.Inbound with client-stripped Settings.
func (m *InboundMeta) ToInboundShell() *model.Inbound {
	if m == nil {
		return nil
	}
	var nodeID *int
	if m.NodeID != nil {
		v := *m.NodeID
		nodeID = &v
	}
	var preserve *bool
	if m.PreserveClientTraffic != nil {
		v := *m.PreserveClientTraffic
		preserve = &v
	}
	return &model.Inbound{
		SnapshotRevision:      m.SnapshotRevision,
		Id:                    m.Id,
		UserId:                m.UserId,
		Up:                    m.Up,
		Down:                  m.Down,
		Total:                 m.Total,
		Remark:                m.Remark,
		SubSortIndex:          m.SubSortIndex,
		ExcludeFromSub:        m.ExcludeFromSub,
		Enable:                m.Enable,
		ExpiryTime:            m.ExpiryTime,
		TrafficReset:          m.TrafficReset,
		TrafficResetDay:       m.TrafficResetDay,
		TrafficResetZone:      m.TrafficResetZone,
		LastTrafficResetTime:  m.LastTrafficResetTime,
		PreserveClientTraffic: preserve,
		Listen:                m.Listen,
		Port:                  m.Port,
		Protocol:              m.Protocol,
		Settings:              m.SettingsNoClients,
		StreamSettings:        m.StreamSettings,
		Tag:                   m.Tag,
		Sniffing:              m.Sniffing,
		NodeID:                nodeID,
		ShareAddrStrategy:     m.ShareAddrStrategy,
		ShareAddr:             m.ShareAddr,
		DisableFlow:           m.DisableFlow,
		OriginNodeGuid:        m.OriginNodeGuid,
	}
}

type inboundMetaCacheEntry struct {
	meta      *InboundMeta
	expiresAt time.Time
}

type inboundMetaCacheStore struct {
	mu         sync.RWMutex
	db         *gorm.DB
	generation uint64
	entries    map[int]inboundMetaCacheEntry
	group      singleflight.Group
}

var inboundMetaCache = &inboundMetaCacheStore{
	entries: make(map[int]inboundMetaCacheEntry),
}

func init() {
	database.RegisterInitHook(inboundMetaCache.installWriteHooks)
	RegisterSubDataInvalidator(InvalidateAllInboundMeta)
}

// InvalidateInboundMeta evicts a single inbound from the metadata cache.
func InvalidateInboundMeta(id int) {
	inboundMetaCache.mu.Lock()
	inboundMetaCache.generation++
	delete(inboundMetaCache.entries, id)
	inboundMetaCache.mu.Unlock()
}

// InvalidateAllInboundMeta clears all cached inbound metadata entries.
func InvalidateAllInboundMeta() {
	inboundMetaCache.mu.Lock()
	inboundMetaCache.generation++
	clear(inboundMetaCache.entries)
	inboundMetaCache.mu.Unlock()
}

func (c *inboundMetaCacheStore) invalidateIfDB(d *gorm.DB) {
	c.mu.Lock()
	if c.db == d {
		c.generation++
		clear(c.entries)
	}
	c.mu.Unlock()
}

func isInboundMetaIgnorableCol(col string) bool {
	switch col {
	case "last_traffic_reset_time", "up", "down", "all_time":
		return true
	default:
		return false
	}
}

// GORM Save populates Selects with "*" and uses a struct Dest, so both always invalidate.
func isInboundMetaIgnorableUpdate(stmt *gorm.Statement) bool {
	m, ok := stmt.Dest.(map[string]any)
	if !ok || len(m) == 0 {
		return false
	}
	for _, sel := range stmt.Selects {
		if sel == "*" || !isInboundMetaIgnorableCol(sel) {
			return false
		}
	}
	for k := range m {
		if !isInboundMetaIgnorableCol(k) {
			return false
		}
	}
	return true
}

func (c *inboundMetaCacheStore) installWriteHooks(d *gorm.DB) error {
	if d == nil {
		return nil
	}
	onMutate := func(tx *gorm.DB) {
		if stmtTable(tx) == "inbounds" {
			c.invalidateIfDB(d)
		}
	}
	onUpdate := func(tx *gorm.DB) {
		if stmtTable(tx) != "inbounds" {
			return
		}
		if isInboundMetaIgnorableUpdate(tx.Statement) {
			return
		}
		c.invalidateIfDB(d)
	}
	onRaw := func(tx *gorm.DB) {
		if tx == nil || tx.Statement == nil {
			return
		}
		sqlStr := strings.ToLower(tx.Statement.SQL.String())
		if strings.Contains(sqlStr, "inbounds") &&
			(strings.Contains(sqlStr, "update ") || strings.Contains(sqlStr, "delete ") ||
				strings.Contains(sqlStr, "insert ") || strings.Contains(sqlStr, "replace ")) {
			c.invalidateIfDB(d)
		}
	}
	if err := d.Callback().Create().After("gorm:create").Register("service:inbound_meta_create", onMutate); err != nil {
		return err
	}
	if err := d.Callback().Update().After("gorm:update").Register("service:inbound_meta_update", onUpdate); err != nil {
		return err
	}
	if err := d.Callback().Delete().After("gorm:delete").Register("service:inbound_meta_delete", onMutate); err != nil {
		return err
	}
	if err := d.Callback().Raw().After("gorm:raw").Register("service:inbound_meta_raw", onRaw); err != nil {
		return err
	}
	c.mu.Lock()
	c.db = d
	c.generation++
	clear(c.entries)
	c.mu.Unlock()
	return nil
}

// StripClientsFromSettings drops the top-level clients array from inbound settings JSON.
// Shared with subscription caching so both caches transform settings identically.
func StripClientsFromSettings(settings string) string {
	var shallow map[string]json.RawMessage
	if err := json.Unmarshal([]byte(settings), &shallow); err != nil {
		return settings
	}
	if _, ok := shallow["clients"]; !ok {
		return settings
	}
	delete(shallow, "clients")
	out, err := json.Marshal(shallow)
	if err != nil {
		return settings
	}
	return string(out)
}

func inboundToMeta(ib *model.Inbound) *InboundMeta {
	if ib == nil {
		return nil
	}
	var nodeID *int
	if ib.NodeID != nil {
		v := *ib.NodeID
		nodeID = &v
	}
	var preserve *bool
	if ib.PreserveClientTraffic != nil {
		v := *ib.PreserveClientTraffic
		preserve = &v
	}
	return &InboundMeta{
		SnapshotRevision:      ib.SnapshotRevision,
		Id:                    ib.Id,
		UserId:                ib.UserId,
		Up:                    ib.Up,
		Down:                  ib.Down,
		Total:                 ib.Total,
		Remark:                ib.Remark,
		SubSortIndex:          ib.SubSortIndex,
		ExcludeFromSub:        ib.ExcludeFromSub,
		Enable:                ib.Enable,
		ExpiryTime:            ib.ExpiryTime,
		TrafficReset:          ib.TrafficReset,
		TrafficResetDay:       ib.TrafficResetDay,
		TrafficResetZone:      ib.TrafficResetZone,
		LastTrafficResetTime:  ib.LastTrafficResetTime,
		PreserveClientTraffic: preserve,
		Listen:                ib.Listen,
		Port:                  ib.Port,
		Protocol:              ib.Protocol,
		StreamSettings:        ib.StreamSettings,
		Tag:                   ib.Tag,
		Sniffing:              ib.Sniffing,
		NodeID:                nodeID,
		ShareAddrStrategy:     ib.ShareAddrStrategy,
		ShareAddr:             ib.ShareAddr,
		DisableFlow:           ib.DisableFlow,
		OriginNodeGuid:        ib.OriginNodeGuid,
		SettingsNoClients:     StripClientsFromSettings(ib.Settings),
	}
}

func (c *inboundMetaCacheStore) lookupBatch(db *gorm.DB, ids []int, now time.Time) (map[int]*InboundMeta, []int, uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	gen := c.generation
	hits := make(map[int]*InboundMeta, len(ids))
	var misses []int
	if c.db != db {
		misses = append([]int(nil), ids...)
		return hits, misses, gen
	}
	for _, id := range ids {
		entry, ok := c.entries[id]
		if ok && now.Before(entry.expiresAt) {
			hits[id] = entry.meta
		} else {
			misses = append(misses, id)
		}
	}
	return hits, misses, gen
}

// GetInboundMetaBatch returns cached InboundMeta for all requested inbound IDs,
// loading misses in one batched query coalesced via singleflight.
func (s *InboundService) GetInboundMetaBatch(ids []int) (map[int]*InboundMeta, map[int]error) {
	out := make(map[int]*InboundMeta, len(ids))
	errs := make(map[int]error)
	if len(ids) == 0 {
		return out, errs
	}
	db := database.GetDB()
	if db == nil {
		for _, id := range ids {
			errs[id] = gorm.ErrInvalidDB
		}
		return out, errs
	}

	unique := uniqueInts(ids)
	hits, misses, sfGen := inboundMetaCache.lookupBatch(db, unique, time.Now())
	for id, m := range hits {
		out[id] = m
	}
	if len(misses) == 0 {
		return out, errs
	}

	sortedMisses := append([]int(nil), misses...)
	sort.Ints(sortedMisses)
	var keyParts strings.Builder
	fmt.Fprintf(&keyParts, "%p:%d:", db, sfGen)
	for i, id := range sortedMisses {
		if i > 0 {
			keyParts.WriteByte(',')
		}
		keyParts.WriteString(strconv.Itoa(id))
	}

	v, err, _ := inboundMetaCache.group.Do(keyParts.String(), func() (any, error) {
		inboundMetaCache.mu.RLock()
		gen := inboundMetaCache.generation
		bound := inboundMetaCache.db == db
		inboundMetaCache.mu.RUnlock()

		loaded := make(map[int]*InboundMeta, len(sortedMisses))
		for _, batch := range chunkInts(sortedMisses, sqlInChunk) {
			var rows []model.Inbound
			if err := db.Model(&model.Inbound{}).Where("id IN ?", batch).Find(&rows).Error; err != nil {
				return nil, err
			}
			for i := range rows {
				loaded[rows[i].Id] = inboundToMeta(&rows[i])
			}
		}

		if bound {
			expires := time.Now().Add(inboundMetaCacheTTL)
			inboundMetaCache.mu.Lock()
			if inboundMetaCache.db == db && gen == inboundMetaCache.generation {
				for id, m := range loaded {
					inboundMetaCache.entries[id] = inboundMetaCacheEntry{meta: m, expiresAt: expires}
				}
			}
			inboundMetaCache.mu.Unlock()
		}
		return loaded, nil
	})
	if err != nil {
		for _, id := range misses {
			errs[id] = err
		}
		return out, errs
	}
	loaded := v.(map[int]*InboundMeta)
	for _, id := range misses {
		if m, ok := loaded[id]; ok {
			out[id] = m
		} else {
			errs[id] = fmt.Errorf("%w: inbound %d", gorm.ErrRecordNotFound, id)
		}
	}
	return out, errs
}
