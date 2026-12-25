package sub

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

var errInboundSettingsLoadCanceled = errors.New("inbound settings load canceled")

// Subscription apps poll on multi-minute intervals, so inbound settings at most this old read the
// same as fresh ones; panel edits purge them at once.
const settingsCacheTTL = 10 * time.Second

// inboundSettingsCache keeps each inbound's settings without its clients array for subscription
// bodies, so every subscriber of a large inbound shares one small copy instead of the whole blob.
type inboundSettingsCache struct {
	ttl   time.Duration
	now   func() time.Time
	group singleflight.Group

	mu         sync.Mutex
	generation uint64
	entries    map[int]settingsEntry
}

type settingsEntry struct {
	settings  string
	expiresAt time.Time
}

func newInboundSettingsCache(ttl time.Duration) *inboundSettingsCache {
	return &inboundSettingsCache{ttl: ttl, now: time.Now, entries: map[int]settingsEntry{}}
}

// settingsForContext shares one load per inbound while each waiter selects its
// own cancellation; a canceled leader cannot turn into a terminal error for live waiters.
func (c *inboundSettingsCache) settingsForContext(ctx context.Context, inboundId int, load func(context.Context) (string, error)) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if settings, ok := c.lookup(inboundId); ok {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return settings, nil
		}
		ch := c.group.DoChan(strconv.Itoa(inboundId), func() (any, error) {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("%w: %w", errInboundSettingsLoadCanceled, err)
			}
			if settings, ok := c.lookup(inboundId); ok {
				return settings, nil
			}
			c.mu.Lock()
			generation := c.generation
			c.mu.Unlock()
			raw, err := load(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil, fmt.Errorf("%w: %w", errInboundSettingsLoadCanceled, err)
				}
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("%w: %w", errInboundSettingsLoadCanceled, err)
			}
			settings := service.StripClientsFromSettings(raw)
			c.mu.Lock()
			defer c.mu.Unlock()
			// A purge during the load means the row may have changed under it; serve it, never keep it.
			if generation == c.generation {
				c.entries[inboundId] = settingsEntry{settings: settings, expiresAt: c.now().Add(c.ttl)}
			}
			return settings, nil
		})
		select {
		case res := <-ch:
			if res.Err != nil {
				if errors.Is(res.Err, errInboundSettingsLoadCanceled) {
					if err := ctx.Err(); err != nil {
						return "", err
					}
					continue
				}
				return "", res.Err
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return res.Val.(string), nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// settingsFor returns the inbound's client-less settings, loading them at most once per TTL window
// even when concurrent requests miss together.
func (c *inboundSettingsCache) settingsFor(inboundId int, load func() (string, error)) (string, error) {
	if settings, ok := c.lookup(inboundId); ok {
		return settings, nil
	}
	v, err, _ := c.group.Do(strconv.Itoa(inboundId), func() (any, error) {
		if settings, ok := c.lookup(inboundId); ok {
			return settings, nil
		}
		c.mu.Lock()
		generation := c.generation
		c.mu.Unlock()
		raw, err := load()
		if err != nil {
			return "", err
		}
		settings := service.StripClientsFromSettings(raw)
		c.mu.Lock()
		defer c.mu.Unlock()
		// A purge during the load means the row may have changed under it; serve it, never keep it.
		if generation == c.generation {
			c.entries[inboundId] = settingsEntry{settings: settings, expiresAt: c.now().Add(c.ttl)}
		}
		return settings, nil
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

func (c *inboundSettingsCache) lookup(inboundId int) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[inboundId]
	if !ok || !c.now().Before(entry.expiresAt) {
		return "", false
	}
	return entry.settings, true
}

// purgeAll drops every entry after a panel mutation, so an edit reaches the next fetch.
func (c *inboundSettingsCache) purgeAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	clear(c.entries)
}
