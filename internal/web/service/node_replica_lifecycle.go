package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

const (
	nodeReplicaRetirePage       = 100
	nodeReplicaRetireRetryDelay = 30 * time.Second
	nodeReplicaRetireProbeDelay = 5 * time.Minute

	replicaRetireStateUnsupported = "unsupported_peer"
	replicaRetireStateEnrollment  = "peer_enrollment_changed"
)

var (
	panelGuidCacheMu         sync.RWMutex
	panelGuidCacheGeneration uint64
	panelGuidCacheValue      string
)

func init() {
	runtime.SetMasterGuidProvider(cachedPanelGuid)
}

func cachedPanelGuid() string {
	db := database.GetDB()
	if db == nil {
		return ""
	}
	gen := database.ConnectionGeneration()
	panelGuidCacheMu.RLock()
	if panelGuidCacheGeneration == gen && panelGuidCacheValue != "" {
		val := panelGuidCacheValue
		panelGuidCacheMu.RUnlock()
		return val
	}
	panelGuidCacheMu.RUnlock()

	var setting model.Setting
	if err := db.Select("value").Where("key = ?", "panelGuid").Take(&setting).Error; err == nil {
		if val := strings.TrimSpace(setting.Value); val != "" {
			panelGuidCacheMu.Lock()
			panelGuidCacheGeneration = gen
			panelGuidCacheValue = val
			panelGuidCacheMu.Unlock()
			return val
		}
	}
	return ""
}

// panelGuidForTx reads or initializes the panel's stable GUID inside an existing
// serialized writer transaction so outbound requests and queued retirements agree.
func panelGuidForTx(tx *gorm.DB) (string, error) {
	gen := database.ConnectionGeneration()
	panelGuidCacheMu.RLock()
	if panelGuidCacheGeneration == gen && panelGuidCacheValue != "" {
		val := panelGuidCacheValue
		panelGuidCacheMu.RUnlock()
		return val, nil
	}
	panelGuidCacheMu.RUnlock()

	var setting model.Setting
	err := tx.Select("id", "value").Where("key = ?", "panelGuid").Take(&setting).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	val := strings.TrimSpace(setting.Value)
	if val == "" {
		val = uuid.NewString()
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if err := tx.Create(&model.Setting{Key: "panelGuid", Value: val}).Error; err != nil {
				return "", err
			}
		} else {
			if err := tx.Model(&model.Setting{}).Where("id = ?", setting.Id).Update("value", val).Error; err != nil {
				return "", err
			}
		}
	}
	panelGuidCacheMu.Lock()
	panelGuidCacheGeneration = gen
	panelGuidCacheValue = val
	panelGuidCacheMu.Unlock()
	return val, nil
}

// EnsurePanelGuid guarantees the panel GUID exists in settings before outbound pushes.
func EnsurePanelGuid() string {
	if guid := cachedPanelGuid(); guid != "" {
		return guid
	}
	guid, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		return ""
	}
	guid = strings.TrimSpace(guid)
	if guid != "" {
		gen := database.ConnectionGeneration()
		panelGuidCacheMu.Lock()
		panelGuidCacheGeneration = gen
		panelGuidCacheValue = guid
		panelGuidCacheMu.Unlock()
	}
	return guid
}

type replicaRetirementHintState struct {
	mu         sync.Mutex
	seeded     bool
	generation uint64
	nodes      map[int]time.Time
}

var replicaRetirementHints = &replicaRetirementHintState{
	nodes: make(map[int]time.Time),
}

// NotifyReplicaRetirementsPending marks nodes as having due replica retirements
// so steady-state ticks avoid polling an empty table.
func NotifyReplicaRetirementsPending(nodeIDs ...int) {
	if len(nodeIDs) == 0 {
		return
	}
	replicaRetirementHints.mu.Lock()
	defer replicaRetirementHints.mu.Unlock()
	gen := database.ConnectionGeneration()
	if replicaRetirementHints.generation != gen {
		replicaRetirementHints.generation = gen
		replicaRetirementHints.seeded = false
		clear(replicaRetirementHints.nodes)
	}
	for _, id := range nodeIDs {
		if id > 0 {
			replicaRetirementHints.nodes[id] = time.Time{}
		}
	}
}

