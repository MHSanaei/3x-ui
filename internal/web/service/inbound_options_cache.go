package service

import (
	"container/list"
	"sync"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
)

const inboundOptionHintsMaxEntries = 2048

// inboundOptionHints is what an InboundOption derives from an inbound's settings
// and stream settings. It keeps no client entry and no private key.
type inboundOptionHints struct {
	network        string
	security       string
	tlsServerName  string
	tlsFlowCapable bool
	ssMethod       string
	mtprotoDomain  string
	tuicServer     *tuic.TuicServerSettings
}

func deriveInboundOptionHints(protocol, streamSettings, settings string) inboundOptionHints {
	network, security := inboundStreamHints(protocol, streamSettings, settings)
	return inboundOptionHints{
		network:        network,
		security:       security,
		tlsServerName:  inboundTlsServerName(streamSettings),
		tlsFlowCapable: inboundCanEnableTlsFlow(protocol, streamSettings, settings),
		ssMethod:       inboundShadowsocksMethod(protocol, settings),
		mtprotoDomain:  inboundMtprotoDomain(protocol, settings),
		tuicServer:     inboundTuicServer(protocol, settings),
	}
}

// The server block is handed out as a copy, so a caller editing its response
// cannot change what the next request is served.
func (h inboundOptionHints) tuicServerCopy() *tuic.TuicServerSettings {
	if h.tuicServer == nil {
		return nil
	}
	copied := *h.tuicServer
	return &copied
}

type inboundOptionHintsKey struct {
	db       *gorm.DB
	id       int
	revision string
}

type inboundOptionHintsEntry struct {
	key   inboundOptionHintsKey
	hints inboundOptionHints
}

var inboundOptionHintsCache = struct {
	sync.Mutex
	recency list.List
	entries map[inboundOptionHintsKey]*list.Element
}{entries: make(map[inboundOptionHintsKey]*list.Element)}

func cachedInboundOptionHints(key inboundOptionHintsKey) (inboundOptionHints, bool) {
	if key.revision == "" {
		return inboundOptionHints{}, false
	}
	c := &inboundOptionHintsCache
	c.Lock()
	defer c.Unlock()
	entry := c.entries[key]
	if entry == nil {
		return inboundOptionHints{}, false
	}
	c.recency.MoveToFront(entry)
	return entry.Value.(inboundOptionHintsEntry).hints, true
}

func rememberInboundOptionHints(key inboundOptionHintsKey, hints inboundOptionHints) {
	if key.revision == "" {
		return
	}
	c := &inboundOptionHintsCache
	c.Lock()
	defer c.Unlock()
	if entry := c.entries[key]; entry != nil {
		c.recency.MoveToFront(entry)
		return
	}
	c.entries[key] = c.recency.PushFront(inboundOptionHintsEntry{key, hints})
	for len(c.entries) > inboundOptionHintsMaxEntries {
		oldest := c.recency.Remove(c.recency.Back()).(inboundOptionHintsEntry)
		delete(c.entries, oldest.key)
	}
}
