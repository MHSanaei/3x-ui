package service

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type fencedUsageMembership struct {
	Membership                                                          legacyCounterMembership `gorm:"embedded"`
	CreatedAt, LastOnline                                               int64
	Allowed                                                             bool
	Email, UUID, Password, Auth, Secret, PublicKey, PreSharedKey, SubID string
	Devices                                                             []model.WireguardDevice `gorm:"serializer:json;column:wg_devices"`
}

// verifiable excludes multi-device clients: their snapshot counters are per device.
func (m fencedUsageMembership) verifiable(client model.Client) bool {
	return m.Email != "" && m.Email == client.Email &&
		len(m.Devices) == 0 && len(client.WireguardDevices) == 0
}

func (m fencedUsageMembership) matches(client model.Client) bool {
	return m.verifiable(client) && m.UUID == client.ID &&
		(m.CreatedAt == 0 || client.CreatedAt == 0 || m.CreatedAt == client.CreatedAt) &&
		m.Password == client.Password && m.Auth == client.Auth && m.Secret == client.Secret &&
		m.PublicKey == client.PublicKey && m.PreSharedKey == client.PreSharedKey && m.SubID == client.SubID
}

// fencedInboundEntries reads the client entries of the master's own inbound rows.
// The shared record aggregates every inbound; only the row says what this node was given.
type fencedInboundEntries struct {
	tx      *gorm.DB
	indexes map[int]*fastSettingsIndex
}

func (e *fencedInboundEntries) index(inboundID int) (*fastSettingsIndex, error) {
	if idx, loaded := e.indexes[inboundID]; loaded {
		return idx, nil
	}
	var settings string
	if err := e.tx.Model(&model.Inbound{}).Where("id = ?", inboundID).Pluck("settings", &settings).Error; err != nil {
		return nil, err
	}
	idx := inboundSettingsIdxCache.getOne(database.GetDB(), inboundID)
	if idx == nil || idx.raw != settings {
		idx, _ = parseFastSettingsIndex(settings)
	}
	if e.indexes == nil {
		e.indexes = make(map[int]*fastSettingsIndex)
	}
	e.indexes[inboundID] = idx
	return idx, nil
}

// holds reports whether the row lists reported once, with the same identity and credentials.
func (e *fencedInboundEntries) holds(inboundID int, reported model.Client) (bool, error) {
	idx, err := e.index(inboundID)
	if err != nil || idx == nil {
		return false, err
	}
	positions := idx.findExactPositions(reported.Email)
	if len(positions) != 1 {
		return false, nil
	}
	span := idx.spans[positions[0]]
	var stored model.Client
	if json.Unmarshal([]byte(idx.raw[span.start:span.end]), &stored) != nil {
		return false, nil
	}
	return len(stored.WireguardDevices) == 0 && stored.ID == reported.ID && stored.CreatedAt == reported.CreatedAt &&
		stored.Password == reported.Password && stored.Auth == reported.Auth && stored.Secret == reported.Secret &&
		stored.PublicKey == reported.PublicKey && stored.PreSharedKey == reported.PreSharedKey && stored.SubID == reported.SubID, nil
}

type fencedUsageCounter struct {
	all                          nodeTrafficCounter
	membership                   uint64
	lastOnline, storedLastOnline int64
	epoch                        int64
	reported, matched            int
	divergent                    bool
	// allowed is a client this panel has not cut off.
	allowed bool
}

func parseFencedUsageClients(snap *runtime.TrafficSnapshot) [][]model.Client {
	if snap == nil {
		return nil
	}
	configured := make([][]model.Client, len(snap.Inbounds))
	for i, inbound := range snap.Inbounds {
		if inbound != nil {
			configured[i], _ = ParseInboundSettingsClients(inbound.Settings)
		}
	}
	return configured
}