// RearmNodeReplicaRetirements allows an upgraded or reconnected node to re-probe
// deferred or unsupported replica retirements on its next clean turn.
func RearmNodeReplicaRetirements(nodeID int) {
	if nodeID <= 0 {
		return
	}
	replicaRetirementHints.mu.Lock()
	defer replicaRetirementHints.mu.Unlock()
	if replicaRetirementHints.generation == database.ConnectionGeneration() {
		if _, tracked := replicaRetirementHints.nodes[nodeID]; tracked {
			replicaRetirementHints.nodes[nodeID] = time.Time{}
		}
	}
}

func clearNodeReplicaRetirementHint(nodeID int) {
	replicaRetirementHints.mu.Lock()
	defer replicaRetirementHints.mu.Unlock()
	delete(replicaRetirementHints.nodes, nodeID)
}

func setNodeReplicaRetirementNextAt(nodeID int, nextAt time.Time) {
	replicaRetirementHints.mu.Lock()
	defer replicaRetirementHints.mu.Unlock()
	if replicaRetirementHints.generation == database.ConnectionGeneration() {
		replicaRetirementHints.nodes[nodeID] = nextAt
	}
}

// NodeHasDueReplicaRetirements returns true when nodeID has pending or probeable
// replica retirement work whose backoff window has elapsed. Steady-state ticks
// perform zero SQL queries when no retirements exist.
func NodeHasDueReplicaRetirements(nodeID int, now time.Time) bool {
	if nodeID <= 0 {
		return false
	}
	gen := database.ConnectionGeneration()
	replicaRetirementHints.mu.Lock()
	needSeed := !replicaRetirementHints.seeded || replicaRetirementHints.generation != gen
	if !needSeed {
		nextAt, ok := replicaRetirementHints.nodes[nodeID]
		replicaRetirementHints.mu.Unlock()
		return ok && (nextAt.IsZero() || !now.Before(nextAt))
	}
	replicaRetirementHints.mu.Unlock()

	db := database.GetDB()
	if db == nil {
		return false
	}
	var pendingIDs []int
	if err := db.Model(&model.NodePendingReplicaRetirement{}).
		Distinct("node_id").
		Where("recovery_state IN ?", []string{"", replicaRetireStateUnsupported}).
		Pluck("node_id", &pendingIDs).Error; err != nil {
		return false
	}

	replicaRetirementHints.mu.Lock()
	defer replicaRetirementHints.mu.Unlock()
	if database.ConnectionGeneration() != gen {
		return false
	}
	if !replicaRetirementHints.seeded || replicaRetirementHints.generation != gen {
		replicaRetirementHints.generation = gen
		replicaRetirementHints.seeded = true
		for _, id := range pendingIDs {
			if _, exists := replicaRetirementHints.nodes[id]; !exists {
				replicaRetirementHints.nodes[id] = time.Time{}
			}
		}
	}
	nextAt, ok := replicaRetirementHints.nodes[nodeID]
	return ok && (nextAt.IsZero() || !now.Before(nextAt))
}

