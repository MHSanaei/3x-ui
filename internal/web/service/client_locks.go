package service

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

// Short-lived tombstone of just-deleted client emails so that a node snapshot
// arriving between delete and node-side processing doesn't resurrect them.
var (
	recentlyDeletedMu sync.Mutex
	recentlyDeleted   = map[string]time.Time{}
)

const deleteTombstoneTTL = 90 * time.Second

var (
	inboundMutationLocksMu sync.Mutex
	inboundMutationLocks   = map[int]*inboundMutationLock{}
)

type inboundMutationLock struct {
	sync.Mutex
	orphanOffset int
}

func lockInbound(inboundId int) *inboundMutationLock {
	inboundMutationLocksMu.Lock()
	m, ok := inboundMutationLocks[inboundId]
	if !ok {
		m = &inboundMutationLock{}
		inboundMutationLocks[inboundId] = m
	}
	inboundMutationLocksMu.Unlock()
	m.Lock()
	return m
}

// lockInboundsSorted locks unique inbound IDs in ascending order to prevent
// deadlocks across concurrent multi-inbound operations.
func lockInboundsSorted(inboundIds []int) func() {
	_, unlock := lockInboundsSortedWithLocks(inboundIds)
	return unlock
}

// Hold the locks from the database read through local runtime delivery.
// Release may also be called before a fallback that reacquires the locks.
func lockInboundsSortedWithLocks(inboundIds []int) (map[int]*inboundMutationLock, func()) {
	if len(inboundIds) == 0 {
		return nil, func() {}
	}
	ids := uniqueInts(inboundIds)
	slices.Sort(ids)
	locks := make([]*inboundMutationLock, len(ids))
	byID := make(map[int]*inboundMutationLock, len(ids))
	inboundMutationLocksMu.Lock()
	for i, id := range ids {
		m, ok := inboundMutationLocks[id]
		if !ok {
			m = &inboundMutationLock{}
			inboundMutationLocks[id] = m
		}
		locks[i] = m
		byID[id] = m
	}
	inboundMutationLocksMu.Unlock()
	for _, m := range locks {
		m.Lock()
	}
	var once sync.Once
	return byID, func() {
		once.Do(func() {
			for i := len(locks) - 1; i >= 0; i-- {
				locks[i].Unlock()
			}
		})
	}
}

// compactAddOrphansBatched runs the rotating 400-entry bounded orphan cleanup
// across spliced inbounds inside the serialized writer, deduplicating DB probes.
func compactAddOrphansBatched(
	tx *gorm.DB,
	idxByID map[int]*fastSettingsIndex,
	locks map[int]*inboundMutationLock,
	ids []int,
) (map[int]*fastSettingsIndex, map[int]int, map[int]bool, error) {
	const budget = 400
	type windowInfo struct {
		offset  int
		end     int
		wrapped bool
	}
	windows := make(map[int]windowInfo, len(ids))
	missing := make(map[string]struct{})
	emails := make([]string, 0, budget)
	for _, id := range ids {
		idx := idxByID[id]
		if idx == nil || !idx.canSplice() || len(idx.spans) == 0 {
			continue
		}
		offset := 0
		if lk := locks[id]; lk != nil {
			offset = lk.orphanOffset
		}
		if offset >= len(idx.spans) {
			offset = 0
		}
		end := min(offset+budget, len(idx.spans))
		windows[id] = windowInfo{offset: offset, end: end, wrapped: end == len(idx.spans)}
		for i := offset; i < end; i++ {
			em := idx.spans[i].email
			if em == "" {
				continue
			}
			if _, seen := missing[em]; !seen {
				missing[em] = struct{}{}
				emails = append(emails, em)
			}
		}
	}
	if len(emails) > 0 {
		for start := 0; start < len(emails); start += budget {
			end := min(start+budget, len(emails))
			var found []string
			if err := tx.Model(&model.ClientRecord{}).Where("email IN ?", emails[start:end]).Pluck("email", &found).Error; err != nil {
				return idxByID, nil, nil, err
			}
			for _, em := range found {
				delete(missing, em)
			}
		}
	}
	nextOffsets := make(map[int]int, len(windows))
	pruned := make(map[int]bool)
	for _, id := range ids {
		w, ok := windows[id]
		if !ok {
			continue
		}
		idx := idxByID[id]
		var dropPos map[int]struct{}
		if len(missing) > 0 {
			for i := w.offset; i < w.end; i++ {
				if _, orphan := missing[idx.spans[i].email]; orphan {
					if dropPos == nil {
						dropPos = make(map[int]struct{})
					}
					dropPos[i] = struct{}{}
				}
			}
		}
		next := w.end - len(dropPos)
		if w.wrapped {
			next = 0
		}
		nextOffsets[id] = next
		if len(dropPos) > 0 {
			_, newIdx := idx.spliceRemove(dropPos)
			idxByID[id] = newIdx
			pruned[id] = true
		}
	}
	return idxByID, nextOffsets, pruned, nil
}

