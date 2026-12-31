package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var nodeSnapshotMergeMu sync.Mutex

type nodeMergeCache struct {
	db                *gorm.DB
	revision          string
	lifecycleRevision string
	central           []model.Inbound
	attached          map[int]map[string]struct{}
	inboundIDs        map[int]int
}

func snapshotInboundMapping(snap *runtime.TrafficSnapshot, central map[string]*model.Inbound) (map[int]int, bool) {
	ids := make(map[int]int, len(snap.Inbounds))
	seen := make(map[int]bool, len(snap.Inbounds))
	for _, ib := range snap.Inbounds {
		if ib == nil || ib.Id <= 0 || ids[ib.Id] != 0 {
			return nil, false
		}
		c := central[ib.Tag]
		if c == nil || seen[c.Id] {
			return nil, false
		}
		ids[ib.Id], seen[c.Id] = c.Id, true
	}
	return ids, true
}

// Resolve the whole association before using any cached counters; tags may be deployed aliases.
func (c *nodeMergeCache) restoreInboundAliases(nodeID int, snap *runtime.TrafficSnapshot, central []model.Inbound) (map[string]*model.Inbound, bool) {
	if len(c.inboundIDs) != len(snap.Inbounds) || len(c.attached) != len(snap.Inbounds) {
		return nil, false
	}
	byID := make(map[int]*model.Inbound, len(central))
	for i := range central {
		byID[central[i].Id] = &central[i]
	}
	aliases := make(map[string]*model.Inbound, len(snap.Inbounds))
	seenIDs, seenCentral := map[int]bool{}, map[int]bool{}
	for _, ib := range snap.Inbounds {
		if ib == nil || ib.Id <= 0 || seenIDs[ib.Id] {
			return nil, false
		}
		stored := byID[c.inboundIDs[ib.Id]]
		if stored == nil || stored.NodeID == nil || *stored.NodeID != nodeID || seenCentral[stored.Id] {
			return nil, false
		}
		if _, known := c.attached[ib.Id]; !known {
			return nil, false
		}
		if _, duplicate := aliases[ib.Tag]; duplicate {
			return nil, false
		}
		if stored.Port != ib.Port || stored.Protocol != ib.Protocol || strings.TrimSpace(stored.Listen) != strings.TrimSpace(ib.Listen) {
			return nil, false
		}
		aliases[ib.Tag], seenIDs[ib.Id], seenCentral[stored.Id] = stored, true, true
	}
	return aliases, true
}

type snapshotClientVersion struct {
	ClientID         int
	SnapshotRevision string
	Elsewhere        bool
}

// Raise PostgreSQL's transaction-local JIT threshold before the membership probe
// while honoring administrator JIT overrides and leaving SQLite untouched.
func raisePostgresSnapshotJITThreshold(db *gorm.DB) error {
	if db == nil || db.Name() != database.DialectPostgres {
		return nil
	}
	return db.Exec(`SELECT CASE
		WHEN current_setting('jit') = 'on'
			AND current_setting('jit_above_cost')::double precision >= 0
			AND current_setting('jit_above_cost')::double precision < 1000000
		THEN set_config('jit_above_cost', '1000000', true)
		ELSE current_setting('jit_above_cost')
	END`).Error
}

func masterSnapshotClientVersions(db *gorm.DB, nodeID int) ([]snapshotClientVersion, error) {
	var clients []snapshotClientVersion
	elsewhereExpr := `EXISTS (
		SELECT 1 FROM client_inbounds other
		JOIN inbounds host ON host.id = other.inbound_id
		WHERE other.client_id = c.id AND (host.node_id IS NULL OR host.node_id <> ?)
	)`
	if db.Name() == database.DialectPostgres {
		// Explicit IS TRUE allows PostgreSQL to hash outside inbound IDs and probe
		// client_inbounds per attached client instead of scanning an ID array linearly.
		elsewhereExpr = `(SELECT 1 FROM client_inbounds other
		WHERE other.client_id = c.id
		  AND (other.inbound_id IN (
		    SELECT id FROM inbounds WHERE node_id IS NULL OR node_id <> ?
		  )) IS TRUE
		LIMIT 1) IS NOT NULL`
	}
	err := db.Raw(`SELECT c.id AS client_id, c.snapshot_revision, `+elsewhereExpr+` AS elsewhere
	FROM (
		SELECT DISTINCT ci.client_id FROM client_inbounds ci
		JOIN inbounds ib ON ib.id = ci.inbound_id WHERE ib.node_id = ?
	) attached JOIN clients c ON c.id = attached.client_id
	ORDER BY c.id`, nodeID, nodeID).Scan(&clients).Error
	return clients, err
}

// fullMasterSnapshotMemberships is the compatibility path when an inbound's
// token is missing or invalid. It is also the baseline for the revision benchmark.
func fullMasterSnapshotMemberships(db *gorm.DB, nodeID int) ([]snapshotMembershipVersion, error) {
	var links []snapshotMembershipVersion
	err := db.Table("client_inbounds ci").Select("ci.*, c.snapshot_revision").
		Joins("JOIN clients c ON c.id = ci.client_id").
		Joins("JOIN inbounds ib ON ib.id = ci.inbound_id").
		Where("ib.node_id = ?", nodeID).Order("ci.inbound_id, ci.client_id").Scan(&links).Error
	return links, err
}

