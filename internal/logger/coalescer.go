package logger

import (
	"container/list"
	"fmt"
	"sync"
	"time"
)

const (
	warningCoalesceInterval = 10 * time.Minute
	warningCoalesceMaxKeys  = 1024
	warningCoalesceIdleTTL  = time.Hour
)

type coalesceEntry struct {
	message    string
	lastEmit   time.Time
	lastSeen   time.Time
	suppressed uint64
}

// WarningCoalescer bounds repeated warning messages using lazy LRU pruning
// with no background goroutines or timers.
type WarningCoalescer struct {
	mu       sync.Mutex
	interval time.Duration
	maxKeys  int
	idleTTL  time.Duration
	entries  map[string]*list.Element
	order    *list.List
}

func NewWarningCoalescer() *WarningCoalescer {
	return newWarningCoalescer(warningCoalesceInterval, warningCoalesceMaxKeys, warningCoalesceIdleTTL)
}

func newWarningCoalescer(interval time.Duration, maxKeys int, idleTTL time.Duration) *WarningCoalescer {
	return &WarningCoalescer{
		interval: interval,
		maxKeys:  maxKeys,
		idleTTL:  idleTTL,
		entries:  make(map[string]*list.Element),
		order:    list.New(),
	}
}

// Allow reports whether message should be emitted at now and how many repeats
// were suppressed since its previous emission.
func (c *WarningCoalescer) Allow(message string, now time.Time) (emit bool, suppressed uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.pruneExpiredLocked(now)

	if elem, ok := c.entries[message]; ok {
		entry := elem.Value.(*coalesceEntry)
		c.order.MoveToFront(elem)
		entry.lastSeen = now
		if now.Sub(entry.lastEmit) >= c.interval {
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
		message:  message,
		lastEmit: now,
		lastSeen: now,
	}
	c.entries[message] = c.order.PushFront(entry)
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
	delete(c.entries, entry.message)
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