// mergeFencedNodeUsage commits metrics for existing verified bindings only.
// A serialization conflict requires a new acquisition so a stale sample
// cannot be replayed against changed bindings or a newly acknowledged reset.
func mergeFencedNodeUsage(ctx context.Context, db *gorm.DB, node *model.Node, snap *runtime.TrafficSnapshot, authority *NodeSnapshotAuthority, poll *xray.NodeOnlinePoll, observedAt time.Time) (*runtime.TrafficSnapshot, model.Node, model.Node, error) {
	configured := authority.configured
	if configured == nil {
		configured = parseFencedUsageClients(snap)
	}
	matchedInbounds := make(map[string]*model.Inbound)
	clients := make(map[string]fencedUsageCounter)
	speedEmails := make(map[string]struct{})
	verifiedByHost := make(map[string]map[string]struct{})
	var nextLegacy map[string]legacyCounterDomain
	if len(authority.domains) != 0 {
		nextLegacy = make(map[string]legacyCounterDomain, len(authority.domains))
	}
	now := time.Now().UnixMilli()
	tx, scope, err := beginNodeAccountingTx(ctx, db, node, true)
	if err != nil {
		if tx != nil {
			_ = tx.Rollback().Error
		}
		return nil, model.Node{}, model.Node{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback().Error
		}
	}()
	nodeLockedInTx := tx.Name() == database.DialectPostgres
	if !nodeLockedInTx {
		scope, err = loadLockedNodeScope(tx, node)
		if err != nil {
			return nil, model.Node{}, model.Node{}, err
		}
	}
	previousLegacy := authority.previousLegacyCounters(scope)
	fences, err := readNodeMoveFences(tx, node.Id)
	if err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	moving, err := fences.clientEmails(tx)
	if err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	remoteByInbound, err := fencedUsageInbounds(tx, node.Id, scope.Guid, snap, fences)
	if err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	owedInboundResets, err := owedNodeInboundResets(tx, node.Id)
	if err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	var rows []fencedUsageMembership
	if err := tx.Table("client_inbounds ci").
		Select("ci.inbound_id, ci.client_id, ci.incarnation, c.email, c.uuid, c.password, c.auth, c.secret, c.wg_public_key AS public_key, c.wg_pre_shared_key AS pre_shared_key, c.sub_id, c.created_at, c.wg_devices, ct.last_online, ct.enable AS allowed").
		Joins("JOIN clients c ON c.id = ci.client_id").
		Joins("JOIN client_traffics ct ON ct.email = c.email").
		Joins("JOIN inbounds i ON i.id = ci.inbound_id").
		Where("i.node_id = ?", node.Id).
		Where("NOT EXISTS (SELECT 1 FROM node_pending_resets nr WHERE nr.node_id = ? AND nr.email = c.email)", node.Id).
		Where("NOT EXISTS (SELECT 1 FROM node_pending_client_deletes nd WHERE nd.node_id = ? AND nd.email = c.email)", node.Id).
		Scan(&rows).Error; err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	byRemote := make(map[*model.Inbound]*model.Inbound, len(remoteByInbound))
	for _, inbound := range remoteByInbound {
		byRemote[inbound.remote] = inbound.local
	}
	masterEntries := fencedInboundEntries{tx: tx}
	var endedPeriods []model.NodePendingReset
	var endedInboundPeriods []model.NodePendingInboundReset
	members := make(map[int]map[string]fencedUsageMembership, len(byRemote))
	expected := make(map[string]int)
	for _, row := range rows {
		expected[row.Email]++
		if _, protected := moving[strings.ToLower(row.Email)]; protected {
			continue
		}
		inboundID := row.Membership.InboundID
		if members[inboundID] == nil {
			members[inboundID] = make(map[string]fencedUsageMembership)
		}
		members[inboundID][row.Email] = row
	}
	for i, remote := range snap.Inbounds {
		if remote == nil {
			continue
		}
		local := byRemote[remote]
		accepted := make(map[string]bool)
		if local != nil {
			matchedInbounds[remote.Tag] = local
			if _, owed := owedInboundResets[local.Id]; !owed {
				if row, owes := endedPeriodInboundReset(local, remote, node.Id); owes {
					endedInboundPeriods = append(endedInboundPeriods, row)
				}
				if err := mergeFencedInboundCounters(tx, local, remote, now); err != nil {
					return nil, model.Node{}, model.Node{}, err
				}
			}
			key := remote.OriginNodeGuid
			if key == "" {
				key = scope.Guid
			}
			if verifiedByHost[key] == nil {
				verifiedByHost[key] = make(map[string]struct{})
			}
			for _, client := range configured[i] {
				_, duplicate := accepted[client.Email]
				member := members[local.Id][client.Email]
				verified := !duplicate && member.matches(client)
				if !duplicate && !verified && member.verifiable(client) {
					if verified, err = masterEntries.holds(local.Id, client); err != nil {
						return nil, model.Node{}, model.Node{}, err
					}
				}
				accepted[client.Email] = verified
			}
			for email, verified := range accepted {
				if verified {
					verifiedByHost[key][email] = struct{}{}
				}
			}
		}
		for _, stat := range remote.ClientStats {
			cur := clients[stat.Email]
			cur.divergent = cur.divergent || cur.reported > 0 && cur.all != (nodeTrafficCounter{Up: stat.Up, Down: stat.Down})
			cur.reported++
			cur.epoch = stat.CounterEpoch
			cur.all.Up, cur.all.Down = max(cur.all.Up, stat.Up), max(cur.all.Down, stat.Down)
			if accepted[stat.Email] && stat.Up >= 0 && stat.Down >= 0 {
				member := members[local.Id][stat.Email]
				cur.matched++
				cur.lastOnline = max(cur.lastOnline, stat.LastOnline)
				cur.storedLastOnline = member.LastOnline
				cur.allowed = member.Allowed
				if snap.StructuralRevision == "" {
					cur.membership ^= member.Membership.fingerprint()
				}
			}
			clients[stat.Email] = cur
		}
	}
	for email := range expected {
		if _, reported := clients[email]; !reported {
			clients[email] = fencedUsageCounter{}
		}
	}
	var baselines []model.NodeClientTraffic
	if err := tx.Where("node_id = ?", node.Id).Find(&baselines).Error; err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	prior := make(map[string]model.NodeClientTraffic, len(baselines))
	for _, baseline := range baselines {
		prior[baseline.Email] = baseline
	}
	changes := make(map[string]model.NodeClientTraffic)
	var writes []nodeClientTrafficWrite
	for _, email := range slices.Sorted(maps.Keys(clients)) {
		sample := clients[email]
		if sample.matched == 0 {
			continue
		}
		if sample.matched == sample.reported {
			sample.lastOnline = max(sample.lastOnline, snap.LastOnlineMap[email])
		}
		sample.lastOnline = min(sample.lastOnline, now)
		base, seen := prior[email]
		var from nodeTrafficCounter
		var began bool
		if seen {
			from, began = countingFrom(nodeTrafficCounter{Up: base.Up, Down: base.Down}, base.CounterEpoch, sample.all, sample.epoch)
		}
		dip := began || (sample.epoch == 0 || base.CounterEpoch == 0) && (sample.all.Up < from.Up || sample.all.Down < from.Down)
		complete := !sample.divergent && sample.matched == sample.reported && sample.matched == expected[email]
		domain := authority.domains[email]
		domain.membership = sample.membership
		// Compact snapshots have one accumulator per email. Legacy snapshots
		// must also agree with the domain that supplied the prior baseline.
		provenDip := complete && (snap.StructuralRevision != "" || sameLegacyCounterDomain(previousLegacy[email], domain, base))
		canonical := sample.matched == sample.reported && (!dip || provenDip)
		var up, down int64
		if canonical {
			if complete && domain.copies != 0 {
				nextLegacy[email] = domain
			}
			speedEmails[email] = struct{}{}
			if seen {
				up, down = max(0, sample.all.Up-from.Up), max(0, sample.all.Down-from.Down)
			}
			if seen && sample.allowed && countsEndedPeriod(base.CounterEpoch, sample.epoch) {
				endedPeriods = append(endedPeriods, endedPeriodReset(node.Id, email, sample.all, base.ResetCount, sample.epoch))
			}
			if !seen || sample.all.Up != base.Up || sample.all.Down != base.Down || sample.epoch != base.CounterEpoch {
				changes[email] = model.NodeClientTraffic{
					NodeId: node.Id, Email: email, Up: sample.all.Up, Down: sample.all.Down, CounterEpoch: sample.epoch,
					DippedWhileFrozen: base.DippedWhileFrozen || dip, ResetCount: base.ResetCount,
				}
			}
		}
		if up != 0 || down != 0 || sample.lastOnline > sample.storedLastOnline {
			writes = append(writes, nodeClientTrafficWrite{
				stats: xray.ClientTraffic{Email: email, LastOnline: sample.lastOnline}, deltaUp: up, deltaDown: down,
			})
		}
	}
	if err := persistFencedClientCounters(tx, writes); err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	limits, err := loadNodeLimitMeter(tx, node.Id, authority)
	if err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	limits.count(writes)
	if err := limits.save(tx); err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	if err := upsertNodeBaselines(tx, changes); err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	if err := queueEndedPeriodResets(tx, endedPeriods, endedInboundPeriods); err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	if !nodeLockedInTx {
		scope, err = loadLockedNodeScope(tx, node)
		if err != nil {
			return nil, model.Node{}, model.Node{}, err
		}
	}
	if err := tx.Commit().Error; err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	committed = true
	current, err := loadCurrentNodeScope(ctx, node)
	if err != nil {
		return nil, model.Node{}, model.Node{}, err
	}
	authority.rememberLegacyCounters(scope, nextLegacy)
	if diag := snapshotdiag.From(ctx); diag != nil {
		diag.AccountingFenced = true
		diag.AccountingVerified = len(speedEmails)
		diag.AccountingDeferred = len(clients) - len(speedEmails)
	}
	metrics, partial := filterFencedMetrics(snap, scope.Id, scope.Guid, matchedInbounds, verifiedByHost, speedEmails)
	partial = partial || len(speedEmails) != len(clients) || len(matchedInbounds) != len(snap.Inbounds)
	var missing string
	if partial {
		missing = "unavailable"
	}
	publishNodeSnapshotOnline(ctx, poll, metrics, scope, matchedInbounds, observedAt, reportedOwnOnlineTotal(snap, scope.Guid), missing)
	return metrics, scope, current, nil
}