// compactAddOrphans checks one rotating window of old settings entries per add.
// The caller holds the inbound lock and runs the check on the serialized writer.
func compactAddOrphans(tx *gorm.DB, clients []any, offset int) ([]any, int, error) {
	const budget = 400
	if offset >= len(clients) {
		offset = 0
	}
	end := min(offset+budget, len(clients))
	window := clients[offset:end]
	emails := make([]string, 0, len(window))
	missing := make(map[string]struct{}, len(window))
	for _, entry := range window {
		_, email := clientEntryEmail(entry)
		if _, seen := missing[email]; email != "" && !seen {
			emails = append(emails, email)
			missing[email] = struct{}{}
		}
	}
	if len(emails) > 0 {
		var found []string
		if err := tx.Model(&model.ClientRecord{}).Where("email IN ?", emails).Pluck("email", &found).Error; err != nil {
			return clients, offset, err
		}
		for _, email := range found {
			delete(missing, email)
		}
	}
	next := end
	if len(missing) > 0 {
		kept := slices.DeleteFunc(window, func(entry any) bool {
			_, email := clientEntryEmail(entry)
			_, orphan := missing[email]
			return orphan
		})
		next = offset + len(kept)
	}
	wrapped := end == len(clients)
	clients = slices.Delete(clients, next, end)
	if wrapped {
		next = 0
	}
	return clients, next, nil
}

func compactOrphans(db *gorm.DB, clients []any) []any {
	return compactOrphansByEmail(db, clients, func(c any) string {
		cm, _ := c.(map[string]any)
		email, _ := cm["email"].(string)
		return email
	})
}

func compactOrphansByEmail[T any](db *gorm.DB, clients []T, emailOf func(T) string) []T {
	if len(clients) == 0 {
		return clients
	}
	emails := make([]string, 0, len(clients))
	for _, c := range clients {
		if e := emailOf(c); e != "" {
			emails = append(emails, e)
		}
	}
	if len(emails) == 0 {
		return clients
	}
	existing := make(map[string]struct{}, len(emails))
	const orphanChunk = 400
	for start := 0; start < len(emails); start += orphanChunk {
		end := min(start+orphanChunk, len(emails))
		var found []string
		if err := db.Model(&model.ClientRecord{}).Where("email IN ?", emails[start:end]).Pluck("email", &found).Error; err != nil {
			logger.Warning("compactOrphans pluck:", err)
			return clients
		}
		for _, e := range found {
			existing[e] = struct{}{}
		}
	}
	if len(existing) == len(emails) {
		return clients
	}
	out := make([]T, 0, len(existing))
	for _, c := range clients {
		e := emailOf(c)
		if e == "" {
			out = append(out, c)
			continue
		}
		if _, ok := existing[e]; ok {
			out = append(out, c)
		}
	}
	return out
}