func recordAssignedNodeReplicasTx(tx *gorm.DB, byNode map[int][]int) error {
	if len(byNode) == 0 {
		return nil
	}
	nodeIDs := make([]int, 0, len(byNode))
	allClientIDs := make([]int, 0)
	for nodeID, cids := range byNode {
		if nodeID <= 0 || len(cids) == 0 {
			continue
		}
		nodeIDs = append(nodeIDs, nodeID)
		allClientIDs = append(allClientIDs, cids...)
	}
	if len(nodeIDs) == 0 {
		return nil
	}
	nodeIDs = uniqueInts(nodeIDs)
	allClientIDs = uniqueInts(allClientIDs)

	nodeMeta := make(map[int]struct {
		Guid      string
		CreatedAt int64
	}, len(nodeIDs))
	for _, batch := range chunkInts(nodeIDs, sqlInChunk) {
		var nodes []model.Node
		if err := tx.Select("id", "guid", "created_at").Where("id IN ?", batch).Find(&nodes).Error; err != nil {
			return err
		}
		for _, n := range nodes {
			nodeMeta[n.Id] = struct {
				Guid      string
				CreatedAt int64
			}{Guid: n.Guid, CreatedAt: n.CreatedAt}
		}
	}

	clients := make(map[int]model.ClientRecord, len(allClientIDs))
	for _, batch := range chunkInts(allClientIDs, sqlInChunk) {
		var rows []model.ClientRecord
		if err := tx.Select("id", "email", "created_at", "sub_id").Where("id IN ?", batch).Find(&rows).Error; err != nil {
			return err
		}
		for _, r := range rows {
			clients[r.Id] = r
		}
	}

	now := time.Now().UnixMilli()
	var upserts []model.NodeClientReplica
	for _, nodeID := range nodeIDs {
		meta, ok := nodeMeta[nodeID]
		if !ok {
			continue
		}
		cids := uniqueInts(byNode[nodeID])
		emails := make([]string, 0, len(cids))
		for _, cid := range cids {
			rec, ok := clients[cid]
			if !ok || rec.Email == "" {
				continue
			}
			emails = append(emails, rec.Email)
			upserts = append(upserts, model.NodeClientReplica{
				NodeId:        nodeID,
				ClientId:      cid,
				Email:         rec.Email,
				Identity:      rec.ClientDeleteIdentity(),
				NodeGuid:      meta.Guid,
				NodeCreatedAt: meta.CreatedAt,
				State:         model.NodeClientReplicaStateActive,
				UpdatedAt:     now,
			})
		}
		// Same-peer reattachment cancels/supersedes stale retirement intents.
		for _, batch := range chunkStrings(uniqueStrings(emails), sqlInChunk) {
			if err := tx.Where("node_id = ? AND email IN ?", nodeID, batch).
				Delete(&model.NodePendingReplicaRetirement{}).Error; err != nil {
				return err
			}
		}
	}
	if len(upserts) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "node_id"}, {Name: "client_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"email", "identity", "node_guid", "node_created_at", "state", "updated_at",
		}),
	}).CreateInBatches(upserts, 200).Error
}

func refreshActiveNodeReplicasTx(tx *gorm.DB, records []*model.ClientRecord) error {
	if len(records) == 0 {
		return nil
	}
	now := time.Now().UnixMilli()
	for _, rec := range records {
		if rec == nil || rec.Id <= 0 || rec.Email == "" {
			continue
		}
		if err := tx.Model(&model.NodeClientReplica{}).
			Where("client_id = ? AND state = ?", rec.Id, model.NodeClientReplicaStateActive).
			Updates(map[string]any{
				"email":      rec.Email,
				"identity":   rec.ClientDeleteIdentity(),
				"updated_at": now,
			}).Error; err != nil {
			return err
		}
	}
	return nil
}