func filterFencedMetrics(snap *runtime.TrafficSnapshot, nodeID int, guid string, inbounds map[string]*model.Inbound,
	verifiedByHost map[string]map[string]struct{}, speedEmails map[string]struct{},
) (*runtime.TrafficSnapshot, bool) {
	partial := false
	keep := func(key string, emails []string) []string {
		if emails == nil {
			return nil
		}
		kept := make([]string, 0, len(emails))
		seen := make(map[string]struct{})
		for _, email := range emails {
			if _, ok := verifiedByHost[key][email]; !ok {
				partial = true
				continue
			}
			if _, ok := seen[email]; !ok {
				seen[email] = struct{}{}
				kept = append(kept, email)
			}
		}
		return kept
	}
	metrics := &runtime.TrafficSnapshot{
		OnlineEmails: keep(guid, snap.OnlineEmails), LegacyInboundActivity: snap.LegacyInboundActivity,
	}
	if snap.OnlineTree != nil {
		metrics.OnlineTree = make(map[string][]string, len(snap.OnlineTree))
		for key, emails := range snap.OnlineTree {
			metrics.OnlineTree[key] = keep(key, emails)
		}
	}
	if snap.ActiveInboundTree != nil {
		metrics.ActiveInboundTree = make(map[string][]string, len(snap.ActiveInboundTree))
		for key, tags := range snap.ActiveInboundTree {
			if tags == nil {
				metrics.ActiveInboundTree[key] = nil
				continue
			}
			kept := make([]string, 0, len(tags))
			for _, tag := range tags {
				inbound := inbounds[tag]
				if tag == xray.PartialInboundActivityTag || inbound != nil && storedOriginKey(inbound, nodeID, guid) == key {
					kept = append(kept, tag)
				} else {
					partial = true
				}
			}
			metrics.ActiveInboundTree[key] = kept
		}
	}
	for _, inbound := range snap.Inbounds {
		if inbound == nil || inbounds[inbound.Tag] == nil {
			continue
		}
		copy := *inbound
		copy.ClientStats = nil
		for _, stat := range inbound.ClientStats {
			if _, verified := speedEmails[stat.Email]; verified {
				copy.ClientStats = append(copy.ClientStats, stat)
			}
		}
		metrics.Inbounds = append(metrics.Inbounds, &copy)
	}
	return metrics, partial
}

