package service

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const settingCacheTTL = 5 * time.Second

type settingCacheEntry struct {
	value     string
	found     bool
	expiresAt time.Time
}

type settingCacheStore struct {
	mu         sync.RWMutex
	db         *gorm.DB
	generation uint64
	entries    map[string]settingCacheEntry
	group      singleflight.Group
}

var settingsCache = &settingCacheStore{
	entries: make(map[string]settingCacheEntry),
}

func init() {
	database.RegisterInitHook(settingsCache.installWriteHooks)
}

func stmtTable(tx *gorm.DB) string {
	if tx == nil || tx.Statement == nil {
		return ""
	}
	if tx.Statement.Table != "" {
		return tx.Statement.Table
	}
	if tx.Statement.Schema != nil {
		return tx.Statement.Schema.Table
	}
	return ""
}

// InvalidateSettingsCache clears all cached settings rows.
func InvalidateSettingsCache() {
	settingsCache.invalidateAll()
}

// InvalidateSettingKey evicts a single setting key from the cache.
func InvalidateSettingKey(key string) {
	settingsCache.invalidateKey(key)
}

func (c *settingCacheStore) invalidateAll() {
	c.mu.Lock()
	c.generation++
	clear(c.entries)
	c.mu.Unlock()
}

func (c *settingCacheStore) invalidateKey(key string) {
	c.mu.Lock()
	c.generation++
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *settingCacheStore) invalidateIfDB(d *gorm.DB) {
	c.mu.Lock()
	if c.db == d {
		c.generation++
		clear(c.entries)
	}
	c.mu.Unlock()
}

func (c *settingCacheStore) installWriteHooks(d *gorm.DB) error {
	if d == nil {
		return nil
	}
	cb := func(tx *gorm.DB) {
		if stmtTable(tx) == "settings" {
			c.invalidateIfDB(d)
		}
	}
	onRaw := func(tx *gorm.DB) {
		if tx == nil || tx.Statement == nil {
			return
		}
		sqlStr := strings.ToLower(tx.Statement.SQL.String())
		if strings.Contains(sqlStr, "settings") &&
			(strings.Contains(sqlStr, "update ") || strings.Contains(sqlStr, "delete ") ||
				strings.Contains(sqlStr, "insert ") || strings.Contains(sqlStr, "replace ")) {
			c.invalidateIfDB(d)
		}
	}
	if err := d.Callback().Create().After("gorm:create").Register("service:setting_cache_create", cb); err != nil {
		return err
	}
	if err := d.Callback().Update().After("gorm:update").Register("service:setting_cache_update", cb); err != nil {
		return err
	}
	if err := d.Callback().Delete().After("gorm:delete").Register("service:setting_cache_delete", cb); err != nil {
		return err
	}
	if err := d.Callback().Raw().After("gorm:raw").Register("service:setting_cache_raw", onRaw); err != nil {
		return err
	}
	c.mu.Lock()
	c.db = d
	c.generation++
	clear(c.entries)
	c.mu.Unlock()
	return nil
}

func (c *settingCacheStore) lookup(db *gorm.DB, key string, now time.Time) (settingCacheEntry, uint64, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	gen := c.generation
	if c.db != db {
		return settingCacheEntry{}, gen, false
	}
	entry, ok := c.entries[key]
	if !ok || !now.Before(entry.expiresAt) {
		return settingCacheEntry{}, gen, false
	}
	return entry, gen, true
}

func (c *settingCacheStore) get(db *gorm.DB, key string) (string, bool, error) {
	if db == nil {
		return "", false, gorm.ErrInvalidDB
	}
	entry, sfGen, ok := c.lookup(db, key, time.Now())
	if ok {
		return entry.value, entry.found, nil
	}
	sfKey := fmt.Sprintf("%p:%d:%s", db, sfGen, key)
	v, err, _ := c.group.Do(sfKey, func() (any, error) {
		if entry, _, ok := c.lookup(db, key, time.Now()); ok {
			return entry, nil
		}
		c.mu.RLock()
		gen := c.generation
		bound := c.db == db
		c.mu.RUnlock()

		var row model.Setting
		err := db.Model(model.Setting{}).Where("key = ?", key).First(&row).Error
		var loaded settingCacheEntry
		if err == nil {
			loaded = settingCacheEntry{
				value:     row.Value,
				found:     true,
				expiresAt: time.Now().Add(settingCacheTTL),
			}
		} else if database.IsNotFound(err) {
			loaded = settingCacheEntry{
				found:     false,
				expiresAt: time.Now().Add(settingCacheTTL),
			}
		} else {
			return settingCacheEntry{}, err
		}

		if bound {
			c.mu.Lock()
			if c.db == db && gen == c.generation {
				c.entries[key] = loaded
			}
			c.mu.Unlock()
		}
		return loaded, nil
	})
	if err != nil {
		return "", false, err
	}
	res := v.(settingCacheEntry)
	return res.value, res.found, nil
}
