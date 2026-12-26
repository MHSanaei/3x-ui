package service

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var ErrNodeReconcileSuperseded = errors.New("node configuration changed during reconciliation")

// NodeConfigFence is shared by a peer's two scheduled workers. Transitions
// run on the traffic writer, with all remote I/O between the transitions.
type NodeConfigFence struct {
	phase  atomic.Pointer[nodeConfigPhase]
	legacy *legacyCounterObservation // guarded by nodeSnapshotMergeMu
}

type sharedNodeConfigFence struct {
	fence        *NodeConfigFence
	generation   uint64
	enrollment   model.Node
	leases       int
	prunePending bool
}

var (
	nodeConfigFencesMu sync.Mutex
	nodeConfigFences   = make(map[int][]*sharedNodeConfigFence)
)

func sameSharedFenceEnrollment(stored, current *model.Node) bool {
	if stored == nil || current == nil || !runtime.SameNodeBinding(stored, current) {
		return false
	}
	return stored.Guid == "" || current.Guid == "" || stored.Guid == current.Guid
}

// Caller holds nodeConfigFencesMu. Prefers exact GUID match over unknown-GUID wildcard.
func findSharedFenceEntry(bucket []*sharedNodeConfigFence, gen uint64, node *model.Node) *sharedNodeConfigFence {
	var wildcard *sharedNodeConfigFence
	wildcards := 0
	for _, entry := range bucket {
		if entry.generation != gen || !sameSharedFenceEnrollment(&entry.enrollment, node) {
			continue
		}
		if entry.enrollment.Guid == node.Guid {
			return entry
		}
		wildcard = entry
		wildcards++
	}
	if wildcards == 1 {
		return wildcard
	}
	return nil
}

// Caller holds nodeConfigFencesMu.
func removeSharedFenceEntry(nodeID int, target *sharedNodeConfigFence) {
	bucket := nodeConfigFences[nodeID]
	next := bucket[:0]
	for _, entry := range bucket {
		if entry != target {
			next = append(next, entry)
		}
	}
	if len(next) == 0 {
		delete(nodeConfigFences, nodeID)
		return
	}
	nodeConfigFences[nodeID] = next
}

// AcquireNodeConfigFence returns the shared fence for an active enrolled node incarnation
// and holds a lease until the returned release callback runs. Never overwrites another
// incarnation's live fence when an older sample arrives concurrently.
func AcquireNodeConfigFence(node *model.Node) (*NodeConfigFence, func()) {
	if node == nil || node.Id <= 0 {
		return &NodeConfigFence{}, func() {}
	}
	gen := database.ConnectionGeneration()
	nodeConfigFencesMu.Lock()
	entry := findSharedFenceEntry(nodeConfigFences[node.Id], gen, node)
	if entry == nil {
		entry = &sharedNodeConfigFence{
			fence:      &NodeConfigFence{},
			generation: gen,
			enrollment: *node,
		}
		nodeConfigFences[node.Id] = append(nodeConfigFences[node.Id], entry)
	} else {
		if entry.enrollment.Guid == "" && node.Guid != "" {
			entry.enrollment.Guid = node.Guid
		}
		entry.prunePending = false
	}
	entry.leases++
	fence := entry.fence
	nodeID := node.Id
	nodeConfigFencesMu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			nodeConfigFencesMu.Lock()
			defer nodeConfigFencesMu.Unlock()
			entry.leases--
			if entry.leases <= 0 && entry.prunePending {
				removeSharedFenceEntry(nodeID, entry)
			}
		})
	}
	return fence, release
}

// ExistingNodeConfigFence returns the shared fence for node if it matches the active
// DB generation and node enrollment, without allocating a new entry.
func ExistingNodeConfigFence(node *model.Node) *NodeConfigFence {
	if node == nil || node.Id <= 0 {
		return nil
	}
	gen := database.ConnectionGeneration()
	nodeConfigFencesMu.Lock()
	defer nodeConfigFencesMu.Unlock()
	entry := findSharedFenceEntry(nodeConfigFences[node.Id], gen, node)
	if entry == nil {
		return nil
	}
	return entry.fence
}