func mergeFencedInboundCounters(tx *gorm.DB, local, remote *model.Inbound, now int64) error {
	if remote.Up < 0 || remote.Down < 0 {
		return nil
	}
	updates, _ := foldNodeInboundCounters(local, remote, nil, now)
	if len(updates) == 0 {
		return nil
	}
	return tx.Model(&model.Inbound{}).Where("id = ?", local.Id).Updates(updates).Error
}

func persistFencedClientCounters(tx *gorm.DB, writes []nodeClientTrafficWrite) error {
	limit := "MIN"
	if tx.Name() == database.DialectPostgres {
		limit = "LEAST"
	}
	for offset := 0; offset < len(writes); offset += sqliteMaxVars / 4 {
		batch := writes[offset:min(offset+sqliteMaxVars/4, len(writes))]
		values := make([]string, 0, len(batch))
		args := make([]any, 0, len(batch)*4)
		for _, write := range batch {
			values = append(values, "(CAST(? AS TEXT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT))")
			args = append(args, write.stats.Email, min(write.deltaUp, database.TrafficMax), min(write.deltaDown, database.TrafficMax), write.stats.LastOnline)
		}
		query := fmt.Sprintf(`
WITH usage(email, du, dd, seen) AS (VALUES %s)
UPDATE client_traffics SET
  up = %s(client_traffics.up, %d - usage.du) + usage.du,
  down = %s(client_traffics.down, %d - usage.dd) + usage.dd,
  last_online = %s
FROM usage WHERE client_traffics.email = usage.email`,
			strings.Join(values, ", "), limit, database.TrafficMax, limit, database.TrafficMax,
			database.GreatestExpr("client_traffics.last_online", "usage.seen"))
		if err := tx.Exec(query, args...).Error; err != nil {
			return err
		}
	}
	return nil
}

