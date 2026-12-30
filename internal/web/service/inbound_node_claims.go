package service

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

	"gorm.io/gorm"
)

// reportedRefusedClaims holds, per node, the emails its last snapshot was refused: a
// node chooses them, so only the latest set is kept and a claim logs once while it lasts.
var reportedRefusedClaims sync.Map

// nodeClientClaims is what one node snapshot may do to the master's client records: a node
// changes only records linked solely to its own inbounds, plus the new ones it creates.
type nodeClientClaims struct {
	refused map[string]string
	// shared records are also served by the master or another node, so they keep the
	// master's values except nodeKeptSharedKeys.
	shared map[string]*model.ClientRecord
	// storedSubID keeps an own record's subId when the node reports one held by a
	// client it does not host.
	storedSubID map[string]string
	// usageOnly records live only outside this node but share the email: the node's usage
	// still adds to them (cross-panel totals), its lifecycle and record values do not.
	usageOnly map[string]struct{}
	// rejoined are the shared records a first import attached: the node's lifecycle for them is
	// older than the master's, which has to be pushed back.
	rejoined map[string]struct{}
	// sharedSubID is storedSubID for the shared records, in case the node's version of one is taken.
	sharedSubID map[string]string
	// deadlines are those of shared records that stay, although the node has another one.
	deadlines map[string]int64
}

// nodeKeptSharedKeys stay as the node reported them: per-link values, and the lifecycle
// the merge already settles against the master's traffic row.
var nodeKeptSharedKeys = []string{
	"flow", "password", "privateKey", "publicKey", "allowedIPs", "preSharedKey", "keepAlive",
	"wireguardDevices", "wgDeviceLimit", "forwardedPorts", "enable", "expiryTime",
}

type clientLinkScope struct{ here, elsewhere bool }

type nodeClaimInputs struct {
	subIDByEmail map[string]string
	refused      map[string]string
	sharesSubID  map[string]struct{}
}

func readNodeClaimInputsCached(snap *runtime.TrafficSnapshot, cache *nodeSettingsCache) nodeClaimInputs {
	inputs := nodeClaimInputs{
		subIDByEmail: map[string]string{},
		refused:      map[string]string{},
		sharesSubID:  map[string]struct{}{},
	}
	// A subId selects a whole subscription, so within one snapshot it may name one client only.
	firstEmailBySub := map[string]string{}
	for _, snapIb := range snap.Inbounds {
		if snapIb == nil {
			continue
		}
		raw := cache.rawMeta(snapIb.Settings)
		if !raw.ok {
			continue
		}
		for _, m := range raw.meta {
			if !m.ok || m.email == "" {
				continue
			}
			if m.email != strings.TrimSpace(m.email) {
				inputs.refused[m.email] = "its email carries surrounding white space"
				continue
			}
			if _, seen := inputs.subIDByEmail[m.email]; !seen {
				inputs.subIDByEmail[m.email] = m.subID
				if first, taken := firstEmailBySub[m.subID]; m.subID != "" && taken && !strings.EqualFold(first, m.email) {
					inputs.sharesSubID[m.email] = struct{}{}
				} else if m.subID != "" && !taken {
					firstEmailBySub[m.subID] = m.email
				}
			}
		}
	}
	return inputs
}