// PruneSharedNodeConfigFences removes entries for deleted, disabled, restored, or
// obsolete incarnations once no active job worker or scoped import holds a lease.
func PruneSharedNodeConfigFences(active map[int]*model.Node) {
	gen := database.ConnectionGeneration()
	nodeConfigFencesMu.Lock()
	defer nodeConfigFencesMu.Unlock()
	for id, bucket := range nodeConfigFences {
		current, ok := active[id]
		var matched *sharedNodeConfigFence
		if ok && current != nil {
			matched = findSharedFenceEntry(bucket, gen, current)
		}
		next := bucket[:0]
		for _, entry := range bucket {
			keep := ok && entry.generation == gen && (current == nil || entry == matched)
			if keep {
				if current != nil && entry.enrollment.Guid == "" && current.Guid != "" {
					entry.enrollment.Guid = current.Guid
				}
				entry.prunePending = false
				next = append(next, entry)
				continue
			}
			if entry.leases > 0 {
				entry.prunePending = true
				next = append(next, entry)
			}
		}
		if len(next) == 0 {
			delete(nodeConfigFences, id)
		} else {
			nodeConfigFences[id] = next
		}
	}
}

type nodeConfigPhase struct {
	applying            bool
	awaitingObservation bool
}

type NodeSnapshotAuthority struct {
	fence      *NodeConfigFence
	phase      *nodeConfigPhase
	dirty      bool
	dirtyAt    int64
	adoptedAt  int64
	generation uint64
	reset      *nodeResetDelivery
	resetEpoch uint64
	adopt      bool
	metrics    *runtime.TrafficSnapshot
	configured [][]model.Client
	move       NodeMovePollStamp
	domains    map[string]legacyCounterDomain
}

func loadCurrentNodeScope(ctx context.Context, node *model.Node) (model.Node, error) {
	row, err := loadNodeMergeScope(database.GetDB().WithContext(ctx), node.Id, node)
	if err == nil && !runtime.SameNodeEnrollment(node, &row) {
		err = ErrIneligibleNodeSnapshot
	}
	return row, err
}

// ScheduledRemote validates the dispatch sample and prevents an old worker
// from replacing an installed runtime for a newer binding.
func ScheduledRemote(ctx context.Context, mgr *runtime.Manager, node *model.Node) (*runtime.Remote, error) {
	verify := func() error {
		_, err := loadCurrentNodeScope(ctx, node)
		return err
	}
	if err := verify(); err != nil {
		return nil, err
	}
	return mgr.RemoteForVerified(node, verify)
}

func (f *NodeConfigFence) Capture(ctx context.Context, node *model.Node) (NodeSnapshotAuthority, error) {
	// Read the phase before the database. A transition during either read
	// can only make this sample lose authority in the writer.
	reset := resetDeliveryFor(node.Id)
	a := NodeSnapshotAuthority{
		fence: f, phase: f.phase.Load(), generation: database.ConnectionGeneration(),
		reset: reset, resetEpoch: reset.epoch.Load(),
	}
	row, err := loadCurrentNodeScope(ctx, node)
	a.dirty, a.dirtyAt, a.adoptedAt = row.ConfigDirty, row.ConfigDirtyAt, row.InboundsAdoptedAt
	return a, err
}

func (a *NodeSnapshotAuthority) MayAdopt() bool {
	return !a.dirty && (a.phase == nil || !a.phase.applying && !a.phase.awaitingObservation)
}

// IsObservedClean reports whether the node is neither applying config nor
// awaiting its first post-apply traffic observation.
func (f *NodeConfigFence) IsObservedClean() bool {
	if f == nil {
		return true
	}
	phase := f.phase.Load()
	return phase == nil || (!phase.applying && !phase.awaitingObservation)
}