// Database revisions validate both sides before a structural cache can be reused.
func masterSnapshotRevision(db *gorm.DB, nodeID int, snap *runtime.TrafficSnapshot, node *model.Node, selfKey string) (string, []snapshotInboundVersion, bool, error) {
	if snap.StructuralRevision == "" {
		return "", nil, false, nil
	}
	var inboundRows []struct {
		ID                 int
		SnapshotRevision   string
		Up, Down           int64
		NodeCounterUp      int64
		NodeCounterDown    int64
		NodeCounterEpoch   int64
		MembershipRevision string
	}
	if err := db.Table("inbounds ib").
		Select("ib.id, ib.snapshot_revision, ib.up, ib.down, ib.node_counter_up, ib.node_counter_down, ib.node_counter_epoch, COALESCE(m.revision, '') AS membership_revision").
		Joins("LEFT JOIN inbound_membership_revisions m ON m.inbound_id = ib.id").
		Where("ib.node_id = ?", nodeID).Order("ib.id").Scan(&inboundRows).Error; err != nil {
		return "", nil, false, err
	}
	var versions []snapshotInboundVersion
	var membershipTokens []string
	valid := true
	for _, row := range inboundRows {
		versions = append(versions, snapshotInboundVersion{
			ID: row.ID, SnapshotRevision: row.SnapshotRevision, Up: row.Up, Down: row.Down,
			NodeCounterUp: row.NodeCounterUp, NodeCounterDown: row.NodeCounterDown, NodeCounterEpoch: row.NodeCounterEpoch,
		})
		membershipTokens = append(membershipTokens, row.MembershipRevision)
		if token, err := hex.DecodeString(row.MembershipRevision); err != nil || len(token) != 16 {
			valid = false
		}
	}
	if err := raisePostgresSnapshotJITThreshold(db); err != nil {
		return "", nil, false, err
	}
	clients, err := masterSnapshotClientVersions(db, nodeID)
	if err != nil {
		return "", nil, false, err
	}
	var memberships any = membershipTokens
	mode := "membership-v1"
	if !valid {
		mode = "full-memberships"
		memberships, err = fullMasterSnapshotMemberships(db, nodeID)
		if err != nil {
			return "", nil, false, err
		}
	}
	overLimit, err := clientsOverNodeLimit(db, nodeID)
	if err != nil {
		return "", nil, false, err
	}
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	ids := make([]int, 0, len(snap.Inbounds))
	for _, ib := range snap.Inbounds {
		if ib != nil {
			ids = append(ids, ib.Id)
		}
	}
	structural := append([]snapshotInboundVersion(nil), versions...)
	for i := range structural {
		structural[i] = snapshotInboundVersion{ID: structural[i].ID, SnapshotRevision: structural[i].SnapshotRevision}
	}
	aliases := append([]string(nil), snap.ManagedAliases...)
	slices.Sort(aliases)
	for _, v := range []any{snap.StructuralRevision, node.Guid, node.InboundSyncMode, node.InboundTags, selfKey, ids, aliases, snap.HeldBackOrigin, structural, mode, memberships, clients, slices.Sorted(maps.Keys(overLimit))} {
		if err := enc.Encode(v); err != nil {
			return "", nil, false, err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), versions, valid, nil
}

func snapshotLifecycleRevision(rows []xray.ClientTraffic) string {
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	for _, cs := range rows {
		cs.Up = 0
		cs.Down = 0
		cs.LastOnline = 0
		cs.LastSubFetch = 0
		_ = enc.Encode(cs)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func snapshotMembershipMatches(db *gorm.DB, nodeID int, snap *runtime.TrafficSnapshot, central map[string]*model.Inbound, attached map[int]map[string]struct{}) bool {
	var rows []struct {
		InboundID int
		Email     string
	}
	if err := db.Table("client_inbounds ci").Select("ci.inbound_id, c.email").Joins("JOIN clients c ON c.id = ci.client_id").Joins("JOIN inbounds ib ON ib.id = ci.inbound_id").Where("ib.node_id = ?", nodeID).Scan(&rows).Error; err != nil {
		return false
	}
	byInbound := make(map[int]map[string]struct{})
	for _, row := range rows {
		if byInbound[row.InboundID] == nil {
			byInbound[row.InboundID] = make(map[string]struct{})
		}
		byInbound[row.InboundID][strings.ToLower(row.Email)] = struct{}{}
	}
	for _, ib := range snap.Inbounds {
		if ib == nil {
			continue
		}
		c := central[ib.Tag]
		if c == nil {
			return false
		}
		want := attached[ib.Id]
		got := byInbound[c.Id]
		if len(want) != len(got) {
			return false
		}
		for email := range want {
			if _, ok := got[email]; !ok {
				return false
			}
		}
	}
	return true
}

func (s *InboundService) RetainNodeSnapshotCaches(nodes []*model.Node) error {
	active, managed := make(map[int]bool, len(nodes)), make(map[int]bool, len(nodes))
	for _, node := range nodes {
		active[node.Id], managed[node.Id] = node.Enable && node.Status == "online", node.Enable
	}
	return submitTrafficWrite(func() error {
		nodeSnapshotMergeMu.Lock()
		defer nodeSnapshotMergeMu.Unlock()
		for id := range s.snapshotMerges {
			if !active[id] {
				delete(s.snapshotMerges, id)
			}
		}
		maps.DeleteFunc(sharedClientVersions.nodes, func(id int, _ *nodeClientVersions) bool { return !managed[id] })
		return nil
	})
}