// captureDetachedNodeReplicasTx transitions tracked replicas on nodeID from active
// to detached once the client no longer holds any desired link on nodeID.
// Un-dispatched/unconfirmed rows (never pushed while offline) are dropped cleanly.
func captureDetachedNodeReplicasTx(tx *gorm.DB, nodeID int, clientIDs []int) error {
	if nodeID <= 0 || len(clientIDs) == 0 {
		return nil
	}
	clientIDs = uniqueInts(clientIDs)
	stillLinked := make(map[int]struct{})
	for _, batch := range chunkInts(clientIDs, sqlInChunk) {
		var ids []int
		if err := tx.Table("client_inbounds").
			Distinct("client_inbounds.client_id").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Where("client_inbounds.client_id IN ? AND inbounds.node_id = ?", batch, nodeID).
			Pluck("client_inbounds.client_id", &ids).Error; err != nil {
			return err
		}
		for _, id := range ids {
			stillLinked[id] = struct{}{}
		}
	}
	lastLinkGone := make([]int, 0, len(clientIDs))
	for _, cid := range clientIDs {
		if _, alive := stillLinked[cid]; !alive {
			lastLinkGone = append(lastLinkGone, cid)
		}
	}
	if len(lastLinkGone) == 0 {
		return nil
	}

	var tracked []model.NodeClientReplica
	for _, batch := range chunkInts(lastLinkGone, sqlInChunk) {
		var rows []model.NodeClientReplica
		if err := tx.Where("node_id = ? AND client_id IN ?", nodeID, batch).Find(&rows).Error; err != nil {
			return err
		}
		tracked = append(tracked, rows...)
	}
	if len(tracked) == 0 {
		return nil
	}

	var dropIDs []int
	var detachRows []model.NodeClientReplica
	for _, row := range tracked {
		if !row.Dispatched && !row.Confirmed {
			dropIDs = append(dropIDs, row.ClientId)
			continue
		}
		detachRows = append(detachRows, row)
	}
	for _, batch := range chunkInts(dropIDs, sqlInChunk) {
		if err := tx.Where("node_id = ? AND client_id IN ?", nodeID, batch).
			Delete(&model.NodeClientReplica{}).Error; err != nil {
			return err
		}
	}
	if len(detachRows) == 0 {
		return nil
	}

	detachIDs := make([]int, 0, len(detachRows))
	for _, row := range detachRows {
		detachIDs = append(detachIDs, row.ClientId)
	}
	records := make(map[int]model.ClientRecord, len(detachIDs))
	for _, batch := range chunkInts(detachIDs, sqlInChunk) {
		var rows []model.ClientRecord
		if err := tx.Select("id", "email", "created_at", "sub_id").Where("id IN ?", batch).Find(&rows).Error; err != nil {
			return err
		}
		for _, r := range rows {
			records[r.Id] = r
		}
	}
	var node model.Node
	_ = tx.Select("id", "guid", "created_at").Where("id = ?", nodeID).Take(&node).Error

	now := time.Now().UnixMilli()
	for _, row := range detachRows {
		email := row.Email
		identity := row.Identity
		if rec, ok := records[row.ClientId]; ok && row.State == model.NodeClientReplicaStateActive {
			if rec.Email != "" {
				email = rec.Email
			}
			if id := rec.ClientDeleteIdentity(); id != "" {
				identity = id
			}
		}
		nodeGuid := row.NodeGuid
		if nodeGuid == "" && node.Guid != "" {
			nodeGuid = node.Guid
		}
		nodeCreatedAt := row.NodeCreatedAt
		if nodeCreatedAt == 0 && node.CreatedAt != 0 {
			nodeCreatedAt = node.CreatedAt
		}
		if err := tx.Model(&model.NodeClientReplica{}).
			Where("node_id = ? AND client_id = ?", nodeID, row.ClientId).
			Updates(map[string]any{
				"email":           email,
				"identity":        identity,
				"node_guid":       nodeGuid,
				"node_created_at": nodeCreatedAt,
				"state":           model.NodeClientReplicaStateDetached,
				"updated_at":      now,
			}).Error; err != nil {
			return err
		}
	}
	return nil
}