// loadNodeClientClaims decides what the snapshot may do. knownHere names, on a node's first import only,
// the clients it reports with the credential the master holds; nil refuses every client hosted elsewhere.
func loadNodeClientClaims(tx *gorm.DB, nodeID int, inputs nodeClaimInputs, knownHere func(*model.ClientRecord) bool) (*nodeClientClaims, error) {
	claims := &nodeClientClaims{
		refused:     inputs.refused,
		shared:      map[string]*model.ClientRecord{},
		storedSubID: map[string]string{},
		usageOnly:   map[string]struct{}{},
		rejoined:    map[string]struct{}{},
		sharedSubID: map[string]string{},
	}
	if len(inputs.subIDByEmail) == 0 {
		logRefusedClaims(nodeID, claims.refused)
		return claims, nil
	}

	reported := make([]string, 0, len(inputs.subIDByEmail))
	for email := range inputs.subIDByEmail {
		reported = append(reported, email)
	}
	// SQLite's LOWER folds ASCII only, so a non-ASCII capital is matched by its spellings too.
	var records []model.ClientRecord
	for _, batch := range chunkStrings(EmailSpellings(reported), sqlInChunk) {
		var rows []model.ClientRecord
		if err := tx.Where("LOWER(email) IN ? OR email IN ?", batch, batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		records = append(records, rows...)
	}
	byEmail := make(map[string]*model.ClientRecord, len(records))
	byLower := make(map[string]string, len(records))
	for i := range records {
		byEmail[records[i].Email] = &records[i]
		byLower[strings.ToLower(records[i].Email)] = records[i].Email
	}

	subIDs := make([]string, 0, len(inputs.subIDByEmail))
	for _, subID := range inputs.subIDByEmail {
		if subID != "" {
			subIDs = append(subIDs, subID)
		}
	}
	var holders []model.ClientRecord
	for _, batch := range chunkStrings(uniqueNonEmptyStrings(subIDs), sqlInChunk) {
		var rows []model.ClientRecord
		if err := tx.Select("id", "email", "sub_id").Where("sub_id IN ?", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		holders = append(holders, rows...)
	}

	ids := make([]int, 0, len(records))
	for i := range records {
		ids = append(ids, records[i].Id)
	}
	scopes, err := clientLinkScopes(tx, nodeID, ids)
	if err != nil {
		return nil, err
	}
	holdersBySub := make(map[string][]model.ClientRecord, len(holders))
	for _, h := range holders {
		holdersBySub[h.SubID] = append(holdersBySub[h.SubID], h)
	}
	subIDTaken := func(email, subID string) bool {
		if _, shared := inputs.sharesSubID[email]; shared {
			return true
		}
		for _, h := range holdersBySub[subID] {
			if !strings.EqualFold(h.Email, email) {
				return true
			}
		}
		return false
	}

	for email, subID := range inputs.subIDByEmail {
		rec, exact := byEmail[email]
		if !exact {
			if _, variant := byLower[strings.ToLower(email)]; variant {
				claims.refused[email] = "another client's email differs from it only in case"
			} else if subID != "" && subIDTaken(email, subID) {
				claims.refused[email] = "its subId belongs to another client"
			}
			continue
		}
		scope := scopes[rec.Id]
		holdsAnothers := subID != rec.SubID && subID != "" && subIDTaken(email, subID)
		switch {
		case scope.elsewhere && scope.here:
			claims.shared[email] = rec
			if holdsAnothers {
				claims.sharedSubID[email] = rec.SubID
			}
		case scope.elsewhere && knownHere != nil && knownHere(rec):
			claims.shared[email] = rec
			claims.rejoined[email] = struct{}{}
		case scope.elsewhere:
			claims.refused[email] = "it is attached only to inbounds this node does not host"
			claims.usageOnly[email] = struct{}{}
		// A mark from before sync_orphaned_by existed names no node, so any node may take it back.
		case !scope.here && rec.SyncOrphanedBy != nodeID && (rec.SyncOrphanedAt == 0 || rec.SyncOrphanedBy != 0):
			claims.refused[email] = "it is detached from every inbound on the master"
		case holdsAnothers:
			claims.storedSubID[email] = rec.SubID
		}
	}
	logRefusedClaims(nodeID, claims.refused)
	return claims, nil
}

// take lets the node's version of shared clients count like that of a client it alone has.
func (c *nodeClientClaims) take(emails map[string]struct{}) {
	for email := range emails {
		delete(c.shared, email)
		if subID, holdsAnothers := c.sharedSubID[email]; holdsAnothers {
			c.storedSubID[email] = subID
		}
	}
}

// reportedWithStoredCredential matches a record against the snapshot: every inbound listing the email must carry
// the credential the record holds for that protocol, or its subId where the record's password does not fit.
func reportedWithStoredCredential(snap *runtime.TrafficSnapshot, cache *nodeSettingsCache) func(*model.ClientRecord) bool {
	type entry struct {
		protocol model.Protocol
		ssMethod string
		client   model.Client
	}
	reported := make(map[string][]entry)
	for _, ib := range snap.Inbounds {
		if ib == nil {
			continue
		}
		method := shadowsocksMethodOf(ib)
		for _, c := range cache.entryClients(ib.Settings) {
			reported[c.Email] = append(reported[c.Email], entry{ib.Protocol, method, c})
		}
	}
	return func(rec *model.ClientRecord) bool {
		stored := *rec.ToClient()
		for _, e := range reported[rec.Email] {
			want, got := rosterCredential(e.protocol, stored), rosterCredential(e.protocol, e.client)
			if e.ssMethod != "" && !validShadowsocksClientKey(e.ssMethod, want) {
				want, got = stored.SubID, e.client.SubID
			}
			if want == "" || got != want {
				return false
			}
		}
		return len(reported[rec.Email]) > 0
	}
}

func logRefusedClaims(nodeID int, refused map[string]string) {
	prev, _ := reportedRefusedClaims.Load(nodeID)
	logged, _ := prev.(map[string]struct{})
	current := make(map[string]struct{}, len(refused))
	for email, reason := range refused {
		current[email] = struct{}{}
		if _, seen := logged[email]; !seen {
			logger.Warningf("setRemoteTraffic: node %d reported client %.64q, not adopting: %s", nodeID, email, reason)
		}
	}
	reportedRefusedClaims.Store(nodeID, current)
}

// clientLinkScopes reports, per client id, whether it is linked to an inbound of this node
// and whether to any inbound outside it (the master's own or another node's).
func clientLinkScopes(tx *gorm.DB, nodeID int, ids []int) (map[int]clientLinkScope, error) {
	scopes := make(map[int]clientLinkScope, len(ids))
	for _, batch := range chunkInts(uniqueInts(ids), sqlInChunk) {
		var rows []struct {
			ClientID int
			NodeID   *int
		}
		if err := tx.Table("client_inbounds").
			Distinct("client_inbounds.client_id AS client_id, inbounds.node_id AS node_id").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Where("client_inbounds.client_id IN ?", batch).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			s := scopes[r.ClientID]
			if r.NodeID != nil && *r.NodeID == nodeID {
				s.here = true
			} else {
				s.elsewhere = true
			}
			scopes[r.ClientID] = s
		}
	}
	return scopes, nil
}

func (c *nodeClientClaims) settingsClaim(email string) (refused bool, shared *model.ClientRecord, subID string, keepSubID bool) {
	_, refused = c.refused[email]
	if !refused {
		shared = c.shared[email]
		if shared == nil {
			subID, keepSubID = c.storedSubID[email]
		}
	}
	return
}

// inboundPasswords is what tells the password of a shared client on one reported inbound.
type inboundPasswords struct {
	central  map[string]string
	ssMethod string
}

func readInboundPasswords(reported, central *model.Inbound, cache *nodeSettingsCache) inboundPasswords {
	known := inboundPasswords{central: map[string]string{}, ssMethod: shadowsocksMethodOf(reported)}
	if central != nil {
		cache.pin(central.Settings)
		clients, _ := cache.typed(central.Settings)
		for _, c := range clients {
			known.central[c.Email] = c.Password
		}
	}
	return known
}

// passwordHere is the password to keep for a shared client on one reported inbound, empty when the node's stands:
// each inbound has its own, but one that does not fit it would keep the core from starting.
func passwordHere(rec *model.ClientRecord, reported *model.Client, protocol model.Protocol, known func() inboundPasswords) string {
	if !protocol.HasClientPassword() || reported.Password == rec.Password || validShadowsocksClientKey(known().ssMethod, reported.Password) {
		return ""
	}
	for _, password := range []string{known().central[rec.Email], rec.Password} {
		if password != reported.Password && validShadowsocksClientKey(known().ssMethod, password) {
			return password
		}
	}
	return ""
}

// keepsShared reports whether a shared client's entry has anything that this panel stores in its own version.
func (c *nodeClientClaims) keepsShared(rec *model.ClientRecord, reported *model.Client, protocol model.Protocol, known func() inboundPasswords) bool {
	deadline, kept := c.deadlines[rec.Email]
	return kept && deadline != reported.ExpiryTime || sharedValuesThere(rec, reported) != nil ||
		passwordHere(rec, reported, protocol, known) != ""
}

// applyCached returns a snapshot inbound's settings as this node may claim them. central is this panel's copy
// of the inbound, nil when it has none.
func (c *nodeClientClaims) applyCached(snapIb, central *model.Inbound, cache *nodeSettingsCache) string {
	settings := snapIb.Settings
	if len(c.refused) == 0 && len(c.shared) == 0 && len(c.storedSubID) == 0 {
		return settings
	}
	raw := cache.rawMeta(settings)
	if !raw.ok {
		return settings
	}
	decodedClients := cache.entryClients(settings)
	passwords := sync.OnceValue(func() inboundPasswords { return readInboundPasswords(snapIb, central, cache) })
	needsRewrite := false
	for i, m := range raw.meta {
		if !m.ok || m.email == "" {
			continue
		}
		refused, shared, _, keepSubID := c.settingsClaim(m.email)
		if refused {
			needsRewrite = true
			break
		}
		if shared != nil {
			var reported *model.Client
			if i < len(decodedClients) {
				reported = &decodedClients[i]
			}
			if reported == nil || c.keepsShared(shared, reported, snapIb.Protocol, passwords) {
				needsRewrite = true
				break
			}
		} else if keepSubID {
			needsRewrite = true
			break
		}
	}
	if !needsRewrite {
		return settings
	}
	members, entries, ok := splitSettingsClients(settings)
	if !ok {
		return settings
	}
	metaAligned := len(raw.meta) == len(entries)
	changed := false
	kept := make([]json.RawMessage, 0, len(entries))
	for i, entry := range entries {
		var email string
		var entryOK bool
		if metaAligned {
			m := raw.meta[i]
			email, entryOK = m.email, m.ok
		} else {
			sc, scOK := readSettingsClient(entry)
			email, entryOK = sc.Email, scOK
		}
		if !entryOK || email == "" {
			kept = append(kept, entry)
			continue
		}
		refused, shared, subID, keepSubID := c.settingsClaim(email)
		if refused {
			changed = true
			continue
		}
		var override map[string]json.RawMessage
		if shared != nil {
			var reported *model.Client
			if i < len(decodedClients) {
				reported = &decodedClients[i]
			}
			if reported == nil {
				var decoded model.Client
				if json.Unmarshal(entry, &decoded) != nil {
					kept = append(kept, entry)
					continue
				}
				reported = &decoded
			}
			if c.keepsShared(shared, reported, snapIb.Protocol, passwords) {
				override = c.sharedEntry(shared, entry, passwordHere(shared, reported, snapIb.Protocol, passwords))
			}
		} else if keepSubID {
			if json.Unmarshal(entry, &override) == nil {
				override["subId"], _ = json.Marshal(subID)
			}
		}
		if override == nil {
			kept = append(kept, entry)
			continue
		}
		rewritten, err := json.Marshal(override)
		if err != nil {
			kept = append(kept, entry)
			continue
		}
		changed = true
		kept = append(kept, rewritten)
	}
	if !changed {
		return settings
	}
	out, _ := joinSettingsClients(settings, members, kept)
	return out
}

// sharedEntry is the node's entry of a shared client with this panel's values, nil when either does not decode.
func (c *nodeClientClaims) sharedEntry(rec *model.ClientRecord, nodeEntry json.RawMessage, password string) map[string]json.RawMessage {
	var fromRecord, fromNode map[string]json.RawMessage
	raw, err := json.Marshal(rec.ToClient())
	if err != nil || json.Unmarshal(raw, &fromRecord) != nil || json.Unmarshal(nodeEntry, &fromNode) != nil {
		return nil
	}
	for _, key := range nodeKeptSharedKeys {
		if v, ok := fromNode[key]; ok {
			fromRecord[key] = v
		} else {
			delete(fromRecord, key)
		}
	}
	if password != "" {
		fromRecord["password"], _ = json.Marshal(password)
	}
	if deadline, kept := c.deadlines[rec.Email]; kept {
		fromRecord["expiryTime"], _ = json.Marshal(deadline)
	}
	return fromRecord
}

// sharedValuesThere merges the reported client onto a copy of the record the way SyncInbound does, leaving out
// what belongs to one inbound and what the master restores anyway. It is nil when nothing else differs.
func sharedValuesThere(rec *model.ClientRecord, reported *model.Client) *model.ClientRecord {
	incoming := reported.ToRecord()
	incoming.Password = ""
	incoming.Enable = rec.Enable
	incoming.ExpiryTime = rec.ExpiryTime
	incoming.Comment = rec.Comment
	incoming.CreatedAt = 0
	merged := *rec
	applyClientRecordMerge(&merged, incoming)
	keepLinkOwnedFields(&merged, rec, tunnelOwnership{})
	// The merge keeps a stored subId over a blank one, so compare the wire value directly.
	merged.SubID = reported.SubID
	if reflect.DeepEqual(merged, *rec) {
		return nil
	}
	return &merged
}

// A node's stream, sniffing and remark are rendered into every subscription link of the
// inbound, once per client and external proxy, so their size bounds a request's cost.
const (
	maxNodeStreamSettingsBytes = 64 << 10
	maxNodeSniffingBytes       = 16 << 10
	maxNodeRemarkBytes         = 1 << 10
	maxNodeExternalProxies     = 64
)

// reportedOversizeInbounds holds, per node, the tags its last snapshot left out as oversized.
var reportedOversizeInbounds sync.Map

// oversizeNodeInbound names the field that keeps a reported inbound from being taken in.
func oversizeNodeInbound(ib *model.Inbound) string {
	switch {
	case len(ib.StreamSettings) > maxNodeStreamSettingsBytes:
		return fmt.Sprintf("streamSettings exceeds %d bytes", maxNodeStreamSettingsBytes)
	case len(ib.Sniffing) > maxNodeSniffingBytes:
		return fmt.Sprintf("sniffing exceeds %d bytes", maxNodeSniffingBytes)
	case len(ib.Remark) > maxNodeRemarkBytes:
		return fmt.Sprintf("remark exceeds %d bytes", maxNodeRemarkBytes)
	}
	var stream struct {
		ExternalProxy []json.RawMessage `json:"externalProxy"`
	}
	if json.Unmarshal([]byte(ib.StreamSettings), &stream) == nil && len(stream.ExternalProxy) > maxNodeExternalProxies {
		return fmt.Sprintf("more than %d external proxies", maxNodeExternalProxies)
	}
	return ""
}

func logOversizeNodeInbounds(nodeID int, tags map[string]string) {
	prev, _ := reportedOversizeInbounds.Load(nodeID)
	logged, _ := prev.(map[string]string)
	for tag, reason := range tags {
		if _, seen := logged[tag]; !seen {
			logger.Warningf("setRemoteTraffic: node %d reported inbound %.64q, not taking its config in: %s", nodeID, tag, reason)
		}
	}
	reportedOversizeInbounds.Store(nodeID, tags)
}

// usageOnlyInCached lists, lowercased as the stats merge keys them, the usage-only emails
// a snapshot inbound's own settings carry.
func (c *nodeClientClaims) usageOnlyInCached(settings string, cache *nodeSettingsCache) map[string]struct{} {
	out := map[string]struct{}{}
	if len(c.usageOnly) == 0 {
		return out
	}
	raw := cache.rawMeta(settings)
	if !raw.ok {
		return out
	}
	for _, m := range raw.meta {
		if m.ok {
			if _, only := c.usageOnly[m.email]; only {
				out[strings.ToLower(m.email)] = struct{}{}
			}
		}
	}
	return out
}