// storedOriginKey reads a panel row's origin as its node reports it: rows of a node without a GUID of
// its own, or with one shared by a clone, carry the synthetic key.
func storedOriginKey(ib *model.Inbound, nodeID int, nodeGuid string) string {
	if ib.OriginNodeGuid == synthNodeGuid(nodeID) {
		return nodeGuid
	}
	return nodeSnapshotOriginKey(ib, nodeGuid, nodeGuid)
}

type fencedInboundMatch struct {
	local, remote *model.Inbound
}

func fencedUsageInbounds(tx *gorm.DB, nodeID int, nodeGuid string, snap *runtime.TrafficSnapshot, fences nodeMoveFences) (map[int]fencedInboundMatch, error) {
	var inbounds []model.Inbound
	if err := tx.Select("id", "enable", "tag", "port", "protocol", "listen", "origin_node_guid", "node_delivered_fp", "up", "down", "last_traffic_reset_time",
		"node_counter_up", "node_counter_down", "node_counter_epoch").
		Where("node_id = ?", nodeID).Find(&inbounds).Error; err != nil {
		return nil, err
	}
	links, err := loadNodeInboundLinks(tx, nodeID)
	if err != nil {
		return nil, err
	}
	// A row the node never took may share its tag with an inbound of the node's own.
	inbounds = slices.DeleteFunc(inbounds, func(ib model.Inbound) bool { return fences.protectsInbound(&ib) || !ib.KnownToNode() })
	byTag := links.pair(inbounds, snap.Inbounds)
	byID := make(map[int]*model.Inbound, len(inbounds))
	byListener := make(map[nodeMoveListener][]*model.Inbound, len(inbounds))
	for i := range inbounds {
		ib := &inbounds[i]
		byID[ib.Id] = ib
		byListener[listenerOf(ib)] = append(byListener[listenerOf(ib)], ib)
	}
	matches := make(map[int]fencedInboundMatch)
	ambiguous := make(map[int]bool)
	for _, remote := range snap.Inbounds {
		if remote == nil || fences.protects(remote.Tag, remote.Port, remote.Protocol, remote.Listen) {
			continue
		}
		master := byTag[remote.Tag]
		if master == nil {
			master = byID[links.byRemote[remote.Id].InboundId]
		}
		if master == nil && slices.Contains(snap.ManagedAliases, remote.Tag) {
			if candidates := byListener[listenerOf(remote)]; len(candidates) == 1 {
				master = candidates[0]
			}
		}
		if master == nil || listenerOf(master) != listenerOf(remote) && !links.vouches(master, refOfInbound(remote)) ||
			nodeSnapshotOriginKey(remote, nodeGuid, nodeGuid) != storedOriginKey(master, nodeID, nodeGuid) {
			continue
		}
		ambiguous[master.Id] = ambiguous[master.Id] || matches[master.Id].remote != nil
		matches[master.Id] = fencedInboundMatch{local: master, remote: remote}
	}
	for id, duplicate := range ambiguous {
		if duplicate {
			delete(matches, id)
		}
	}
	return matches, nil
}