func tombstoneClientEmail(email string) {
	if email == "" {
		return
	}
	recentlyDeletedMu.Lock()
	defer recentlyDeletedMu.Unlock()
	recentlyDeleted[email] = time.Now()
	cutoff := time.Now().Add(-deleteTombstoneTTL)
	for e, ts := range recentlyDeleted {
		if ts.Before(cutoff) {
			delete(recentlyDeleted, e)
		}
	}
}

func withdrawClientTombstones(emails ...string) {
	if len(emails) == 0 {
		return
	}
	recentlyDeletedMu.Lock()
	defer recentlyDeletedMu.Unlock()
	for _, email := range emails {
		if email != "" {
			delete(recentlyDeleted, email)
		}
	}
}

// liftTombstonesOnCommit withdraws the delete tombstones of clients a serialized
// tx re-created once it commits; a rolled-back create leaves them standing.
func liftTombstonesOnCommit(tx *gorm.DB, created []*model.ClientRecord) {
	state := serializedTxOf(tx)
	if state == nil {
		return
	}
	for _, rec := range created {
		state.createdClientEmails = append(state.createdClientEmails, rec.Email)
	}
}

func tombstoneClientEmails(emails []string) {
	if len(emails) == 0 {
		return
	}
	now := time.Now()
	cutoff := now.Add(-deleteTombstoneTTL)
	recentlyDeletedMu.Lock()
	defer recentlyDeletedMu.Unlock()
	for _, email := range emails {
		if email != "" {
			recentlyDeleted[email] = now
		}
	}
	for e, ts := range recentlyDeleted {
		if ts.Before(cutoff) {
			delete(recentlyDeleted, e)
		}
	}
}

func hasActiveDeleteTombstones() bool {
	recentlyDeletedMu.Lock()
	defer recentlyDeletedMu.Unlock()
	if len(recentlyDeleted) == 0 {
		return false
	}
	cutoff := time.Now().Add(-deleteTombstoneTTL)
	for e, ts := range recentlyDeleted {
		if ts.Before(cutoff) {
			delete(recentlyDeleted, e)
		}
	}
	return len(recentlyDeleted) > 0
}

func isClientEmailTombstoned(email string) bool {
	if email == "" {
		return false
	}
	recentlyDeletedMu.Lock()
	defer recentlyDeletedMu.Unlock()
	ts, ok := recentlyDeleted[email]
	if !ok {
		return false
	}
	if time.Since(ts) > deleteTombstoneTTL {
		delete(recentlyDeleted, email)
		return false
	}
	return true
}

// settingsClientEntry is what these rewrites read of a client entry. A node's blob may
// nest any value deeply, so entries stay raw text and only these fields are decoded.
type settingsClientEntry struct {
	Email      string          `json:"email"`
	SubID      json.RawMessage `json:"subId"`
	ExpiryTime json.RawMessage `json:"expiryTime"`
	Enable     json.RawMessage `json:"enable"`
}

// splitSettingsClients decodes a settings blob one level deep; ok is false when it has
// no client array to work on.
func splitSettingsClients(settings string) (members map[string]json.RawMessage, entries []json.RawMessage, ok bool) {
	if settings == "" || json.Unmarshal([]byte(settings), &members) != nil {
		return nil, nil, false
	}
	if json.Unmarshal(members["clients"], &entries) != nil {
		return nil, nil, false
	}
	return members, entries, true
}

func readSettingsClient(entry json.RawMessage) (settingsClientEntry, bool) {
	var c settingsClientEntry
	if len(entry) == 0 || entry[0] != '{' || json.Unmarshal(entry, &c) != nil {
		return c, false
	}
	return c, true
}

// joinSettingsClients writes the blob back compactly; indenting it again would cost the
// square of whatever depth the node nested into it.
func joinSettingsClients(settings string, members map[string]json.RawMessage, entries []json.RawMessage) (string, bool) {
	clients, err := json.Marshal(entries)
	if err != nil {
		return settings, false
	}
	members["clients"] = clients
	b, err := json.Marshal(members)
	if err != nil {
		return settings, false
	}
	return string(b), true
}

