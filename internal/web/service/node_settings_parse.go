package service

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// maxExactJSONInt64 is the largest integer magnitude IEEE-754 float64 represents exactly.
// Values beyond it fall back to jsonClientInt64 so float64 rounding matches legacy parsing.
const maxExactJSONInt64 = int64(1) << 53

type parsedSettingsMeta struct {
	email      string
	subID      string
	expiryTime int64
	// mayHaveExpiry is conservative when a typed zero could mean an omitted key.
	mayHaveExpiry bool
	enable        bool
	ok            bool
}

type parsedSettingsRaw struct {
	ok              bool
	hasClientsAlias bool
	meta            []parsedSettingsMeta
}

// parsedNodeSettings holds immutable per-attempt views of one inbound settings string.
// Both raw rewrite metadata and typed clients are decoded once per pinned settings blob.
type parsedNodeSettings struct {
	loaded         bool
	raw            parsedSettingsRaw
	clients        []model.Client
	clientsErr     error
	attachedLoaded bool
	attached       map[string]struct{}
	attachedKnown  bool
}

type settingsCacheKey struct {
	n    int
	head string
	tail string
}

func makeSettingsCacheKey(raw string) settingsCacheKey {
	n := len(raw)
	if n <= 192 {
		return settingsCacheKey{n: n, head: raw}
	}
	return settingsCacheKey{n: n, head: raw[:128], tail: raw[n-64:]}
}

type cachedSettingsEntry struct {
	raw    string
	parsed parsedNodeSettings
}

// nodeSettingsCache caches immutable views of pinned settings strings for one merge attempt.
// Keys hash only bounded prefix/suffix slices and compare exact strings in O(1) when shared.
type nodeSettingsCache struct {
	restrictPinned bool
	buckets        map[settingsCacheKey][]*cachedSettingsEntry
}

func (c *nodeSettingsCache) find(raw string) *cachedSettingsEntry {
	if c == nil || len(c.buckets) == 0 {
		return nil
	}
	for _, e := range c.buckets[makeSettingsCacheKey(raw)] {
		if e.raw == raw {
			return e
		}
	}
	return nil
}

func (c *nodeSettingsCache) pin(raw string) {
	if c == nil {
		return
	}
	c.restrictPinned = true
	if c.find(raw) != nil {
		return
	}
	if c.buckets == nil {
		c.buckets = make(map[settingsCacheKey][]*cachedSettingsEntry)
	}
	k := makeSettingsCacheKey(raw)
	c.buckets[k] = append(c.buckets[k], &cachedSettingsEntry{raw: raw})
}

func (c *nodeSettingsCache) retainInbounds(inbounds []*model.Inbound) {
	if c == nil || len(c.buckets) == 0 {
		return
	}
	next := make(map[settingsCacheKey][]*cachedSettingsEntry, len(inbounds))
	for _, ib := range inbounds {
		if ib == nil {
			continue
		}
		e := c.find(ib.Settings)
		if e == nil {
			e = &cachedSettingsEntry{raw: ib.Settings}
		}
		k := makeSettingsCacheKey(ib.Settings)
		if !slices.Contains(next[k], e) {
			next[k] = append(next[k], e)
		}
	}
	c.restrictPinned = true
	c.buckets = next
}

func (c *nodeSettingsCache) clear() {
	if c == nil {
		return
	}
	c.restrictPinned = false
	c.buckets = nil
}

// compactForPostCommit drops raw metadata and full client slices before commit, keeping
// only lightweight attached-email sets needed to validate a cacheable structural miss.
func (c *nodeSettingsCache) compactForPostCommit(keepAttached bool) {
	if c == nil {
		return
	}
	if !keepAttached {
		c.clear()
		return
	}
	for _, bucket := range c.buckets {
		for _, e := range bucket {
			p := &e.parsed
			if !p.attachedLoaded && p.loaded {
				p.attachedLoaded = true
				if p.clientsErr == nil {
					emails := make(map[string]struct{}, len(p.clients))
					for i := range p.clients {
						emails[strings.ToLower(p.clients[i].Email)] = struct{}{}
					}
					p.attached = emails
					p.attachedKnown = true
				}
			}
			p.loaded = false
			p.raw = parsedSettingsRaw{}
			p.clients = nil
		}
	}
}

func (c *nodeSettingsCache) entry(raw string) *parsedNodeSettings {
	if c == nil {
		return nil
	}
	if e := c.find(raw); e != nil {
		return &e.parsed
	}
	if c.restrictPinned {
		return nil
	}
	if c.buckets == nil {
		c.buckets = make(map[settingsCacheKey][]*cachedSettingsEntry)
	}
	e := &cachedSettingsEntry{raw: raw}
	k := makeSettingsCacheKey(raw)
	c.buckets[k] = append(c.buckets[k], e)
	return &e.parsed
}

func parseSingleSettingsMeta(entry json.RawMessage) parsedSettingsMeta {
	sc, ok := readSettingsClient(entry)
	if !ok {
		return parsedSettingsMeta{}
	}
	var subID string
	_ = json.Unmarshal(sc.SubID, &subID)
	exp, hasExp := jsonClientInt64(sc.ExpiryTime)
	var enable bool
	_ = json.Unmarshal(sc.Enable, &enable)
	return parsedSettingsMeta{
		email:         sc.Email,
		subID:         subID,
		expiryTime:    exp,
		mayHaveExpiry: hasExp,
		enable:        enable,
		ok:            true,
	}
}

