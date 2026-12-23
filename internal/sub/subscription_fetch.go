package sub

import (
	"cmp"
	"crypto/sha256"
	"slices"
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

const subscriptionFetchCursorLimit = 256

type subscriptionFetchCursors struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]int
}

type subscriptionFetchObservation struct {
	key        [sha256.Size]byte
	generation uint64
	after      int
	identities []service.SubscriptionFetchIdentity
	omitted    int
}

func subscriptionFetchKey(subID string) [sha256.Size]byte {
	return sha256.Sum256([]byte(subID))
}

func (c *subscriptionFetchCursors) observe(subID string) *subscriptionFetchObservation {
	key := subscriptionFetchKey(subID)
	c.mu.Lock()
	after := c.entries[key]
	c.mu.Unlock()
	return &subscriptionFetchObservation{key: key, generation: database.ConnectionGeneration(), after: after}
}

func (c *subscriptionFetchCursors) advance(o *subscriptionFetchObservation, last int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[o.key] != o.after {
		return
	}
	if c.entries == nil {
		c.entries = make(map[[sha256.Size]byte]int)
	}
	if _, exists := c.entries[o.key]; !exists && len(c.entries) == subscriptionFetchCursorLimit {
		for key := range c.entries {
			delete(c.entries, key)
			break
		}
	}
	c.entries[o.key] = last
}

// Keep the next bounded window in cyclic ID order, even when render order differs.
func (o *subscriptionFetchObservation) add(identity service.SubscriptionFetchIdentity) {
	if o == nil {
		return
	}
	index, exists := slices.BinarySearchFunc(o.identities, identity.ClientID, func(row service.SubscriptionFetchIdentity, id int) int {
		if (row.ClientID <= o.after) != (id <= o.after) {
			if row.ClientID <= o.after {
				return 1
			}
			return -1
		}
		return cmp.Compare(row.ClientID, id)
	})
	if exists {
		return
	}
	if len(o.identities) == service.SubscriptionFetchLimit {
		o.omitted++
		if index == len(o.identities) {
			return
		}
		o.identities = o.identities[:len(o.identities)-1]
	}
	o.identities = slices.Insert(o.identities, index, identity)
}