// dedupeSettingsClients collapses duplicate same-email client entries inside a
// settings JSON blob, keeping the first occurrence. Node snapshots produced by
// builds without the addInboundClient duplicate guard can carry duplicates
// (#5770); adopting them verbatim would copy the duplication into the central
// inbound. Returns the filtered JSON and whether anything was removed.
func dedupeSettingsClients(settings string) (string, bool) {
	return dedupeSettingsClientsCached(settings, nil)
}

func dedupeSettingsClientsCached(settings string, cache *nodeSettingsCache) (string, bool) {
	var raw parsedSettingsRaw
	hasCachedMeta := false
	if cache != nil {
		raw = cache.rawMeta(settings)
		if !raw.ok || len(raw.meta) < 2 {
			return settings, false
		}
		seen := make(map[string]struct{}, len(raw.meta))
		hasDup := false
		for _, m := range raw.meta {
			if m.ok && m.email != "" {
				key := strings.ToLower(m.email)
				if _, dup := seen[key]; dup {
					hasDup = true
					break
				}
				seen[key] = struct{}{}
			}
		}
		if !hasDup {
			return settings, false
		}
		hasCachedMeta = true
	}
	members, entries, ok := splitSettingsClients(settings)
	if !ok || len(entries) < 2 {
		return settings, false
	}
	if hasCachedMeta && len(raw.meta) != len(entries) {
		hasCachedMeta = false
	}
	seen := make(map[string]struct{}, len(entries))
	kept := make([]json.RawMessage, 0, len(entries))
	for i, entry := range entries {
		var email string
		var entryOK bool
		if hasCachedMeta {
			email, entryOK = raw.meta[i].email, raw.meta[i].ok
		} else {
			c, cOK := readSettingsClient(entry)
			email, entryOK = c.Email, cOK
		}
		if entryOK && email != "" {
			key := strings.ToLower(email)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
		}
		kept = append(kept, entry)
	}
	if len(kept) == len(entries) {
		return settings, false
	}
	return joinSettingsClients(settings, members, kept)
}

// stripTombstonedClients drops just-deleted client entries from a node
// snapshot's settings JSON so adopting a stale snapshot can't re-add them to
// the central inbound while the delete tombstone is live. Returns the filtered
// JSON and whether anything was removed.
func stripTombstonedClientsCached(settings string, cache *nodeSettingsCache) (string, bool) {
	if !hasActiveDeleteTombstones() {
		return settings, false
	}
	var raw parsedSettingsRaw
	hasCachedMeta := false
	if cache != nil {
		raw = cache.rawMeta(settings)
		if !raw.ok || len(raw.meta) == 0 {
			return settings, false
		}
		hasMatch := false
		for _, m := range raw.meta {
			if m.ok && m.email != "" && isClientEmailTombstoned(m.email) {
				hasMatch = true
				break
			}
		}
		if !hasMatch {
			return settings, false
		}
		hasCachedMeta = true
	}
	members, entries, ok := splitSettingsClients(settings)
	if !ok || len(entries) == 0 {
		return settings, false
	}
	if hasCachedMeta && len(raw.meta) != len(entries) {
		hasCachedMeta = false
	}
	kept := make([]json.RawMessage, 0, len(entries))
	for i, entry := range entries {
		var email string
		var entryOK bool
		if hasCachedMeta {
			email, entryOK = raw.meta[i].email, raw.meta[i].ok
		} else {
			c, cOK := readSettingsClient(entry)
			email, entryOK = c.Email, cOK
		}
		if entryOK && email != "" && isClientEmailTombstoned(email) {
			continue
		}
		kept = append(kept, entry)
	}
	if len(kept) == len(entries) {
		return settings, false
	}
	return joinSettingsClients(settings, members, kept)
}