func parseRawSettingsMeta(entries []json.RawMessage) []parsedSettingsMeta {
	meta := make([]parsedSettingsMeta, len(entries))
	for i, entry := range entries {
		meta[i] = parseSingleSettingsMeta(entry)
	}
	return meta
}

func parseRawSettings(settings string) parsedSettingsRaw {
	members, entries, ok := splitSettingsClients(settings)
	if !ok {
		return parsedSettingsRaw{}
	}
	hasAlias := false
	for k := range members {
		if k != "clients" && strings.EqualFold(k, "clients") {
			hasAlias = true
			break
		}
	}
	return parsedSettingsRaw{ok: true, hasClientsAlias: hasAlias, meta: parseRawSettingsMeta(entries)}
}

var jsonNullToken = []byte("null")

func (p *parsedNodeSettings) load(settings string) {
	if p.loaded {
		return
	}
	p.loaded = true
	members, entries, ok := splitSettingsClients(settings)
	if !ok {
		p.clients, p.clientsErr = ParseInboundSettingsClients(settings)
		return
	}
	hasAlias := false
	for k := range members {
		if k != "clients" && strings.EqualFold(k, "clients") {
			hasAlias = true
			break
		}
	}
	p.raw.ok = true
	p.raw.hasClientsAlias = hasAlias
	if len(entries) == 0 {
		if hasAlias {
			p.clients, p.clientsErr = ParseInboundSettingsClients(settings)
		}
		return
	}
	if hasAlias {
		p.raw.meta = parseRawSettingsMeta(entries)
		p.clients, p.clientsErr = ParseInboundSettingsClients(settings)
		return
	}

	clients := make([]model.Client, len(entries))
	meta := make([]parsedSettingsMeta, len(entries))
	var firstErr error
	for i, entry := range entries {
		isObj := len(entry) > 0 && entry[0] == '{'
		err := json.Unmarshal(entry, &clients[i])
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if !isObj {
			continue
		}
		if err != nil || bytes.Contains(entry, jsonNullToken) ||
			clients[i].ExpiryTime > maxExactJSONInt64 || clients[i].ExpiryTime < -maxExactJSONInt64 {
			meta[i] = parseSingleSettingsMeta(entry)
			continue
		}
		// A typed zero leaves presence unknown. Rewrites must verify the raw field.
		meta[i] = parsedSettingsMeta{
			email:         clients[i].Email,
			subID:         clients[i].SubID,
			expiryTime:    clients[i].ExpiryTime,
			mayHaveExpiry: true,
			enable:        clients[i].Enable,
			ok:            true,
		}
	}
	p.raw.meta = meta
	if firstErr != nil {
		p.clients, p.clientsErr = ParseInboundSettingsClients(settings)
	} else {
		p.clients = clients
	}
}

func (c *nodeSettingsCache) rawMeta(settings string) parsedSettingsRaw {
	p := c.entry(settings)
	if p == nil {
		return parseRawSettings(settings)
	}
	p.load(settings)
	return p.raw
}

func (c *nodeSettingsCache) typed(settings string) ([]model.Client, error) {
	p := c.entry(settings)
	if p == nil {
		return ParseInboundSettingsClients(settings)
	}
	p.load(settings)
	return p.clients, p.clientsErr
}

// entryClients returns the decoded client slice only when typed parsing selected
// the exact same "clients" array as splitSettingsClients without error.
func (c *nodeSettingsCache) entryClients(settings string) []model.Client {
	p := c.entry(settings)
	if p == nil || !p.loaded || !p.raw.ok || p.raw.hasClientsAlias || p.clientsErr != nil {
		return nil
	}
	return p.clients
}

func (c *nodeSettingsCache) clients(settings string) ([]model.Client, error) {
	clients, err := c.typed(settings)
	if err != nil {
		return nil, err
	}
	if len(clients) == 0 {
		return nil, nil
	}
	return slices.Clone(clients), nil
}

func (c *nodeSettingsCache) hasClients(settings string) (bool, error) {
	clients, err := c.typed(settings)
	if err != nil {
		return false, err
	}
	return len(clients) > 0, nil
}

func (c *nodeSettingsCache) addClientEmails(settings string, dst map[string]struct{}) {
	clients, err := c.typed(settings)
	if err != nil {
		return
	}
	for i := range clients {
		dst[clients[i].Email] = struct{}{}
	}
}

func (c *nodeSettingsCache) attachedEmails(settings string) (map[string]struct{}, bool) {
	if p := c.entry(settings); p != nil && p.attachedLoaded {
		if !p.attachedKnown {
			return nil, false
		}
		return maps.Clone(p.attached), true
	}
	clients, err := c.typed(settings)
	if err != nil {
		return nil, false
	}
	emails := make(map[string]struct{}, len(clients))
	for i := range clients {
		emails[strings.ToLower(clients[i].Email)] = struct{}{}
	}
	return emails, true
}
