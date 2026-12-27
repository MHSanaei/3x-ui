package logger

import (
	"container/list"
	"fmt"
	"sync"
	"time"
)

const (
	DefaultWarningCoalesceInterval = 10 * time.Minute
	DefaultWarningCoalesceMaxKeys  = 1024
	DefaultWarningCoalesceIdleTTL  = time.Hour
)

type WarningCoalescerConfig struct {
	Interval time.Duration
	MaxKeys  int
	IdleTTL  time.Duration
	Now      func() time.Time
}

type coalesceKey struct {
	source  string
	level   string
	message string
}

type coalesceEntry struct {
	key        coalesceKey
	lastEmit   time.Time
	lastSeen   time.Time
	suppressed uint64
}

// WarningCoalescer bounds repeated log messages per (source, level, message) key
// using lazy LRU pruning with no background goroutines or timers.
type WarningCoalescer struct {
	mu       sync.Mutex
	interval time.Duration
	maxKeys  int
	idleTTL  time.Duration
	now      func() time.Time
	entries  map[coalesceKey]*list.Element
	order    *list.List
}

func NewWarningCoalescer(cfg WarningCoalescerConfig) *WarningCoalescer {
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultWarningCoalesceInterval
	}
	maxKeys := cfg.MaxKeys
	if maxKeys <= 0 {
		maxKeys = DefaultWarningCoalesceMaxKeys
	}
	idleTTL := cfg.IdleTTL
	if idleTTL <= 0 {
		idleTTL = DefaultWarningCoalesceIdleTTL
	}
	if idleTTL < interval {
		idleTTL = interval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &WarningCoalescer{
		interval: interval,
		maxKeys:  maxKeys,
		idleTTL:  idleTTL,
		now:      nowFn,
		entries:  make(map[coalesceKey]*list.Element),
		order:    list.New(),
	}
}

// Allow reports whether the message should be emitted now and how many repeats
// were suppressed since the previous emission for the same key.
func (c *WarningCoalescer) Allow(source, level, message string) (emit bool, suppressed uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	c.pruneExpiredLocked(now)

	key := coalesceKey{source: source, level: level, message: message}
	if elem, ok := c.entries[key]; ok {
		entry := elem.Value.(*coalesceEntry)
		c.order.MoveToFront(elem)
		entry.lastSeen = now
		// Emit on backward clock jumps so a clock correction cannot wedge suppression.
		if now.Before(entry.lastEmit) || now.Sub(entry.lastEmit) >= c.interval {
			suppressed = entry.suppressed
			entry.suppressed = 0
			entry.lastEmit = now
			return true, suppressed
		}
		entry.suppressed++
		return false, 0
	}

	for len(c.entries) >= c.maxKeys {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.removeElementLocked(oldest)
	}

	entry := &coalesceEntry{
		key:      key,
		lastEmit: now,
		lastSeen: now,
	}
	c.entries[key] = c.order.PushFront(entry)
	return true, 0
}

func (c *WarningCoalescer) pruneExpiredLocked(now time.Time) {
	for {
		oldest := c.order.Back()
		if oldest == nil {
			return
		}
		entry := oldest.Value.(*coalesceEntry)
		if now.Sub(entry.lastSeen) < c.idleTTL {
			return
		}
		c.removeElementLocked(oldest)
	}
}

func (c *WarningCoalescer) removeElementLocked(elem *list.Element) {
	entry := elem.Value.(*coalesceEntry)
	delete(c.entries, entry.key)
	c.order.Remove(elem)
}

func FormatCoalescedWarning(message string, suppressed uint64) string {
	switch suppressed {
	case 0:
		return message
	case 1:
		return message + " (suppressed 1 repeat)"
	default:
		return fmt.Sprintf("%s (suppressed %d repeats)", message, suppressed)
	}
}