// liftClientLifecycleInSettings rewrites adopted settings from master traffic
// so a lagging node blob cannot store pre-extension expiry/enable (#6228).
func liftClientLifecycleInSettings(settings string, trafficByEmail map[string]*xray.ClientTraffic) (string, bool) {
	return liftClientLifecycleInSettingsCached(settings, trafficByEmail, nil)
}

func liftClientLifecycleInSettingsCached(settings string, trafficByEmail map[string]*xray.ClientTraffic, cache *nodeSettingsCache) (string, bool) {
	if len(trafficByEmail) == 0 {
		return settings, false
	}
	var raw parsedSettingsRaw
	hasCachedMeta := false
	if cache != nil {
		raw = cache.rawMeta(settings)
		if !raw.ok || len(raw.meta) == 0 {
			return settings, false
		}
		needsLift := false
		for _, m := range raw.meta {
			if !m.ok || m.email == "" || !m.hasExpiry {
				continue
			}
			tr := trafficByEmail[m.email]
			if tr == nil {
				continue
			}
			merged := mergeActivationExpiry(tr.ExpiryTime, m.expiryTime)
			if merged != m.expiryTime || m.enable != tr.Enable {
				needsLift = true
				break
			}
		}
		if !needsLift {
			return settings, false
		}
		hasCachedMeta = true
	}
	members, entries, ok := splitSettingsClients(settings)
	if !ok || len(entries) == 0 {
		return settings, false
	}
	if hasCachedMeta && len(raw.meta) != len(entries) {
		hasCachedMeta = false
	}
	changed := false
	for i, entry := range entries {
		if hasCachedMeta {
			m := raw.meta[i]
			if !m.ok || m.email == "" || !m.hasExpiry {
				continue
			}
			tr := trafficByEmail[m.email]
			if tr == nil {
				continue
			}
			if mergeActivationExpiry(tr.ExpiryTime, m.expiryTime) == m.expiryTime && m.enable == tr.Enable {
				continue
			}
		}
		c, ok := readSettingsClient(entry)
		if !ok || c.Email == "" {
			continue
		}
		tr := trafficByEmail[c.Email]
		if tr == nil {
			continue
		}
		nodeExpiry, hasExpiry := jsonClientInt64(c.ExpiryTime)
		if !hasExpiry {
			continue
		}
		merged := mergeActivationExpiry(tr.ExpiryTime, nodeExpiry)
		var nodeEnable bool
		_ = json.Unmarshal(c.Enable, &nodeEnable)
		// tr is the already-merged master row, authoritative in both directions:
		// a lagging blob must not re-enable a disabled client either (#4917).
		if merged == nodeExpiry && nodeEnable == tr.Enable {
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(entry, &fields) != nil {
			continue
		}
		fields["expiryTime"] = json.RawMessage(strconv.FormatInt(merged, 10))
		fields["enable"] = json.RawMessage(strconv.FormatBool(tr.Enable))
		rewritten, err := json.Marshal(fields)
		if err != nil {
			continue
		}
		entries[i] = rewritten
		changed = true
	}
	if !changed {
		return settings, false
	}
	return joinSettingsClients(settings, members, entries)
}

// settingsClientAbsoluteExpiries indexes the absolute (>0) expiryTime of every
// client in a settings blob. Never nil, so callers can cache it per inbound.
func settingsClientAbsoluteExpiriesCached(settings string, cache *nodeSettingsCache) map[string]int64 {
	out := map[string]int64{}
	raw := cache.rawMeta(settings)
	if !raw.ok {
		return out
	}
	for _, m := range raw.meta {
		if m.ok && m.email != "" && m.hasExpiry && m.expiryTime > 0 {
			out[m.email] = m.expiryTime
		}
	}
	return out
}

// jsonClientInt64 reads a JSON number, as encoding/json would into a float64.
func jsonClientInt64(raw json.RawMessage) (int64, bool) {
	var n float64
	if len(raw) == 0 || json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return int64(n), true
}