func (a *NodeSnapshotAuthority) matchesCleanPhase(row model.Node) bool {
	return a.generation == database.ConnectionGeneration() &&
		!a.dirty && !row.ConfigDirty && row.ConfigDirtyAt == a.dirtyAt &&
		row.InboundsAdoptedAt == a.adoptedAt && a.phase == a.fence.phase.Load() &&
		(a.phase == nil || !a.phase.applying)
}

func (a *NodeSnapshotAuthority) permitsConfig(row model.Node) bool {
	return a.matchesCleanPhase(row) && (a.phase == nil || !a.phase.awaitingObservation)
}

func (a *NodeSnapshotAuthority) observedFresh(row model.Node) {
	// Even a full snapshot on a legacy node is not an acknowledgment. As
	// before, the first clean observation after an apply has no authority.
	if a.phase != nil && a.phase.awaitingObservation && a.matchesCleanPhase(row) {
		a.fence.phase.Store(&nodeConfigPhase{})
	}
}

func (a *NodeSnapshotAuthority) lockReset() (func(), error) {
	if a.generation != database.ConnectionGeneration() {
		return nil, ErrDatabaseRestoring
	}
	select {
	case a.reset.gate <- struct{}{}:
		if a.resetEpoch == a.reset.epoch.Load() {
			return func() { <-a.reset.gate }, nil
		}
		<-a.reset.gate
	default:
	}
	return nil, ErrStaleNodeAccountingSnapshot
}

func loadLockedNodeScope(tx *gorm.DB, sampled *model.Node) (model.Node, error) {
	if tx.Name() == database.DialectPostgres {
		tx = tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"})
	}
	row, err := loadNodeMergeScope(tx, sampled.Id, sampled)
	if err == nil && !runtime.SameNodeEnrollment(sampled, &row) {
		err = ErrIneligibleNodeSnapshot
	}
	return row, err
}

// beginNodeAccountingTx acquires the maintenance fence before locking the node
// row in the same Repeatable Read transaction (#7534, #7537).
func beginNodeAccountingTx(ctx context.Context, db *gorm.DB, sampled *model.Node, lockNodeEarly bool) (*gorm.DB, model.Node, error) {
	var tx *gorm.DB
	if db.Name() == database.DialectPostgres {
		tx = db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	} else {
		tx = db.WithContext(ctx).Begin()
	}
	if tx.Error != nil {
		return nil, model.Node{}, tx.Error
	}
	if err := database.LockPostgresWriter(tx); err != nil {
		return tx, model.Node{}, err
	}
	if lockNodeEarly && sampled != nil && tx.Name() == database.DialectPostgres {
		locked, err := loadLockedNodeScope(tx, sampled)
		if err != nil {
			return tx, model.Node{}, err
		}
		return tx, locked, nil
	}
	return tx, model.Node{}, nil
}

// MergeScheduledNodeTraffic publishes verified metrics after accounting commits.
// Adoption requires separate configuration authority.
func (s *InboundService) MergeScheduledNodeTraffic(ctx context.Context, node *model.Node, snap *runtime.TrafficSnapshot,
	poll xray.NodeOnlinePoll, observedAt time.Time, move NodeMovePollStamp, authority NodeSnapshotAuthority, adopt bool, publish func(*runtime.TrafficSnapshot),
) (bool, error) {
	authority.adopt = adopt
	authority.move = move
	if snap != nil && (snap.StructuralRevision == "" || !authority.MayAdopt()) {
		authority.configured = parseFencedUsageClients(snap)
		if snap.StructuralRevision == "" {
			authority.domains = legacyCounterDomains(snap, authority.configured)
		}
	}
	return s.mergeNodeTrafficWithAuthority(ctx, node.Id, snap, false, false, node, &poll, observedAt, &move, &authority, publish)
}

