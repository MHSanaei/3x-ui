package service

import (
	"context"
	"errors"
	"slices"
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
	nodeReplicaRetireRetryDelay = 5 * time.Second
	nodeReplicaRetireProbeDelay = 5 * time.Minute

	replicaRetireStateUnsupported = "unsupported_peer"
	replicaRetireStateEnrollment  = "peer_enrollment_changed"
)

// replicaRetireProbeStates pass without this panel's help, so they are asked again at the
// probe delay. An owner, identity or enrollment refusal needs an operator and stays.
var replicaRetireProbeStates = []string{
	replicaRetireStateUnsupported,
	string(runtime.ReplicaConflictHasMemberships),
	string(runtime.ReplicaConflictChildConflict),
}

func openReplicaRetirements(db *gorm.DB) *gorm.DB {
	return db.Model(&model.NodePendingReplicaRetirement{}).
		Where("recovery_state IN ?", append([]string{""}, replicaRetireProbeStates...))
}

type replicaRetirementHintState struct {
	mu         sync.Mutex
	seeded     bool
	generation uint64
	nodes      map[int]time.Time
	revisions  map[int]uint64
}

func (h *replicaRetirementHintState) resetLocked(gen uint64) {
	h.generation = gen
	h.seeded = false
	clear(h.nodes)
	clear(h.revisions)
}

var (
	replicaRetirementHints = &replicaRetirementHintState{
		nodes:     make(map[int]time.Time),
		revisions: make(map[int]uint64),
	}
	testAfterReplicaHintQuery func(nodeID int)
)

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
		replicaRetirementHints.resetLocked(gen)
	}
	for _, id := range nodeIDs {
		if id > 0 {
			replicaRetirementHints.revisions[id]++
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
			replicaRetirementHints.revisions[nodeID]++
			replicaRetirementHints.nodes[nodeID] = time.Time{}
		}
	}
}

func clearNodeReplicaRetirementHint(nodeID int) {
	replicaRetirementHints.mu.Lock()
	defer replicaRetirementHints.mu.Unlock()
	replicaRetirementHints.revisions[nodeID]++
	delete(replicaRetirementHints.nodes, nodeID)
}

func snapshotNodeReplicaRetirementRevision(nodeID int) (uint64, uint64) {
	replicaRetirementHints.mu.Lock()
	defer replicaRetirementHints.mu.Unlock()
	gen := database.ConnectionGeneration()
	if replicaRetirementHints.generation != gen {
		replicaRetirementHints.resetLocked(gen)
	}
	return gen, replicaRetirementHints.revisions[nodeID]
}

func publishNodeReplicaRetirementHint(nodeID int, expectedGen, expectedRev uint64, remaining int, nextAt time.Time) {
	replicaRetirementHints.mu.Lock()
	defer replicaRetirementHints.mu.Unlock()
	if database.ConnectionGeneration() != expectedGen ||
		replicaRetirementHints.generation != expectedGen ||
		replicaRetirementHints.revisions[nodeID] != expectedRev {
		return
	}
	if remaining == 0 {
		delete(replicaRetirementHints.nodes, nodeID)
		return
	}
	replicaRetirementHints.nodes[nodeID] = nextAt
}

// NodeHasDueReplicaRetirements reports whether nodeID has due retirement work;
// steady-state ticks perform zero SQL queries when no retirements exist.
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
	if err := openReplicaRetirements(db).Distinct("node_id").
		Pluck("node_id", &pendingIDs).Error; err != nil {
		return false
	}

	replicaRetirementHints.mu.Lock()
	defer replicaRetirementHints.mu.Unlock()
	if database.ConnectionGeneration() != gen {
		return false
	}
	if replicaRetirementHints.generation != gen {
		replicaRetirementHints.resetLocked(gen)
	}
	if !replicaRetirementHints.seeded {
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

// promoteClientReplicaRetirementsTx queues scoped conditional retirements for
// frozen former-peer associations in the explicit final-delete transaction.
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
		if rep.NodeId <= 0 || rep.Email == "" || rep.Identity == "" {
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

		masterGuid, err := (&SettingService{}).GetPanelGuidInTx(tx)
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

// DeliverNodeReplicaRetirements processes one bounded retirement page on a clean
// peer under an exclusive node turn without ever marking the node config-dirty.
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
	q := db.Where("node_id = ? AND ((recovery_state = '' AND last_attempt_at <= ?) OR (recovery_state IN ? AND last_attempt_at <= ?))",
		nodeID, retryCutoff, replicaRetireProbeStates, probeCutoff)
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
	expectedGen, expectedRev := snapshotNodeReplicaRetirementRevision(nodeID)
	var backlog struct {
		Remaining int
		NextTurn  int64
	}
	if err := openReplicaRetirements(db).Where("node_id = ?", nodeID).
		Select("COUNT(*) AS remaining, COALESCE(MIN(last_attempt_at + CASE WHEN recovery_state = '' THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END), 0) AS next_turn",
			nodeReplicaRetireRetryDelay.Nanoseconds(), nodeReplicaRetireProbeDelay.Nanoseconds()).
		Scan(&backlog).Error; err != nil {
		return err
	}
	if hook := testAfterReplicaHintQuery; hook != nil {
		hook(nodeID)
	}
	var nextAt time.Time
	if backlog.NextTurn > 0 {
		nextAt = time.Unix(0, backlog.NextTurn)
	}
	publishNodeReplicaRetirementHint(nodeID, expectedGen, expectedRev, backlog.Remaining, nextAt)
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