func clearNodeClientReplicasForFullDeleteTx(tx *gorm.DB, nodeID int, emails []string) error {
	if nodeID <= 0 || len(emails) == 0 {
		return nil
	}
	for _, batch := range chunkStrings(uniqueStrings(emails), sqlInChunk) {
		if err := tx.Where("node_id = ? AND email IN ?", nodeID, batch).
			Delete(&model.NodeClientReplica{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ? AND email IN ?", nodeID, batch).
			Delete(&model.NodePendingReplicaRetirement{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// markNodeReplicasDispatched records that outbound push RPCs are being sent for
// the given emails on nodeID so a lost reply still preserves cleanup evidence.
func markNodeReplicasDispatched(nodeID int, emails []string) {
	EnsurePanelGuid()
	if nodeID <= 0 || len(emails) == 0 {
		return
	}
	db := database.GetDB()
	if db == nil {
		return
	}
	emails = uniqueStrings(emails)
	var need int
	if err := db.Model(&model.NodeClientReplica{}).
		Select("1").
		Where("node_id = ? AND state = ? AND dispatched = ? AND email IN ?", nodeID, model.NodeClientReplicaStateActive, false, emails).
		Limit(1).Scan(&need).Error; err != nil || need == 0 {
		return
	}
	now := time.Now().UnixMilli()
	_ = runSerializedTx(func(tx *gorm.DB) error {
		for _, batch := range chunkStrings(emails, sqlInChunk) {
			if err := tx.Model(&model.NodeClientReplica{}).
				Where("node_id = ? AND state = ? AND dispatched = ? AND email IN ?", nodeID, model.NodeClientReplicaStateActive, false, batch).
				Updates(map[string]any{"dispatched": true, "updated_at": now}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func markNodeReplicasConfirmed(nodeID int, emails []string) {
	if nodeID <= 0 || len(emails) == 0 {
		return
	}
	db := database.GetDB()
	if db == nil {
		return
	}
	emails = uniqueStrings(emails)
	var need int
	if err := db.Model(&model.NodeClientReplica{}).
		Select("1").
		Where("node_id = ? AND state = ? AND confirmed = ? AND email IN ?", nodeID, model.NodeClientReplicaStateActive, false, emails).
		Limit(1).Scan(&need).Error; err != nil || need == 0 {
		return
	}
	now := time.Now().UnixMilli()
	_ = runSerializedTx(func(tx *gorm.DB) error {
		for _, batch := range chunkStrings(emails, sqlInChunk) {
			if err := tx.Model(&model.NodeClientReplica{}).
				Where("node_id = ? AND state = ? AND confirmed = ? AND email IN ?", nodeID, model.NodeClientReplicaStateActive, false, batch).
				Updates(map[string]any{"dispatched": true, "confirmed": true, "updated_at": now}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func markNodeAllActiveReplicasDispatched(nodeID int) {
	EnsurePanelGuid()
	if nodeID <= 0 {
		return
	}
	db := database.GetDB()
	if db == nil {
		return
	}
	var need int
	if err := db.Model(&model.NodeClientReplica{}).
		Select("1").
		Where("node_id = ? AND state = ? AND dispatched = ?", nodeID, model.NodeClientReplicaStateActive, false).
		Limit(1).Scan(&need).Error; err != nil || need == 0 {
		return
	}
	now := time.Now().UnixMilli()
	_ = runSerializedTx(func(tx *gorm.DB) error {
		return tx.Model(&model.NodeClientReplica{}).
			Where("node_id = ? AND state = ? AND dispatched = ?", nodeID, model.NodeClientReplicaStateActive, false).
			Updates(map[string]any{"dispatched": true, "updated_at": now}).Error
	})
}

func markNodeInboundReplicasConfirmed(nodeID, inboundID int) {
	if nodeID <= 0 || inboundID <= 0 {
		return
	}
	db := database.GetDB()
	if db == nil {
		return
	}
	var need int
	if err := db.Model(&model.NodeClientReplica{}).
		Select("1").
		Where("node_id = ? AND state = ? AND confirmed = ?", nodeID, model.NodeClientReplicaStateActive, false).
		Limit(1).Scan(&need).Error; err != nil || need == 0 {
		return
	}
	now := time.Now().UnixMilli()
	_ = runSerializedTx(func(tx *gorm.DB) error {
		linked := tx.Model(&model.ClientInbound{}).Select("client_id").Where("inbound_id = ?", inboundID)
		return tx.Model(&model.NodeClientReplica{}).
			Where("node_id = ? AND state = ? AND confirmed = ? AND client_id IN (?)", nodeID, model.NodeClientReplicaStateActive, false, linked).
			Updates(map[string]any{"dispatched": true, "confirmed": true, "updated_at": now}).Error
	})
}

func confirmObservedNodeReplicasTx(tx *gorm.DB, nodeID int, emails []string) error {
	if nodeID <= 0 || len(emails) == 0 {
		return nil
	}
	var need int
	if err := tx.Model(&model.NodeClientReplica{}).
		Select("1").
		Where("node_id = ? AND state = ? AND confirmed = ?", nodeID, model.NodeClientReplicaStateActive, false).
		Limit(1).Scan(&need).Error; err != nil || need == 0 {
		return err
	}
	now := time.Now().UnixMilli()
	for _, batch := range chunkStrings(uniqueStrings(emails), sqlInChunk) {
		if err := tx.Model(&model.NodeClientReplica{}).
			Where("node_id = ? AND state = ? AND confirmed = ? AND email IN ?", nodeID, model.NodeClientReplicaStateActive, false, batch).
			Updates(map[string]any{"dispatched": true, "confirmed": true, "updated_at": now}).Error; err != nil {
			return err
		}
	}
	return nil
}

// promoteClientReplicaRetirementsTx promotes verified/dispatched former-peer
// associations for explicitly deleted master clients into scoped conditional
// retirement work in the same final-delete transaction.
func promoteClientReplicaRetirementsTx(tx *gorm.DB, clientIDs []int) ([]int, error) {
	if len(clientIDs) == 0 {
		return nil, nil
	}
	clientIDs = uniqueInts(clientIDs)
	var replicas []model.NodeClientReplica
	for _, batch := range chunkInts(clientIDs, sqlInChunk) {
		var rows []model.NodeClientReplica
		if err := tx.Where("client_id IN ?", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		replicas = append(replicas, rows...)
	}
	if len(replicas) == 0 {
		return nil, nil
	}

	eligible := make([]model.NodeClientReplica, 0, len(replicas))
	nodeIDs := make([]int, 0)
	byNodeEmails := make(map[int][]string)
	for _, rep := range replicas {
		if (!rep.Dispatched && !rep.Confirmed) || rep.NodeId <= 0 || rep.Email == "" || rep.Identity == "" {
			continue
		}
		eligible = append(eligible, rep)
		nodeIDs = append(nodeIDs, rep.NodeId)
		byNodeEmails[rep.NodeId] = append(byNodeEmails[rep.NodeId], rep.Email)
	}

	var promotedNodes []int
	if len(eligible) > 0 {
		nodeIDs = uniqueInts(nodeIDs)
		existingNodes := make(map[int]model.Node, len(nodeIDs))
		for _, batch := range chunkInts(nodeIDs, sqlInChunk) {
			var nodes []model.Node
			if err := tx.Select("id", "guid", "created_at").Where("id IN ?", batch).Find(&nodes).Error; err != nil {
				return nil, err
			}
			for _, n := range nodes {
				existingNodes[n.Id] = n
			}
		}

		// Skip any (node_id, email) already covered by an active permanent full delete.
		type nodeEmailKey struct {
			nodeID int
			email  string
		}
		covered := make(map[nodeEmailKey]struct{})
		for nodeID, emails := range byNodeEmails {
			for _, batch := range chunkStrings(uniqueStrings(emails), sqlInChunk) {
				var existing []string
				if err := tx.Model(&model.NodePendingClientDelete{}).
					Where("node_id = ? AND email IN ?", nodeID, batch).
					Pluck("email", &existing).Error; err != nil {
					return nil, err
				}
				for _, em := range existing {
					covered[nodeEmailKey{nodeID: nodeID, email: em}] = struct{}{}
				}
			}
		}

		masterGuid, err := panelGuidForTx(tx)
		if err != nil {
			return nil, err
		}
		now := time.Now().UnixMilli()
		generation := uuid.NewString()
		toQueue := make([]model.NodePendingReplicaRetirement, 0, len(eligible))
		seenNode := make(map[int]struct{})
		for _, rep := range eligible {
			node, ok := existingNodes[rep.NodeId]
			if !ok {
				continue
			}
			if _, skip := covered[nodeEmailKey{nodeID: rep.NodeId, email: rep.Email}]; skip {
				continue
			}
			nodeGuid := rep.NodeGuid
			if nodeGuid == "" {
				nodeGuid = node.Guid
			}
			nodeCreatedAt := rep.NodeCreatedAt
			if nodeCreatedAt == 0 {
				nodeCreatedAt = node.CreatedAt
			}
			toQueue = append(toQueue, model.NodePendingReplicaRetirement{
				NodeId:        rep.NodeId,
				Email:         rep.Email,
				ClientId:      rep.ClientId,
				Generation:    generation,
				Identity:      rep.Identity,
				MasterGuid:    masterGuid,
				NodeGuid:      nodeGuid,
				NodeCreatedAt: nodeCreatedAt,
				LastAttemptAt: 0,
				QueuedAt:      now,
				RecoveryState: "",
			})
			if _, seen := seenNode[rep.NodeId]; !seen {
				seenNode[rep.NodeId] = struct{}{}
				promotedNodes = append(promotedNodes, rep.NodeId)
			}
		}
		if len(toQueue) > 0 {
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "node_id"}, {Name: "email"}},
				DoUpdates: clause.AssignmentColumns([]string{
					"client_id", "generation", "identity", "master_guid",
					"node_guid", "node_created_at", "last_attempt_at", "queued_at", "recovery_state",
				}),
			}).CreateInBatches(toQueue, 200).Error; err != nil {
				return nil, err
			}
		}
	}

	for _, batch := range chunkInts(clientIDs, sqlInChunk) {
		if err := tx.Where("client_id IN ?", batch).Delete(&model.NodeClientReplica{}).Error; err != nil {
			return nil, err
		}
	}
	return promotedNodes, nil
}

func sameNodeReplicaRetirement(db *gorm.DB, row model.NodePendingReplicaRetirement) *gorm.DB {
	return db.Model(&model.NodePendingReplicaRetirement{}).
		Where("node_pending_replica_retirements.node_id = ? AND node_pending_replica_retirements.email = ? AND node_pending_replica_retirements.generation = ?",
			row.NodeId, row.Email, row.Generation)
}

// DeliverNodeReplicaRetirements processes one bounded page of post-detach conditional
// replica retirements for a clean peer under an exclusive node turn. Failures or
// conflicts are recorded on the retirement rows and never mark the node config-dirty.
func (s *InboundService) DeliverNodeReplicaRetirements(ctx context.Context, rt *runtime.Remote, n *model.Node) error {
	if rt == nil || n == nil || n.Id <= 0 {
		return nil
	}
	nodeID := n.Id
	turn := reserveNodeConfigTurn(nodeID, 0, nodeReplicaRetire)
	defer turn.release()
	if !turn.wait(ctx) {
		return ctx.Err()
	}
	db := database.GetDB().WithContext(ctx)
	current, err := loadCurrentNodeScope(ctx, n)
	if err != nil {
		return err
	}
	// Never run replica-only retirement while config changes or detaches are pending.
	if current.ConfigDirty {
		return nil
	}
	fences, err := readNodeMoveFences(db, nodeID)
	if err != nil {
		return err
	}
	now := time.Now()
	retryCutoff := now.Add(-nodeReplicaRetireRetryDelay).UnixNano()
	probeCutoff := now.Add(-nodeReplicaRetireProbeDelay).UnixNano()

	var rows []model.NodePendingReplicaRetirement
	q := db.Where("node_id = ? AND ((recovery_state = '' AND last_attempt_at <= ?) OR (recovery_state = ? AND last_attempt_at <= ?))",
		nodeID, retryCutoff, replicaRetireStateUnsupported, probeCutoff)
	if len(fences.inbounds) > 0 {
		q = q.Where("LOWER(email) NOT IN (?)", fences.clientMemberships(db).Select("LOWER(client.email)"))
	}
	if err := q.Order("last_attempt_at, email").Limit(nodeReplicaRetirePage).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) > 0 {
		sendCtx, cancel := context.WithTimeout(ctx, nodeClientPushTimeout)
		defer cancel()
		for _, row := range rows {
			if err := sendCtx.Err(); err != nil {
				break
			}
			if err := runSerializedTxContextThen(sendCtx, func(tx *gorm.DB) error {
				return sameNodeReplicaRetirement(tx, row).Update("last_attempt_at", time.Now().UnixNano()).Error
			}, nil); err != nil {
				return err
			}
			if err := applyNodeReplicaRetirement(sendCtx, rt, &current, row); err != nil {
				logger.Debugf("node replica retirement: node_id=%d err=%v", nodeID, err)
				if sendCtx.Err() != nil {
					break
				}
			}
		}
	}
	return refreshNodeReplicaRetirementHint(db, nodeID)
}

func applyNodeReplicaRetirement(ctx context.Context, rt *runtime.Remote, node *model.Node, row model.NodePendingReplicaRetirement) error {
	db := database.GetDB().WithContext(ctx)

	// Guard against peer rebind/re-enrollment before touching the network.
	if (row.NodeCreatedAt != 0 && node.CreatedAt != row.NodeCreatedAt) ||
		(row.NodeGuid != "" && node.Guid != "" && node.Guid != row.NodeGuid) {
		return quarantineNodeReplicaRetirement(ctx, row, replicaRetireStateEnrollment)
	}

	var state struct {
		Desired bool
	}
	res := sameNodeReplicaRetirement(db, row).
		Select("EXISTS (" +
			"SELECT 1 FROM client_inbounds JOIN inbounds ON inbounds.id = client_inbounds.inbound_id " +
			"WHERE client_inbounds.client_id = clients.id AND inbounds.node_id = node_pending_replica_retirements.node_id) AS desired").
		Joins("LEFT JOIN clients ON clients.email = node_pending_replica_retirements.email").
		Limit(1).Scan(&state)
	if res.Error != nil || res.RowsAffected == 0 {
		return res.Error
	}
	if state.Desired {
		return deleteNodeReplicaRetirement(ctx, row)
	}

	recheckLegacy := row.RecoveryState == replicaRetireStateUnsupported
	supported, err := rt.SupportsConditionalReplicaRetire(ctx, recheckLegacy)
	if err != nil {
		return err
	}
	if !supported {
		return quarantineNodeReplicaRetirement(ctx, row, replicaRetireStateUnsupported)
	}

	applied, err := rt.RetireManagedReplica(ctx, runtime.RetireReplicaRequest{
		Email:      row.Email,
		Identity:   row.Identity,
		MasterGuid: row.MasterGuid,
	})
	if err != nil {
		if errors.Is(err, runtime.ErrReplicaRetireUnsupported) {
			return quarantineNodeReplicaRetirement(ctx, row, replicaRetireStateUnsupported)
		}
		var conflict runtime.ReplicaRetireConflict
		if errors.As(err, &conflict) {
			return quarantineNodeReplicaRetirement(ctx, row, string(conflict))
		}
		return err
	}
	if applied.DownstreamPending {
		if row.RecoveryState != "" {
			_ = quarantineNodeReplicaRetirement(ctx, row, "")
		}
		return applied.DeletePendingReason
	}
	return deleteNodeReplicaRetirement(ctx, row)
}

func deleteNodeReplicaRetirement(ctx context.Context, row model.NodePendingReplicaRetirement) error {
	return runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		return sameNodeReplicaRetirement(tx, row).Delete(&model.NodePendingReplicaRetirement{}).Error
	}, nil)
}

func quarantineNodeReplicaRetirement(ctx context.Context, row model.NodePendingReplicaRetirement, state string) error {
	return runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		return sameNodeReplicaRetirement(tx, row).Update("recovery_state", state).Error
	}, nil)
}

func refreshNodeReplicaRetirementHint(db *gorm.DB, nodeID int) error {
	var backlog struct {
		Remaining int
		NextTurn  int64
	}
	if err := db.Model(&model.NodePendingReplicaRetirement{}).
		Where("node_id = ? AND recovery_state IN ?", nodeID, []string{"", replicaRetireStateUnsupported}).
		Select("COUNT(*) AS remaining, COALESCE(MIN(last_attempt_at + CASE WHEN recovery_state = '' THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END), 0) AS next_turn",
			nodeReplicaRetireRetryDelay.Nanoseconds(), nodeReplicaRetireProbeDelay.Nanoseconds()).
		Scan(&backlog).Error; err != nil {
		return err
	}
	if backlog.Remaining == 0 {
		clearNodeReplicaRetirementHint(nodeID)
		return nil
	}
	if backlog.NextTurn <= 0 {
		setNodeReplicaRetirementNextAt(nodeID, time.Time{})
	} else {
		setNodeReplicaRetirementNextAt(nodeID, time.Unix(0, backlog.NextTurn))
	}
	return nil
}

func uniqueStrings(items []string) []string {
	if len(items) <= 1 {
		return items
	}
	out := slices.Clone(items)
	slices.Sort(out)
	return slices.Compact(out)
}