func (s *InboundService) ReconcileScheduledNode(ctx context.Context, mgr *runtime.Manager, sampled *model.Node, fence *NodeConfigFence) (cleared bool, dirtyAt int64, err error) {
	// Reserve only after receiving a configuration worker. Earlier foreground
	// work keeps its order, while later deltas can converge through this turn.
	turn := reserveNodeConfigTurn(sampled.Id, 0, nodeFullReconcile)
	defer turn.release()
	if !turn.wait(ctx) {
		return false, 0, ctx.Err()
	}
	if turn.generation != database.ConnectionGeneration() {
		return false, 0, ErrNodeReconcileSuperseded
	}
	// Client mutations that folded into this turn may have advanced dirtyAt.
	node, err := loadCurrentNodeScope(ctx, sampled)
	if err != nil {
		return false, dirtyAt, err
	}
	if !node.ConfigDirty || node.InboundsAdoptedAt != sampled.InboundsAdoptedAt {
		return false, 0, ErrNodeReconcileSuperseded
	}
	dirtyAt = node.ConfigDirtyAt
	rt, err := ScheduledRemote(ctx, mgr, &node)
	if err != nil {
		return false, dirtyAt, err
	}
	move, err := ReadNodeMovePollStamp(ctx, node.Id)
	if err != nil {
		return false, dirtyAt, err
	}
	recheck := func() error {
		if turn.generation != database.ConnectionGeneration() {
			return ErrNodeReconcileSuperseded
		}
		current, err := loadCurrentNodeScope(ctx, &node)
		if err != nil {
			return err
		}
		if !current.ConfigDirty || current.ConfigDirtyAt != node.ConfigDirtyAt || current.InboundsAdoptedAt != node.InboundsAdoptedAt {
			return ErrNodeReconcileSuperseded
		}
		latest, err := ReadNodeMovePollStamp(ctx, node.Id)
		if err != nil {
			return err
		}
		if latest.generation != move.generation || !slices.Equal(latest.jobs, move.jobs) {
			return ErrNodeReconcileSuperseded
		}
		return nil
	}
	active := &nodeConfigPhase{applying: true}
	if err := submitTrafficWriteContext(ctx, func() error {
		nodeSnapshotMergeMu.Lock()
		defer nodeSnapshotMergeMu.Unlock()
		if err := recheck(); err != nil {
			return err
		}
		fence.phase.Store(active)
		return nil
	}, true); err != nil {
		return false, dirtyAt, err
	}
	defer fence.phase.CompareAndSwap(active, &nodeConfigPhase{awaitingObservation: true})
	if err := s.reconcileNode(ctx, rt, &node, turn.generation, recheck); err != nil {
		return false, dirtyAt, err
	}
	if err := recheck(); err != nil {
		return false, dirtyAt, err
	}
	err = submitTrafficWriteContext(ctx, func() error {
		nodeSnapshotMergeMu.Lock()
		defer nodeSnapshotMergeMu.Unlock()
		return database.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := database.LockPostgresWriter(tx); err != nil {
				return err
			}
			current, err := loadLockedNodeScope(tx, &node)
			if err != nil {
				return err
			}
			if database.ConnectionGeneration() != move.generation || current.InboundsAdoptedAt != node.InboundsAdoptedAt {
				return ErrNodeReconcileSuperseded
			}
			latest, err := readNodeMovePollStamp(tx, node.Id)
			if err != nil {
				return err
			}
			if !slices.Equal(latest.jobs, move.jobs) {
				return ErrNodeReconcileSuperseded
			}
			result := tx.Model(&model.Node{}).
				Where("id = ? AND config_dirty AND config_dirty_at = ?", node.Id, node.ConfigDirtyAt).
				UpdateColumn("config_dirty", false)
			cleared = result.RowsAffected == 1
			return result.Error
		})
	}, true)
	if err == nil && !cleared {
		err = ErrNodeReconcileSuperseded
	}
	if cleared && err == nil {
		rearmDeferredNodeDepletion(ctx, node.Id, move.generation)
	}
	return cleared && err == nil, dirtyAt, err
}
