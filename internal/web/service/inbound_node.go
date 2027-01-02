package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgkern"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var reportedRemoteTagConflict sync.Map

// nodeBulkPushThreshold caps how many per-client RPCs a single operation will
// stream to a remote node. Above it, the panel marks the node dirty instead and
// lets one ReconcileNode push converge the whole inbound — far cheaper than M
// sequential round-trips. Small ops stay on the live per-client path.
const nodeBulkPushThreshold = 32

// nodeClientPushTimeout bounds the synchronous per-client push: the change is
// committed and the node flagged dirty, so a slow node defers to the reconcile.
var nodeClientPushTimeout = 4 * time.Second

// nodeFanoutConcurrency bounds an operation that calls every node, as the heartbeat
// does: one at a time, a few hanging nodes outlast the request's write timeout.
const nodeFanoutConcurrency = 32

func nodePushContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), nodeClientPushTimeout)
}

func (s *InboundService) runtimeFor(ib *model.Inbound) (runtime.Runtime, error) {
	mgr := runtime.GetManager()
	if mgr == nil {
		return nil, fmt.Errorf("runtime manager not initialised")
	}
	return mgr.RuntimeFor(ib.NodeID)
}

// Check before the write transaction: a setting an older node cannot apply
// would otherwise leave the whole node pending reconciliation.
func (s *InboundService) validateNodeTrafficReset(ib, stored *model.Inbound) error {
	if ib.NodeID == nil {
		return nil
	}
	preserve := ib.PreserveClientTraffic
	if preserve == nil && stored != nil {
		preserve = stored.PreserveClientTraffic
	}
	if preserve == nil || !*preserve {
		return nil
	}
	// Only opting in or reactivating a dormant schedule needs a live node.
	if stored != nil && stored.PreservesClientTraffic() && (stored.HasTrafficResetSchedule() || !ib.HasTrafficResetSchedule()) {
		return nil
	}
	rt, err := s.runtimeFor(ib)
	if err != nil {
		return err
	}
	remote, ok := rt.(*runtime.Remote)
	if !ok {
		return fmt.Errorf("cannot verify support for keeping client usage on node %d", *ib.NodeID)
	}
	ctx, cancel := nodePushContext()
	defer cancel()
	return remote.CheckPreserveClientTraffic(ctx)
}

func (s *InboundService) nodePushPlan(ib *model.Inbound) (runtime.Runtime, bool, bool, error) {
	if ib.NodeID == nil {
		rt, err := s.runtimeFor(ib)
		if err != nil {
			return nil, false, false, nil
		}
		return rt, true, false, nil
	}
	nodeSvc := NodeService{}
	enabled, status, _, _, err := nodeSvc.NodeSyncState(*ib.NodeID)
	if err != nil {
		return nil, false, false, err
	}
	if !enabled || status != "online" {
		return nil, false, true, nil
	}
	if held, err := nodeHoldsTag(database.GetDB(), ib.Id); err != nil || !held {
		return nil, false, true, err
	}
	rt, err := s.runtimeFor(ib)
	if err != nil {
		return nil, false, true, nil
	}
	return rt, true, false, nil
}

// ReconcileNode pushes every inbound and sweeps undesired remote tags even when
// individual operations fail, returning the failures joined: one inbound the
// node rejects (e.g. a legacy protocol failing validation, #5685) must not
// stall traffic sync.
func (s *InboundService) ReconcileNode(ctx context.Context, rt *runtime.Remote, n *model.Node) error {
	if rt == nil || n == nil || n.Id <= 0 {
		return nil
	}
	nodeID := n.Id
	turn := reserveNodeConfigTurn(nodeID, 0, nodeFullReconcile)
	defer turn.release()
	if !turn.wait(ctx) {
		return ctx.Err()
	}
	dbGen := turn.generation
	err := s.reconcileNode(ctx, rt, n, dbGen, nil)
	if err == nil {
		rearmDeferredNodeDepletion(ctx, nodeID, dbGen)
	}
	return err
}

func (s *InboundService) reconcileNode(ctx context.Context, rt *runtime.Remote, n *model.Node, dbGen uint64, recheck func() error) error {
	nodeID := n.Id
	db := database.GetDB()
	if dbGen != database.ConnectionGeneration() || !rt.MatchesDeliveryEnrollment(n) {
		return ErrNodeReconcileSuperseded
	}
	if recheck == nil {
		recheck = func() error { return checkNodeDeliveryPeer(ctx, db, rt, nodeID, dbGen) }
	}
	fences, err := readNodeMoveFences(db.WithContext(ctx), nodeID)
	if err != nil {
		return err
	}
	var errs []error
	if len(fences.inbounds) > 0 {
		// Keep dirty reconciliation pending while still converging unrelated inbounds.
		errs = append(errs, inboundmove.ErrReserved)
	}
	if err := recheck(); err != nil {
		return errors.Join(append(errs, err)...)
	}
	if err := releaseAbandonedMoves(ctx, rt, n); err != nil {
		errs = append(errs, err)
	}
	if err := deliverNodeClientDeletes(ctx, nodeID, rt, fences); err != nil {
		// The pushes still run: the master's rows decide who an inbound serves, and
		// stopping here left a deleted client connected and the node unsynced for good.
		errs = append(errs, err)
		if stale := recheck(); stale != nil {
			return errors.Join(append(errs, stale)...)
		}
	}
	var inbounds []*model.Inbound
	var deletes []model.NodePendingInboundDelete
	view := &nodeInboundView{
		node:   n,
		fences: fences,
		fetch:  rt.FetchInbounds,
	}
	view.prepare = func(ctx context.Context, ib *model.Inbound, at *runtime.RemoteInboundOption) (*model.Inbound, error) {
		built, unsure, err := s.prepareInboundForNode(db.WithContext(ctx), ib)
		if err != nil || len(unsure) == 0 {
			return built, err
		}
		if unsure, err = view.notThere(ctx, unsure, at); err != nil {
			return nil, err
		}
		return withFallbacksWhere(built, func(rule map[string]any) bool { return !slices.Contains(unsure, ruleDest(rule)) })
	}
	joins := &nodeClientJoins{nodeID: nodeID, inbounds: func() ([]*model.Inbound, error) { return inbounds, nil }}
	// One snapshot: a removal landing between the reads would be neither pushed nor kept.
	if err := readNodeSnapshot(db.WithContext(ctx), func(tx *gorm.DB) error {
		if err := tx.Model(model.Inbound{}).Where("node_id = ?", nodeID).Order("id").Find(&inbounds).Error; err != nil {
			return err
		}
		if view.links, err = loadNodeInboundLinks(tx, nodeID); err != nil {
			return err
		}
		if deletes, err = loadNodeInboundDeletes(tx, nodeID); err != nil {
			return err
		}
		return scopeRosterTx(tx, inbounds...)
	}); err != nil {
		return errors.Join(append(errs, err)...)
	}
	if view.remote, err = rt.ListInboundOptions(ctx); err != nil {
		return errors.Join(append(errs, err)...)
	}
	wentBack := func() bool { return rt.CatalogConfigMark().WentBackSince(n.ConfigMark()) }
	if wentBack() {
		// The listing can be one another caller began before n was read, so a second one decides.
		if view.remote, err = rt.ListInboundOptions(ctx); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	if wentBack() {
		// Restored since its last report, so what this pass would leave as the node has it is owed again.
		if err := (&NodeService{}).NoteConfigMark(ctx, n, rt.CatalogConfigMark()); err != nil {
			return errors.Join(append(errs, err)...)
		}
		return errors.Join(append(errs, ErrNodeReconcileSuperseded)...)
	}
	if deletes, err = s.recordUnrecordedDeletes(ctx, n, view, inbounds, deletes); err != nil {
		errs = append(errs, err)
	}
	owed, failed, stale := s.deliverNodeInboundDeletes(ctx, rt, view, deletes, recheck)
	if failed != nil {
		errs = append(errs, failed)
	}
	if stale != nil {
		return errors.Join(append(errs, stale)...)
	}
	matches := view.match(ctx, inbounds)
	// Leave part of the reconcile deadline for recording the last push. Resume from
	// the first deferred ID so slow pushes cannot monopolize ticks.
	pushCtx, cancelPush := ctx, func() {}
	if deadline, ok := ctx.Deadline(); ok {
		reserve := min(5*time.Second, max(0, time.Until(deadline)/4))
		pushCtx, cancelPush = context.WithDeadline(ctx, deadline.Add(-reserve))
	}
	defer cancelPush()
	selection := nodeSelectionOf(n)
	start, saveCursor := rt.BeginInboundReconcile(inbounds)
	resumeID := 0
	pushDB := db.WithContext(pushCtx)
	delivered := make(map[int]struct{}, len(inbounds))
	outcome := make(map[int]error, len(inbounds))
	fail := func(ib *model.Inbound, doing string, err error) {
		outcome[ib.Id] = err
		errs = append(errs, fmt.Errorf("%s inbound %d: %w", doing, ib.Id, err))
	}
	expired := func(ib *model.Inbound) bool {
		if pushCtx.Err() != nil && resumeID == 0 {
			resumeID = ib.Id
			errs = append(errs, runtime.ErrInboundReconcileCoolingDown)
		}
		return pushCtx.Err() != nil
	}
	// Past the deadline every step below is put off anyway.
	hosts, err := s.fallbackService.hostsOnNode(pushDB, nodeID)
	if err != nil && pushCtx.Err() == nil {
		return errors.Join(append(errs, err)...)
	}
	order := slices.Concat(inbounds[start:], inbounds[:start])
	// The node takes a fallback only to what serves there already.
	late := func(ib *model.Inbound) int {
		if _, host := hosts[ib.Id]; host {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(order, func(a, b *model.Inbound) int { return late(a) - late(b) })
	for _, step := range planNodeInbounds(order, matches) {
		ib := step.ib
		if fences.protectsInbound(ib) {
			continue
		}
		if expired(ib) {
			continue
		}
		if step.ring != nil {
			if err := recheck(); err != nil {
				saveCursor(ib.Id)
				return errors.Join(append(errs, err)...)
			}
			err := s.setAside(pushCtx, rt, view, step, matches, func(m nodeInboundMatch) error {
				return m.refusal(owed, outcome, step.ring)
			}, dbGen)
			if outcome[ib.Id] = err; err != nil {
				// None of them can move now, so their own steps have nothing to add.
				for _, member := range step.ring {
					outcome[member.Id] = err
				}
				errs = append(errs, fmt.Errorf("inbounds trading places on the node: %w", err))
			}
			continue
		}
		match := matches[ib.Id]
		if match.at == nil && match.err == nil && n.ServerBelow(ib.OriginNodeGuid) != "" {
			// Only the server below can bring it back; made here it would run on the node itself.
			logger.Infof("inbound %q is gone from the server below node %s that ran it", ib.Tag, n.Name)
			continue
		}
		refused := outcome[ib.Id]
		if refused == nil {
			if refused = match.refusal(owed, outcome, nil); refused != nil {
				fail(ib, "reconcile", refused)
			}
		}
		if refused != nil && (match.at == nil || match.err != nil) {
			continue
		}
		var runtimeIb *model.Inbound
		var prepErr error
		if pushCtx.Err() == nil {
			runtimeIb, prepErr = view.prepare(pushCtx, ib, match.at)
		}
		// SQL observes pushCtx. JSON work on a single payload runs synchronously,
		// so check the budget again before recording an alias or sending it.
		if expired(ib) {
			continue
		}
		if prepErr != nil {
			fail(ib, "prepare", prepErr)
			continue
		}
		if err := recheck(); err != nil {
			saveCursor(ib.Id)
			return errors.Join(append(errs, err)...)
		}
		changed := runtime.InboundChangedSinceBase(runtimeIb, nodeID)
		if changed {
			if err := joins.name(runtimeIb, match.at == nil); err != nil {
				fail(ib, "prepare", err)
				continue
			}
		}
		if refused != nil {
			if err := s.pushWhereItIs(pushCtx, rt, view, runtimeIb, *match.at, dbGen); err != nil {
				errs = append(errs, fmt.Errorf("reconcile inbound %d in its old place: %w", ib.Id, err))
			}
			continue
		}
		if match.at == nil && rt.CatalogConfigMark().Sequence > 0 && (len(view.remote) > 0 || rt.CatalogConfigMark().VouchesForAnEmptyList()) &&
			absenceMeansDeleted(selection, n, ib) && !runtime.InboundEditedSinceBase(runtimeIb, nodeID) {
			logger.Infof("inbound %q was deleted on node %s; it is not made again", ib.Tag, n.Name)
			delivered[ib.Id], outcome[ib.Id] = struct{}{}, nil
			continue
		}
		holds := func(at *runtime.RemoteInboundOption) bool {
			id, known := rt.InboundID(ib)
			return known && id == at.Id
		}
		pushed := false
		push := func(sent *model.Inbound) (err error) {
			switch {
			case match.at != nil && view.links.sameTag(match.at.Tag, ib.Tag) && holds(match.at) &&
				len(ib.RemovedClients) == 0 && (!changed || sent != runtimeIb && !runtime.InboundChangedSinceBase(sent, nodeID)):
			case match.at == nil || view.links.renaming(ib) || !ib.KnownToNode() || view.links.sameTag(match.at.Tag, ib.Tag):
				pushed, err = rt.ReconcileInbound(pushCtx, sent, match.at)
			default:
				logger.Debugf("inbound %q on node %s is %q here", match.at.Tag, n.Name, ib.Tag)
				pushed, err = rt.ReconcileAlias(pushCtx, sent, *match.at)
			}
			return err
		}
		runtimeIb, withheld, err := view.pushFallbacks(pushCtx, runtimeIb, match.at, push)
		if err != nil {
			if err := loosenInboundBase(ctx, runtimeIb, nodeID); err != nil {
				fail(ib, "record the attempt to push", err)
			}
			if match.at == nil {
				if err := s.recordUnansweredAdd(ctx, rt, view.links, ib, err, dbGen); err != nil {
					fail(ib, "record the attempt to add", err)
				}
			}
			fail(ib, "reconcile", err)
			continue
		}
		// Recorded before anything newer is honoured: the node has this config whatever was edited since,
		// and an unrecorded copy would look like an inbound of the node's own.
		if err := s.recordNodeDelivery(ctx, rt, view.links, runtimeIb, match.at, pushed, dbGen); err != nil {
			rt.ForgetPushedInbound(runtimeIb.Tag)
			fail(ib, "persist delivered baseline for", err)
			if stale := recheck(); stale != nil {
				saveCursor(ib.Id)
				return errors.Join(append(errs, stale)...)
			}
			continue
		}
		if outcome[ib.Id] = nil; withheld != nil {
			errs = append(errs, fmt.Errorf("reconcile the fallbacks of inbound %d: %w", ib.Id, withheld))
		} else {
			delivered[ib.Id] = struct{}{}
		}
		if pushed {
			if stale := recheck(); stale != nil {
				saveCursor(ib.Id)
				return errors.Join(append(errs, stale)...)
			}
			rearmDeferredInboundDepletion(pushCtx, nodeID, ib.Id, dbGen)
		}
	}
	saveCursor(resumeID)
	cancelPush()
	if err := ctx.Err(); err != nil {
		return errors.Join(append(errs, err)...)
	}
	if len(errs) == 0 {
		return nil
	}
	if resumeID != 0 {
		return errors.Join(errs...)
	}
	hold := &nodeConfigHold{dirtyAt: n.ConfigDirtyAt, generation: dbGen, inbounds: make(map[int]struct{})}
	for _, ib := range inbounds {
		if _, done := delivered[ib.Id]; !done && !fences.protectsInbound(ib) {
			hold.inbounds[ib.Id] = struct{}{}
		}
	}
	return &nodeConfigHeldError{hold: hold, cause: errors.Join(errs...)}
}

// recordNodeDelivery keeps what the node now has for ib: the config it took and the id its copy has.
func (s *InboundService) recordNodeDelivery(ctx context.Context, rt *runtime.Remote, links nodeInboundLinks, ib *model.Inbound,
	at *runtime.RemoteInboundOption, pushed bool, dbGen uint64,
) error {
	remoteID, remoteTag := 0, strings.TrimPrefix(ib.Tag, links.prefix)
	// ib's tag can be that of another inbound there, so it only leads to a copy this pass has made.
	if at != nil {
		remoteID = at.Id
		if !pushed {
			remoteTag = at.Tag
		}
	} else if id, known := rt.InboundID(ib); known {
		remoteID = id
	}
	link := links.to(ib.Id, remoteID, remoteTag, ib.Tag, rt.CatalogConfigMark())
	guard := deliveredFingerprintGuard{inboundID: ib.Id, nodeID: *ib.NodeID, generation: dbGen, remote: rt, rosterMark: ib.RosterRemovalMark}
	if link.RemoteId > 0 && links.byInbound[ib.Id] != link {
		guard.links, guard.link = links, &link
	}
	if !pushed {
		return persistInboundLink(ctx, guard)
	}
	return persistInboundDeliveredFingerprint(ctx, guard, ib)
}

// recordUnansweredAdd keeps the tag ib was sent under when the node did not say whether it took ib, so that
// the copy is found there after another edit. A refusal means there is none.
func (s *InboundService) recordUnansweredAdd(ctx context.Context, rt *runtime.Remote, links nodeInboundLinks, ib *model.Inbound,
	failure error, dbGen uint64,
) error {
	link := model.NodeInboundLink{InboundId: ib.Id, NodeId: *ib.NodeID, Tag: links.nodeTag(ib)}
	switch {
	case errors.Is(failure, runtime.ErrInboundPushUnanswered):
		link.Tag, link.RemoteTag = ib.Tag, strings.TrimPrefix(ib.Tag, links.prefix)
	case !runtime.AnsweredByNode(failure):
		return nil
	}
	if links.byInbound[ib.Id].RemoteTag == link.RemoteTag {
		return nil
	}
	guard := deliveredFingerprintGuard{inboundID: ib.Id, nodeID: *ib.NodeID, generation: dbGen, remote: rt, links: links, link: &link}
	return persistInboundLink(context.WithoutCancel(ctx), guard)
}

// OnlyNodeReconcileCoolingDown reports whether reconciliation made no new
// failed attempts, including pending deletion retry delays.
func OnlyNodeReconcileCoolingDown(err error) bool {
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if !OnlyNodeReconcileCoolingDown(cause) {
				return false
			}
		}
		return len(causes) != 0
	}
	return errors.Is(err, runtime.ErrInboundReconcileCoolingDown) || errors.Is(err, inboundmove.ErrReserved) || OnlyNodeClientDeleteCoolingDown(err)
}

// absenceMeansDeleted tells an inbound the node was made to drop from one it never had. One created disabled is
// not delivered, unless the node reported it once, and a deselected one is served but not reported.
func absenceMeansDeleted(selection nodeSelection, n *model.Node, ib *model.Inbound) bool {
	return (ib.Enable || ib.OriginNodeGuid != "") && selection.manages(n, ib.Tag, ib.OriginNodeGuid)
}

const resetGracePeriodMs int64 = 30000

// onlineGracePeriodMs must comfortably exceed the 5s traffic-poll interval —
// Xray's stats counters often report a zero delta for an active session across
// a single poll, so a 5s grace would still drop the client on the next tick.
// ~4 polls of slack keeps idle-but-connected clients visible without lingering
// long after a real disconnect.
const onlineGracePeriodMs int64 = 20000

type nodeTrafficCounter struct {
	Up   int64
	Down int64
}

func upsertNodeBaselines(tx *gorm.DB, changes map[string]model.NodeClientTraffic) error {
	if len(changes) == 0 {
		return nil
	}
	rows := make([]model.NodeClientTraffic, 0, len(changes))
	for _, email := range slices.Sorted(maps.Keys(changes)) {
		rows = append(rows, changes[email])
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "node_id"}, {Name: "email"}},
		DoUpdates: clause.AssignmentColumns([]string{"up", "down", "dipped_while_frozen", "reset_count", "counter_epoch"}),
	}).CreateInBatches(rows, sqliteMaxVars/7).Error
}

type nodeClientTrafficWrite struct {
	stats              xray.ClientTraffic
	canon              nodeTrafficCounter
	deltaUp, deltaDown int64
	frozen, renewed    bool
	// edited replaces a running deadline, which a report otherwise only starts.
	edited bool
}

// apply folds a planned change into the existing counter row without touching last_sub_fetch.
func (write nodeClientTrafficWrite) apply(tx *gorm.DB, now int64) error {
	cs, canon := write.stats, write.canon
	if write.renewed {
		if err := tx.Exec(
			fmt.Sprintf(
				`UPDATE client_traffics
				 SET up = ?, down = ?, counter_epoch = counter_epoch + 1, enable = ?, total = ?,
				     expiry_time = ?, reset = ?, reset_day = ?, reset_weekday = ?, reset_max = ?, reset_count = ?, last_online = %s
				 WHERE email = ?`,
				database.GreatestExpr("last_online", "?"),
			),
			canon.Up, canon.Down, cs.Enable, cs.Total,
			cs.ExpiryTime, cs.Reset, cs.ResetDay, cs.ResetWeekday, cs.ResetMax, cs.ResetCount,
			cs.LastOnline, cs.Email,
		).Error; err != nil {
			return err
		}
		return clearGlobalTraffic(tx, cs.Email)
	}
	if write.frozen {
		return tx.Exec(
			fmt.Sprintf(
				`UPDATE client_traffics
				 SET up = %s, down = %s, last_online = %s
				 WHERE email = ?`,
				database.ClampedAddExpr("up"),
				database.ClampedAddExpr("down"),
				database.GreatestExpr("last_online", "?"),
			),
			write.deltaUp, write.deltaDown, cs.LastOnline, cs.Email,
		).Error
	}
	deadline := database.ClientTrafficExpiryMergeExpr()
	if write.edited {
		deadline = "?"
	}
	return tx.Exec(
		fmt.Sprintf(
			`UPDATE client_traffics
			 SET up = %s, down = %s, enable = %s, total = ?,
			     expiry_time = %s,
			     reset = ?, reset_day = ?, reset_weekday = ?, reset_max = ?, last_online = %s
			 WHERE email = ?`,
			database.ClampedAddExpr("up"),
			database.ClampedAddExpr("down"),
			database.ClientTrafficEnableMergeExpr(),
			deadline,
			database.GreatestExpr("last_online", "?"),
		),
		write.deltaUp, write.deltaDown,
		cs.Enable, now, write.deltaUp, write.deltaDown, canon.Up, canon.Down,
		cs.Total,
		cs.ExpiryTime, cs.Reset, cs.ResetDay, cs.ResetWeekday, cs.ResetMax,
		cs.LastOnline, cs.Email,
	).Error
}

// End a batch before a repeated key or special lifecycle change so the next
// write sees the preceding result, just as it would with individual updates.
func applyNodeTrafficWrites(tx *gorm.DB, writes []nodeClientTrafficWrite, now int64) error {
	const batchSize = sqliteMaxVars / 11
	seen := make(map[string]struct{}, min(batchSize, len(writes)))
	for len(writes) > 0 {
		clear(seen)
		for _, write := range writes[:min(batchSize, len(writes))] {
			if write.renewed || write.frozen || write.edited || !write.stats.Enable {
				break
			}
			if _, duplicate := seen[write.stats.Email]; duplicate {
				break
			}
			seen[write.stats.Email] = struct{}{}
		}
		if len(seen) < 2 {
			if err := writes[0].apply(tx, now); err != nil {
				return err
			}
			writes = writes[1:]
			continue
		}
		if err := applyEnabledNodeTrafficBatch(tx, writes[:len(seen)]); err != nil {
			return err
		}
		writes = writes[len(seen):]
	}
	return nil
}

// Enabled input preserves the master's enable flag. PostgreSQL prelocks the
// targets in snapshot order before the update can visit them in plan order.
func applyEnabledNodeTrafficBatch(tx *gorm.DB, batch []nodeClientTrafficWrite) error {
	const row = "(CAST(? AS INT), CAST(? AS TEXT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT))"
	args := make([]any, 0, len(batch)*11)
	for index, write := range batch {
		stats := write.stats
		args = append(args, index, stats.Email, write.deltaUp, write.deltaDown, stats.Total,
			stats.ExpiryTime, stats.Reset, stats.ResetDay, stats.ResetWeekday, stats.ResetMax, stats.LastOnline)
	}
	source := "changes"
	if tx.Name() == database.DialectPostgres {
		source = `(SELECT changes.* FROM changes JOIN client_traffics AS target ON target.email = changes.address
			ORDER BY changes.seq FOR NO KEY UPDATE OF target)`
	}
	query := fmt.Sprintf(`
WITH changes(seq, address, du, dd, quota, expiry, period, day_of_month, day_of_week, period_cap, seen) AS (VALUES %s)
UPDATE client_traffics SET
  up = %s, down = %s, enable = enable, total = usage.quota, expiry_time = %s,
  reset = usage.period, reset_day = usage.day_of_month, reset_weekday = usage.day_of_week, reset_max = usage.period_cap, last_online = %s
FROM %s AS usage WHERE client_traffics.email = usage.address`,
		strings.Repeat(row+",", len(batch)-1)+row,
		strings.Replace(database.ClampedAddExpr("up"), "?", "usage.du", 1),
		strings.Replace(database.ClampedAddExpr("down"), "?", "usage.dd", 1),
		strings.Replace(database.ClientTrafficExpiryMergeExpr(), "?", "usage.expiry", 1),
		database.GreatestExpr("last_online", "usage.seen"), source)
	return tx.Exec(query, args...).Error
}

// trafficPlanDiffers and copyTrafficPlan cover the limits a client's settings give its traffic row.
func trafficPlanDiffers(a, b *xray.ClientTraffic) bool {
	return a.Total != b.Total || a.Reset != b.Reset || a.ResetDay != b.ResetDay || a.ResetWeekday != b.ResetWeekday || a.ResetMax != b.ResetMax
}

func copyTrafficPlan(to, from *xray.ClientTraffic) {
	to.Total, to.Reset, to.ResetDay, to.ResetWeekday, to.ResetMax = from.Total, from.Reset, from.ResetDay, from.ResetWeekday, from.ResetMax
}

// panelOwnedPlans picks, out of the clients a node reports with other limits than the panel's, those
// hosted elsewhere too: each node would set the shared row to its own copy, tick after tick.
func panelOwnedPlans(tx *gorm.DB, nodeID int, snap *runtime.TrafficSnapshot, master map[string]*xray.ClientTraffic) (map[string]struct{}, error) {
	differing := make(map[string]struct{})
	for _, ib := range snap.Inbounds {
		if ib == nil {
			continue
		}
		for i := range ib.ClientStats {
			cs := &ib.ClientStats[i]
			if row := master[cs.Email]; row != nil && trafficPlanDiffers(row, cs) {
				differing[cs.Email] = struct{}{}
			}
		}
	}
	return hostedElsewhere(tx, nodeID, differing)
}

// hostedElsewhere picks the clients that also run on this panel itself or on another node of it.
func hostedElsewhere(tx *gorm.DB, nodeID int, clients map[string]struct{}) (map[string]struct{}, error) {
	owned := make(map[string]struct{})
	for _, batch := range chunkStrings(slices.Sorted(maps.Keys(clients)), sqlInChunk) {
		var emails []string
		if err := tx.Table("client_inbounds ci").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").
			Where("(i.node_id IS NULL OR i.node_id <> ?) AND c.email IN ?", nodeID, batch).
			Distinct().Pluck("c.email", &emails).Error; err != nil {
			return nil, err
		}
		for _, email := range emails {
			owned[email] = struct{}{}
		}
	}
	return owned, nil
}

// mergeActivationExpiry: master absolute wins; node may only activate when
// master is unset/duration. Node auto-renew goes through nodeClientRenewed.
func mergeActivationExpiry(existing, node int64) int64 {
	if existing > 0 {
		return existing
	}
	return node
}

// masterLimitsAllowClient reports whether the master's own deadline and quota
// (including this tick's deltas) still permit the client.
func masterLimitsAllowClient(master *xray.ClientTraffic, now, deltaUp, deltaDown int64) bool {
	if master == nil {
		return false
	}
	if master.ExpiryTime > 0 && master.ExpiryTime <= now {
		return false
	}
	if master.Total > 0 && master.Up+deltaUp+master.Down+deltaDown >= master.Total {
		return false
	}
	return true
}

// nodeDisableIsStale reports a node-reported enable=false the master's limits no
// longer justify, so it must not latch back (#6228 / #4917 / #6870).
func nodeDisableIsStale(master *xray.ClientTraffic, nodeUsed, now, deltaUp, deltaDown int64) bool {
	if master == nil {
		return false
	}
	// A master seeded at zero on adoption undercounts; the node's own usage still binds (#4917).
	if master.Total > 0 && nodeUsed >= master.Total {
		return false
	}
	return masterLimitsAllowClient(master, now, deltaUp, deltaDown)
}

func clampTrafficCounter(v int64) int64 {
	if v > database.TrafficMax {
		return database.TrafficMax
	}
	if v < 0 {
		return 0
	}
	return v
}

// applyMasterClientLifecycle overlays the already-merged master row onto a
// node-reported client for SyncInbound (#6228).
func applyMasterClientLifecycle(c *model.Client, master *xray.ClientTraffic, cs *xray.ClientTraffic) {
	if master == nil {
		// No central row to speak for the client: the node's own latch is all
		// there is, and it may only disable.
		if cs != nil && !cs.Enable {
			c.Enable = false
		}
		return
	}
	c.ExpiryTime = mergeActivationExpiry(master.ExpiryTime, c.ExpiryTime)
	c.Enable = master.Enable
}

// nodeClientRenewed reports a node-side auto-renew: an absolute deadline moved forward, evidenced by a
// counter below its baseline or a bump of the node's own renewal count, which the panel's can exceed.
func nodeClientRenewed(existing *xray.ClientTraffic, cs xray.ClientTraffic, lastCount int, counterDipped bool) bool {
	if (cs.Reset <= 0 && cs.ResetDay <= 0 && cs.ResetWeekday <= 0) || cs.ExpiryTime <= 0 || existing.ExpiryTime <= 0 {
		return false
	}
	if cs.ExpiryTime <= existing.ExpiryTime {
		return false
	}
	return counterDipped || countsOwnRenewals(cs, lastCount)
}

// countsOwnRenewals reports a renewal by a node that has only its renewal count to tell it by, as a client
// without usage never dips (#6228). One that sends an epoch dips then too, and takes over the panel's count.
func countsOwnRenewals(cs xray.ClientTraffic, lastCount int) bool {
	return cs.CounterEpoch == 0 && cs.ResetCount > lastCount
}

// renewsOnPanelCalendar reports a renewal that waits for this panel's own: a node's midnight can be hours
// from the panel's, and its deadline would cut the period short.
func renewsOnPanelCalendar(existing *xray.ClientTraffic, cs xray.ClientTraffic, now int64) bool {
	return (cs.ResetDay > 0 || cs.ResetWeekday > 0) && existing.ExpiryTime <= now+heartbeatClockSlack.Milliseconds()
}

// renewedPeriods is how many periods a node renewal began: what the node counted, but never more than fit
// between the two deadlines, as a baseline from before the count was kept holds 0.
func renewedPeriods(ended int64, cs xray.ClientTraffic, counted int) int {
	period := int64(cs.Reset)
	switch {
	case cs.ResetDay > 0:
		period = 28
	case cs.ResetWeekday > 0:
		period = 7
	}
	length := max(period, 1) * int64(24*time.Hour/time.Millisecond)
	fit := (cs.ExpiryTime - ended + length - 1) / length
	return int(max(1, min(int64(counted), fit)))
}

// nodeRenewedItself reports a node that began the client's new period on its own clock, so its counters are
// of that period. Without a baseline only the master's own count can tell.
func nodeRenewedItself(master *xray.ClientTraffic, cs xray.ClientTraffic, lastCount int, seen, dipped bool, now int64) bool {
	if cs.ExpiryTime <= now {
		return false
	}
	if !seen {
		return cs.CounterEpoch == 0 && cs.ResetCount >= master.ResetCount
	}
	return dipped || countsOwnRenewals(cs, lastCount)
}

// liftActivatedClientRecordExpiries copies a node-activated deadline from
// client_traffics onto client records still holding the negative duration (#5714).
func liftActivatedClientRecordExpiries(scope *gorm.DB) error {
	const deadline = "SELECT ct.expiry_time FROM client_traffics ct WHERE ct.email = clients.email AND ct.expiry_time > 0 LIMIT 1"
	return scope.Where("clients.expiry_time < 0 AND EXISTS ("+deadline+")").
		UpdateColumn("expiry_time", gorm.Expr("("+deadline+")")).Error
}

// inboundsOfClients scopes a query to the inbounds the scoped clients are attached to.
func inboundsOfClients(db *gorm.DB, clients *gorm.DB) *gorm.DB {
	return db.Where("id IN (?)", db.Table("client_inbounds").Select("client_inbounds.inbound_id").
		Where("client_inbounds.client_id IN (?)", clients.Select("clients.id")))
}

// runningPeriods returns the deadline and enable of the emails whose client_traffics row holds an
// absolute deadline.
func runningPeriods(db *gorm.DB, emails []string) (map[string]xray.ClientTraffic, error) {
	periods := make(map[string]xray.ClientTraffic)
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []xray.ClientTraffic
		if err := db.Select("email", "expiry_time", "enable").Where("email IN ? AND expiry_time > 0", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		for i := range rows {
			periods[rows[i].Email] = rows[i]
		}
	}
	return periods, nil
}

// inboundsMissingDeadline returns the scoped inbounds that still store the duration of a client whose
// deadline is running, with that deadline already put into Settings.
func inboundsMissingDeadline(db *gorm.DB, scope *gorm.DB) ([]*model.Inbound, error) {
	var inbounds []*model.Inbound
	// The text match spares parsing every blob that holds no duration at all.
	if err := scope.Select("id", "settings").
		Where(`settings LIKE '%"expiryTime":-%' OR settings LIKE '%"expiryTime": -%'`).
		Order("id").Find(&inbounds).Error; err != nil {
		return nil, err
	}
	cache := &nodeSettingsCache{}
	delayed := make(map[string]struct{})
	for _, ib := range inbounds {
		for _, m := range cache.rawMeta(ib.Settings).meta {
			if m.ok && m.email != "" && m.expiryTime < 0 {
				delayed[m.email] = struct{}{}
			}
		}
	}
	periods, err := runningPeriods(db, slices.Sorted(maps.Keys(delayed)))
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(inbounds, func(ib *model.Inbound) bool {
		activated := make(map[string]*xray.ClientTraffic)
		for _, m := range cache.rawMeta(ib.Settings).meta {
			if period, ok := periods[m.email]; ok && m.expiryTime < 0 {
				// The entry keeps its own enable: only the deadline is stale here.
				activated[m.email] = &xray.ClientTraffic{ExpiryTime: period.ExpiryTime, Enable: m.enable}
			}
		}
		settings, changed := liftClientLifecycleInSettingsCached(ib.Settings, activated, cache)
		ib.Settings = settings
		return !changed
	}), nil
}

// liftActivatedInboundExpiries stores a running deadline in each of the inbounds that still has the
// client's duration: saving such an inbound would restart the first use (#7714).
func liftActivatedInboundExpiries(tx *gorm.DB, ids []int) (bool, error) {
	var inbounds []*model.Inbound
	for _, batch := range chunkInts(ids, sqlInChunk) {
		missing, err := inboundsMissingDeadline(tx, tx.Where("id IN ?", batch))
		if err != nil {
			return false, err
		}
		inbounds = append(inbounds, missing...)
	}
	if len(inbounds) == 0 {
		return false, nil
	}
	moving, err := reservedByMoves(tx)
	if err != nil {
		return false, err
	}
	lifted := false
	for _, ib := range inbounds {
		// The repair job lifts it once the move is over.
		if _, waits := moving[ib.Id]; waits {
			continue
		}
		if err := tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", ib.Settings).Error; err != nil {
			return false, err
		}
		lifted = true
	}
	return lifted, nil
}

// cutOffClients returns the switched-off clients their quota or deadline cut off, not an operator.
func cutOffClients(tx *gorm.DB, stats map[string]*xray.ClientTraffic) (map[string]struct{}, error) {
	var switchedOff []xray.ClientTraffic
	for _, row := range stats {
		if !row.Enable {
			switchedOff = append(switchedOff, *row)
		}
	}
	return lifecycleDisabledEmails(tx, switchedOff)
}

type nodeRenewal struct {
	deadline int64
	// restore is set for a client that its quota or deadline had cut off everywhere.
	restore bool
}

// carryNodeRenewals gives the other inbounds of clients a node renewed what autoRenewClients gives
// them: the new deadline, and the client itself if it had been cut off.
func carryNodeRenewals(tx *gorm.DB, renewals map[string]nodeRenewal, batch *trafficMutationBatch) (bool, error) {
	carried := false
	cache := &nodeSettingsCache{}
	ids, err := linkedInboundIDs(tx, slices.Sorted(maps.Keys(renewals)))
	if err != nil {
		return false, err
	}
	for _, page := range chunkInts(ids, sqlInChunk) {
		var inbounds []*model.Inbound
		if err := tx.Where("id IN ?", page).Order("id").Find(&inbounds).Error; err != nil {
			return false, err
		}
		for _, ib := range inbounds {
			rows := make(map[string]*xray.ClientTraffic)
			restored := make(map[string]struct{})
			for _, m := range cache.rawMeta(ib.Settings).meta {
				renewal, ok := renewals[m.email]
				if !ok || !m.ok {
					continue
				}
				rows[m.email] = &xray.ClientTraffic{ExpiryTime: renewal.deadline, Enable: m.enable || renewal.restore}
				if renewal.restore {
					restored[m.email] = struct{}{}
				}
			}
			settings, changed := liftClientLifecycleInSettingsCached(ib.Settings, rows, cache)
			// A client that is back needs the core even when its entry already reads so.
			if !changed && len(restored) == 0 {
				continue
			}
			if changed {
				if err := tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", settings).Error; err != nil {
					return false, err
				}
				carried = true
			}
			// Nodes renew on their own clock, so only the local core needs the client back.
			if ib.NodeID == nil && ib.Enable && len(restored) > 0 {
				ib.Settings = settings
				batch.addLocalUsers(ib, restored)
			}
		}
	}
	return carried, nil
}

// bringBackOnInbounds switches clients on that the admin of a node switched on there: they were off on their other
// inbounds for the same reason. The rows have their limits.
func bringBackOnInbounds(tx *gorm.DB, nodeID int, emails []string, batch *trafficMutationBatch) (bool, error) {
	back := make(map[string]nodeRenewal, len(emails))
	for _, page := range chunkStrings(emails, sqlInChunk) {
		var rows []xray.ClientTraffic
		if err := tx.Select("email", "expiry_time").Where("email IN ?", page).Find(&rows).Error; err != nil {
			return false, err
		}
		for _, row := range rows {
			back[row.Email] = nodeRenewal{deadline: row.ExpiryTime, restore: true}
		}
		var others []int
		if err := tx.Table("client_inbounds ci").Distinct("i.node_id").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").Joins("JOIN clients c ON c.id = ci.client_id").
			Where("c.email IN ? AND i.node_id IS NOT NULL AND i.node_id <> ?", page, nodeID).
			Pluck("i.node_id", &others).Error; err != nil {
			return false, err
		}
		for _, other := range others {
			if err := (&NodeService{}).MarkNodeDirtyTx(tx, other); err != nil {
				return false, err
			}
		}
	}
	return carryNodeRenewals(tx, back, batch)
}

// spreadNodeCutOff takes clients a node cut off away from their other inbounds. The shared row is off by
// now, so disableInvalidClients, which looks for enabled rows, would never find them.
func (s *InboundService) spreadNodeCutOff(tx *gorm.DB, nodeID int, emails []string, now int64, cutSessions bool, batch *trafficMutationBatch) error {
	byNode, err := s.switchOffOnInbounds(tx, emails, batch)
	if err != nil {
		return err
	}
	if err := switchOffClientRecords(tx, emails, now); err != nil {
		return err
	}
	// The reporting node has done all of this already.
	delete(batch.nodeIDs, nodeID)
	delete(byNode, nodeID)
	if err := batch.markNodesTx(tx); err != nil {
		return err
	}
	if cutSessions && len(byNode) > 0 {
		return queueRemoteDepletion(tx, byNode)
	}
	return nil
}

// RepairClientActivationExpiries visits a bounded primary-key window for legacy drift.
func (s *ClientService) RepairClientActivationExpiries(afterID int) (int, error) {
	var upperID int
	inWindow := func(db *gorm.DB) *gorm.DB {
		return db.Model(&model.ClientRecord{}).Where("clients.id > ? AND clients.id <= ?", afterID, upperID)
	}
	err := runSerializedTx(func(tx *gorm.DB) error {
		window := tx.Model(&model.ClientRecord{}).Select("id").Where("id > ?", afterID).Order("id").Limit(4000)
		if err := tx.Table("(?) AS window_ids", window).Select("COALESCE(MAX(id), 0)").Scan(&upperID).Error; err != nil || upperID == 0 {
			return err
		}
		return liftActivatedClientRecordExpiries(inWindow(tx))
	})
	if err != nil || upperID == 0 {
		return upperID, err
	}
	// Clients nobody has used yet always match the text filter, so parse off the writer
	// and take it only for real drift, which is read again there.
	db := database.GetDB()
	drifted, err := inboundsMissingDeadline(db, inboundsOfClients(db, inWindow(db)))
	if err != nil || len(drifted) == 0 {
		return upperID, err
	}
	ids := make([]int, len(drifted))
	for i, ib := range drifted {
		ids[i] = ib.Id
	}
	var lifted bool
	err = runSerializedTx(func(tx *gorm.DB) error {
		var err error
		lifted, err = liftActivatedInboundExpiries(tx, ids)
		return err
	})
	if err == nil && lifted {
		InvalidateSubData()
	}
	return upperID, err
}

// SnapshotHasUnadoptedInbounds reports whether the snapshot carries a tag with
// no central row yet, i.e. the next merge would adopt a new inbound.
func (s *InboundService) SnapshotHasUnadoptedInbounds(nodeID int, snap *runtime.TrafficSnapshot) (bool, error) {
	if snap == nil || len(snap.Inbounds) == 0 {
		return false, nil
	}
	var central []model.Inbound
	if err := database.GetDB().Select("id", "tag", "origin_node_guid").Where("node_id = ?", nodeID).Find(&central).Error; err != nil {
		return false, err
	}
	links, err := loadNodeInboundLinks(database.GetDB(), nodeID)
	if err != nil {
		return false, err
	}
	known := links.pair(central, snap.Inbounds)
	return slices.ContainsFunc(snap.Inbounds, func(ib *model.Inbound) bool { return ib != nil && known[ib.Tag] == nil }), nil
}

// SetRemoteTraffic merges a node snapshot. justPushed marks the tick whose
// config push just landed, whose snapshot may still predate it (#6228).
func (s *InboundService) SetRemoteTraffic(nodeID int, snap *runtime.TrafficSnapshot, dirty, justPushed bool) (bool, error) {
	return s.mergeNodeTraffic(context.Background(), nodeID, snap, dirty, justPushed, nil, nil, time.Now(), nil)
}

// MergeOnlineNodeTraffic rechecks eligibility inside the serialized writer.
func (s *InboundService) MergeOnlineNodeTraffic(ctx context.Context, node *model.Node, snap *runtime.TrafficSnapshot, dirty, justPushed bool, poll xray.NodeOnlinePoll, observedAt time.Time, stamp NodeMovePollStamp) (bool, error) {
	return s.mergeNodeTraffic(ctx, node.Id, snap, dirty, justPushed, node, &poll, observedAt, &stamp)
}

func (s *InboundService) mergeNodeTraffic(ctx context.Context, nodeID int, snap *runtime.TrafficSnapshot, dirty, justPushed bool, sampledNode *model.Node, poll *xray.NodeOnlinePoll, observedAt time.Time, stamp *NodeMovePollStamp) (bool, error) {
	return s.mergeNodeTrafficWithAuthority(ctx, nodeID, snap, dirty, justPushed, sampledNode, poll, observedAt, stamp, nil, nil)
}

func (s *InboundService) mergeNodeTrafficWithAuthority(ctx context.Context, nodeID int, snap *runtime.TrafficSnapshot, dirty, justPushed bool, sampledNode *model.Node, poll *xray.NodeOnlinePoll, observedAt time.Time, stamp *NodeMovePollStamp, authority *NodeSnapshotAuthority, publish func(*runtime.TrafficSnapshot)) (bool, error) {
	var structuralChange bool
	generation := database.ConnectionGeneration()
	diagnostic := snapshotdiag.From(ctx)
	var err error
	var writerWait, mergeTime time.Duration
	var replay nodeAccountingReplay
	var previousConflict error
	for attempt := range nodeAccountingAttempts {
		queuedAt := time.Now()
		started := false
		err = submitTrafficWriteContext(ctx, func() error {
			started = true
			start := time.Now()
			writerWait += start.Sub(queuedAt)
			defer func() { mergeTime += time.Since(start) }()
			if database.ConnectionGeneration() != generation {
				return ErrDatabaseRestoring
			}
			if stamp != nil {
				if diagnostic != nil {
					diagnostic.Stage = "move_stamp_recheck"
				}
				current, err := ReadNodeMovePollStamp(ctx, nodeID)
				if err != nil {
					return err
				}
				if stamp.nodeID != nodeID || current.generation != stamp.generation || !slices.Equal(current.jobs, stamp.jobs) {
					return ErrStaleInboundMovePoll
				}
			}
			if diagnostic != nil {
				diagnostic.Stage = "merge"
			}
			var mergeErr error
			attemptSnapshot := cloneNodeAccountingInput(snap)
			replay.retrying = attempt != 0
			structuralChange, mergeErr = s.setRemoteTrafficObserved(ctx, nodeID, attemptSnapshot, dirty, justPushed, sampledNode, poll, observedAt, &replay, authority)
			if mergeErr == nil && snap != nil {
				publishNodeAccountingInput(snap, attemptSnapshot)
			}
			if mergeErr == nil && authority != nil && authority.metrics != nil && publish != nil && ctx.Err() == nil {
				publish(authority.metrics)
			}
			return mergeErr
		}, true)
		if !started {
			writerWait += time.Since(queuedAt)
		}
		var conflict *nodeAccountingConflict
		if !errors.As(err, &conflict) {
			if errors.Is(err, ErrStaleNodeAccountingSnapshot) {
				err = errors.Join(err, previousConflict)
			}
			break
		}
		if diagnostic != nil {
			diagnostic.AccountingConflicts++
		}
		previousConflict = conflict.cause
		if attempt == nodeAccountingAttempts-1 {
			logger.Warningf("node accounting conflicts exhausted: node_id=%d attempts=%d writer_wait_ms=%d merge_ms=%d", nodeID, attempt+1, writerWait.Milliseconds(), mergeTime.Milliseconds())
			break
		}
		logger.Debugf("node accounting conflict: node_id=%d attempt=%d writer_wait_ms=%d merge_ms=%d", nodeID, attempt+1, writerWait.Milliseconds(), mergeTime.Milliseconds())
		timer := time.NewTimer(time.Duration(attempt+1) * 15 * time.Millisecond)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		if ctx.Err() != nil {
			err = ctx.Err()
			break
		}
		if diagnostic != nil {
			diagnostic.AccountingRetries++
		}
	}
	if diagnostic != nil {
		diagnostic.WriterWait = snapshotdiag.Measure(writerWait)
		diagnostic.Merge = snapshotdiag.Measure(mergeTime)
	}
	// Off the writer, as an unresponsive sidecar holds each call for seconds.
	s.resetMtprotoClientQuotas(replay.renewedEmails)
	if err != nil && poll == nil {
		// As on a failed fetch: a node whose snapshot did not merge keeps no online set.
		s.ClearNodeOnlineClients(nodeID)
	}
	return structuralChange, err
}

// GetNodeInboundTrafficTotals returns the current cumulative up/down for every
// node-hosted inbound, keyed by tag. The node sync diffs successive snapshots of
// this to derive per-inbound speed for the dashboard — node inbounds have no
// local Xray poll to produce live deltas the way local inbounds do.
func (s *InboundService) GetNodeInboundTrafficTotals() (map[string][2]int64, error) {
	var rows []struct {
		Tag  string
		Up   int64
		Down int64
	}
	if err := database.GetDB().Table("inbounds").
		Select("tag, up, down").
		Where("node_id IS NOT NULL").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string][2]int64, len(rows))
	for _, r := range rows {
		out[r.Tag] = [2]int64{r.Up, r.Down}
	}
	return out, nil
}

// adoptedShareAddress is the share address set on the node, or else the panel's own. "node" does not replace
// that: it is also what a node reports that never took the panel's choice.
func adoptedShareAddress(c, snapIb *model.Inbound) (strategy, addr string) {
	set := model.Inbound{Protocol: snapIb.Protocol, ShareAddrStrategy: snapIb.ShareAddrStrategy, ShareAddr: snapIb.ShareAddr}
	if err := normalizeInboundShareAddressStrict(&set); err != nil || strings.TrimSpace(snapIb.ShareAddrStrategy) == "" ||
		set.ShareAddrStrategy == "node" || set.ShareAddrStrategy == "custom" && set.ShareAddr == "" {
		return c.ShareAddrStrategy, c.ShareAddr
	}
	return set.ShareAddrStrategy, set.ShareAddr
}

// adoptedFlag is a switch of an inbound as it is set on the node. One that is on here and off there was never
// told to the node, unless the node is known to have had it on.
func adoptedFlag(c, snapIb *model.Inbound, part string, here, there bool) bool {
	if snapIb.LacksFlags {
		return here
	}
	return there || here && !runtime.InboundPartHeld(c, part, *c.NodeID)
}

func adoptedFlags(c, snapIb *model.Inbound) (excludeFromSub, disableFlow bool) {
	return adoptedFlag(c, snapIb, runtime.InboundPartSubExclude, c.ExcludeFromSub, snapIb.ExcludeFromSub),
		adoptedFlag(c, snapIb, runtime.InboundPartDisableFlow, c.DisableFlow, snapIb.DisableFlow)
}

// missesFlags reports an inbound whose switches the node was never told.
func missesFlags(c, snapIb *model.Inbound) bool {
	excluded, noFlow := adoptedFlags(c, snapIb)
	return !snapIb.LacksFlags && (excluded != snapIb.ExcludeFromSub || noFlow != snapIb.DisableFlow)
}

// missesResetZone reports an inbound whose schedules, its clients' included, the node would run by its own
// clock, as it got them before it knew of zones.
func missesResetZone(c, snapIb *model.Inbound, snap *runtime.TrafficSnapshot) bool {
	return snap.RunsResetZones && snapIb.TrafficResetZone == "" && c.TrafficResetZone != ""
}

func adoptedWireConfigChanged(c, snapIb *model.Inbound) bool {
	strategy, addr := adoptedShareAddress(c, snapIb)
	excluded, noFlow := adoptedFlags(c, snapIb)
	return c.ExcludeFromSub != excluded || c.DisableFlow != noFlow || cmp.Or(snapIb.TrafficResetZone, c.TrafficResetZone) != c.TrafficResetZone || c.ShareAddrStrategy != strategy || c.ShareAddr != addr || c.Enable != snapIb.Enable ||
		c.Remark != snapIb.Remark ||
		c.SubSortIndex != normalizeSubSortIndex(snapIb.SubSortIndex) ||
		c.Listen != snapIb.Listen ||
		c.Port != snapIb.Port ||
		c.Protocol != snapIb.Protocol ||
		c.Total != snapIb.Total ||
		c.ExpiryTime != snapIb.ExpiryTime ||
		c.StreamSettings != snapIb.StreamSettings ||
		c.Sniffing != snapIb.Sniffing ||
		c.TrafficReset != snapIb.TrafficReset ||
		c.TrafficResetDay != normalizeTrafficResetDay(snapIb.TrafficResetDay) ||
		(snapIb.PreserveClientTraffic != nil && c.PreservesClientTraffic() != snapIb.PreservesClientTraffic())
}

func nodeInboundConfigUpdates(c, snapIb *model.Inbound) map[string]any {
	if !adoptedWireConfigChanged(c, snapIb) {
		return nil
	}
	strategy, addr := adoptedShareAddress(c, snapIb)
	excluded, noFlow := adoptedFlags(c, snapIb)
	updates := map[string]any{
		"exclude_from_sub":    excluded,
		"disable_flow":        noFlow,
		"share_addr_strategy": strategy,
		"share_addr":          addr,
		"enable":              snapIb.Enable,
		"remark":              snapIb.Remark,
		"sub_sort_index":      normalizeSubSortIndex(snapIb.SubSortIndex),
		"listen":              snapIb.Listen,
		"port":                snapIb.Port,
		"protocol":            snapIb.Protocol,
		"total":               snapIb.Total,
		"expiry_time":         snapIb.ExpiryTime,
		"stream_settings":     snapIb.StreamSettings,
		"sniffing":            snapIb.Sniffing,
		"traffic_reset":       snapIb.TrafficReset,
		"traffic_reset_day":   normalizeTrafficResetDay(snapIb.TrafficResetDay),
		"traffic_reset_zone":  cmp.Or(snapIb.TrafficResetZone, c.TrafficResetZone),
	}
	if snapIb.PreserveClientTraffic != nil && c.PreservesClientTraffic() != snapIb.PreservesClientTraffic() {
		updates["preserve_client_traffic"] = snapIb.PreservesClientTraffic()
	}
	return updates
}

// adoptedWireInbound is the central inbound as it reads after adopting the
// node-reported wire fields — the payload the reconcile fingerprint must track.
func adoptedWireInbound(c, snapIb *model.Inbound, adoptedSettings string) *model.Inbound {
	a := *c
	a.Enable = snapIb.Enable
	a.Remark = snapIb.Remark
	a.SubSortIndex = normalizeSubSortIndex(snapIb.SubSortIndex)
	// What the node was not told yet stays a difference here, as the zone below does.
	if a.LacksFlags = snapIb.LacksFlags; !a.LacksFlags {
		a.ExcludeFromSub, a.DisableFlow = snapIb.ExcludeFromSub, snapIb.DisableFlow
	}
	a.Listen = snapIb.Listen
	a.Port = snapIb.Port
	a.Protocol = snapIb.Protocol
	a.Total = snapIb.Total
	a.ExpiryTime = snapIb.ExpiryTime
	a.ShareAddrStrategy, a.ShareAddr = adoptedShareAddress(c, snapIb)
	a.Settings = adoptedSettings
	a.StreamSettings = snapIb.StreamSettings
	a.Sniffing = snapIb.Sniffing
	a.TrafficReset = snapIb.TrafficReset
	a.TrafficResetDay = normalizeTrafficResetDay(snapIb.TrafficResetDay)
	// Exactly what the node has: a zone it was not told yet has to stay a difference.
	a.TrafficResetZone = snapIb.TrafficResetZone
	if snapIb.PreserveClientTraffic != nil {
		a.PreserveClientTraffic = snapIb.PreserveClientTraffic
	}
	return &a
}

// adoptedWireInboundForRow matches the persisted row after adoption, including
// GORM's traffic_reset default on newly inserted inbounds.
func adoptedWireInboundForRow(c, snapIb *model.Inbound, adoptedSettings string, isNew bool) *model.Inbound {
	a := adoptedWireInbound(c, snapIb, adoptedSettings)
	if isNew && a.TrafficReset == "" {
		a.TrafficReset = "never"
	}
	return a
}

// snapshotDropsEveryHubClient reports a node that lists no clients where the hub still links some. From a node
// that does not vouch for it this is a reset or half-started one, never an authoritative removal.
func snapshotDropsEveryHubClient(tx *gorm.DB, inboundID int, wireSettings string, vouched bool, settingsCache *nodeSettingsCache) bool {
	has, err := settingsCache.hasClients(wireSettings)
	// Settings that do not parse list no client the hub could keep either; storing them
	// would only hand every later reader of the row a blob it cannot use.
	if err == nil && (has || vouched) {
		return false
	}
	var links int64
	if err := tx.Table("client_inbounds").Where("inbound_id = ?", inboundID).Count(&links).Error; err != nil {
		return false
	}
	return links > 0
}

// snapshotAttachedEmailsCached lowercases the emails a snapshot inbound's settings list;
// ok is false when the settings cannot be parsed, so membership is unknown.
func snapshotAttachedEmailsCached(settings string, settingsCache *nodeSettingsCache) (map[string]struct{}, bool) {
	return settingsCache.attachedEmails(settings)
}

func (s *InboundService) setRemoteTrafficLocked(nodeID int, snap *runtime.TrafficSnapshot, dirty, justPushed bool) (bool, error) {
	return s.setRemoteTrafficObserved(context.Background(), nodeID, snap, dirty, justPushed, nil, nil, time.Now(), nil)
}

// Keep cancellation matching for existing consumers of the merge result.
var ErrIneligibleNodeSnapshot = fmt.Errorf("node snapshot scope changed: %w", context.Canceled)

// loadNodeMergeScope uses one projected read for both eligibility and merge scope.
// It runs inside the serialized writer; never reuse the dispatch-time dirty flag
// or cached node credentials for this check.
func loadNodeMergeScope(db *gorm.DB, nodeID int, sampledNode *model.Node) (model.Node, error) {
	var row model.Node
	if sampledNode == nil {
		// Direct/internal callers retain their existing narrow merge lookup.
		db.Select("guid", "config_dirty", "config_dirty_at", "inbound_sync_mode", "inbound_tags").Where("id = ?", nodeID).First(&row)
		row.Id = nodeID
		return row, nil
	}
	err := db.Select("id", "name", "created_at", "inbounds_adopted_at", "enable", "status", "guid", "config_sequence", "config_run", "uptime_secs", "scheme",
		"address", "port", "base_path", "api_token", "allow_private_address",
		"tls_verify_mode", "pinned_cert_sha256", "outbound_tag", "config_dirty", "config_dirty_at",
		"inbound_sync_mode", "inbound_tags").Where("id = ?", nodeID).First(&row).Error
	if err != nil {
		return row, err
	}
	decryptToken(&row)
	if !row.Enable || row.Status != "online" || !runtime.SameNodeSnapshotScope(sampledNode, &row) {
		return row, ErrIneligibleNodeSnapshot
	}
	return row, nil
}

func (s *InboundService) setRemoteTrafficObserved(ctx context.Context, nodeID int, snap *runtime.TrafficSnapshot, dirty, justPushed bool, sampledNode *model.Node, poll *xray.NodeOnlinePoll, observedAt time.Time, replay *nodeAccountingReplay, stamps ...*NodeSnapshotAuthority) (_ bool, retErr error) {
	nodeSnapshotMergeMu.Lock()
	defer nodeSnapshotMergeMu.Unlock()
	if snap == nil || nodeID <= 0 {
		return false, nil
	}
	db := database.GetDB()
	now := time.Now().UnixMilli()
	var settingsCache nodeSettingsCache
	defer settingsCache.clear()

	var authority *NodeSnapshotAuthority
	if len(stamps) > 0 {
		authority = stamps[0]
	}
	runFencedUsage := func() (bool, error) {
		if replay != nil && replay.retrying {
			return false, ErrStaleNodeAccountingSnapshot
		}
		metrics, lockedScope, currentScope, err := mergeFencedNodeUsage(ctx, db, sampledNode, snap, authority, poll, observedAt)
		if err != nil {
			return false, err
		}
		authority.metrics = metrics
		if authority.matchesCleanPhase(lockedScope) {
			authority.observedFresh(currentScope)
		}
		return false, nil
	}
	if authority != nil {
		authority.metrics = nil
		reset, err := authority.lockReset()
		if err != nil {
			return false, err
		}
		defer reset()
		if !authority.MayAdopt() {
			return runFencedUsage()
		}
	}

	masterGuid, _ := (&SettingService{}).GetPanelGuid()
	cutSessions, settingErr := (&SettingService{}).GetRestartXrayOnClientDepleted()
	if settingErr != nil {
		logger.Warning("get RestartXrayOnClientDepleted failed:", settingErr)
	}

	var tx *gorm.DB
	var txStarted time.Time
	committed := false
	defer func() {
		if tx != nil && !committed {
			if rollbackErr := tx.Rollback().Error; rollbackErr == nil && db.Name() == database.DialectPostgres && isNodeSerializationFailure(retErr) {
				retErr = &nodeAccountingConflict{cause: retErr}
			}
			logger.Debugf("node traffic transaction: node_id=%d tx_ms=%d committed=false", nodeID, time.Since(txStarted).Milliseconds())
		}
	}()

	// originGuidFor attributes a synced inbound to the panel that physically
	// hosts it. A node's OWN inbounds report either an empty origin or — on
	// builds that set it locally — the node's own panelGuid; both resolve to
	// selfKey, which is the node's panelGuid unless that GUID is ambiguous
	// (shared with another node or the master, i.e. a cloned server), in which
	// case it falls back to the node-unique id so #4983 attribution doesn't
	// collapse two physical nodes into one bucket. Only a DIFFERENT, non-empty
	// origin (an inbound the node forwards from its own sub-node) is kept as-is,
	// so a chained Node1->Node2->Node3 still attributes Node3's inbounds to Node3.
	readDB := db.WithContext(ctx)
	var nodeRow model.Node
	nodeLockedInTx := false
	if authority != nil && snap.StructuralRevision != "" && db.Name() == database.DialectPostgres {
		txStarted = time.Now()
		var err error
		tx, nodeRow, err = beginNodeAccountingTx(ctx, db, sampledNode, true)
		if err != nil {
			return false, err
		}
		if !authority.permitsConfig(nodeRow) {
			if replay != nil && replay.retrying {
				return false, ErrStaleNodeAccountingSnapshot
			}
			// Release the rejected clean transaction before verified usage-only accounting.
			rollbackErr := tx.Rollback().Error
			tx = nil
			if rollbackErr != nil {
				return false, rollbackErr
			}
			return runFencedUsage()
		}
		readDB = tx
		nodeLockedInTx = true
	} else {
		var err error
		nodeRow, err = loadNodeMergeScope(readDB, nodeID, sampledNode)
		if err != nil {
			return false, err
		}
		if authority != nil {
			if !runtime.SameNodeEnrollment(sampledNode, &nodeRow) {
				return false, ErrIneligibleNodeSnapshot
			}
			if !authority.permitsConfig(nodeRow) {
				return runFencedUsage()
			}
		}
	}
	// Re-read inside the serialized writer: a client added while this snapshot
	// was in flight marks the node dirty after the caller sampled the flag.
	held := authority.heldInbounds(nodeRow)
	if authority != nil {
		dirty = dirty || authority.phase.pending(nodeRow)
	} else {
		dirty = dirty || nodeRow.ConfigDirty
	}
	// Adoption, record sync and sweeps still run on a just-pushed tick; only the
	// client lifecycle merge waits for a snapshot that reflects the push.
	lifecycleFrozen := dirty || justPushed
	nodeRow.Id = nodeID
	selection := nodeSelectionOf(&nodeRow)
	picked := selection.picks(&nodeRow, reportedOrigins(snap.Inbounds))
	selfKey, err := effectiveNodeKeyWithDB(readDB, &nodeRow, masterGuid)
	if err != nil {
		return false, err
	}
	originGuidFor := func(ib *model.Inbound) string { return nodeSnapshotOriginKey(ib, nodeRow.Guid, selfKey) }

	if tx == nil && snap.StructuralRevision != "" {
		// Validate the compact cache and consume its membership in one snapshot,
		// rather than validating outside the write transaction.
		txStarted = time.Now()
		tx, _, err = beginNodeAccountingTx(ctx, db, sampledNode, false)
		if err != nil {
			return false, err
		}
		readDB = tx
	}

	fences, err := readNodeMoveFences(readDB, nodeID)
	if err != nil {
		return false, err
	}
	moving := len(fences.inbounds) > 0
	fences = fences.withHeld(held)
	fencedEmails, err := fences.clientEmails(readDB)
	if err != nil {
		return false, err
	}
	// These clients can also be on an inbound that is moving between other servers.
	movingEmails, err := clientsOfMoves(readDB)
	if err != nil {
		return false, err
	}
	if len(movingEmails) > 0 {
		fencedEmails = maps.Clone(fencedEmails)
		if fencedEmails == nil {
			fencedEmails = make(map[string]struct{}, len(movingEmails))
		}
		maps.Copy(fencedEmails, movingEmails)
	}
	unfenced := len(fences.inbounds)+len(fencedEmails) == 0
	masterRevision, versions, trustedMembership, err := masterSnapshotRevision(readDB, nodeID, snap, &nodeRow, selfKey)
	if err != nil {
		return false, err
	}
	if replay != nil && replay.checked && (masterRevision == "" || replay.master != masterRevision ||
		replay.dirty != dirty || replay.dirtyAt != nodeRow.ConfigDirtyAt) {
		delete(s.snapshotMerges, nodeID)
		return false, ErrStaleNodeAccountingSnapshot
	}
	cached := s.snapshotMerges[nodeID]
	verdicts := recallClientVersions(nodeID, observedAt)
	skipStructure := unfenced && trustedMembership && !dirty && !justPushed && masterRevision != "" && cached != nil && cached.db == db && cached.revision == masterRevision &&
		!verdicts.mustJudge()
	var central []model.Inbound
	var cachedAliases map[string]*model.Inbound
	if skipStructure {
		central = append([]model.Inbound(nil), cached.central...)
		totals := make(map[int]snapshotInboundVersion, len(versions))
		for _, v := range versions {
			totals[v.ID] = v
		}
		for i := range central {
			total := totals[central[i].Id]
			central[i].Up, central[i].Down = total.Up, total.Down
			central[i].NodeCounterUp, central[i].NodeCounterDown = total.NodeCounterUp, total.NodeCounterDown
			central[i].NodeCounterEpoch = total.NodeCounterEpoch
		}
		var valid bool
		cachedAliases, valid = cached.restoreInboundAliases(nodeID, snap, central)
		if !valid {
			skipStructure = false
		}
	}
	if !skipStructure {
		if err := readDB.Model(model.Inbound{}).Where("node_id = ?", nodeID).Find(&central).Error; err != nil {
			return false, err
		}
	}

	prefix := model.NodeTagPrefix(nodeID)
	links := nodeInboundLinks{node: model.Node{Id: nodeID, Guid: nodeRow.Guid}, prefix: prefix, ownKey: selfKey}
	var owedDeletes []model.NodePendingInboundDelete
	tagToCentral := cachedAliases
	// pairInbounds is what a poll that goes over the structure needs, also one that turns out to only later.
	pairInbounds := func() error {
		if links, err = loadNodeInboundLinks(readDB, nodeID); err != nil {
			return err
		}
		if owedDeletes, err = loadNodeInboundDeletes(readDB, nodeID); err != nil {
			return err
		}
		tagToCentral = links.pair(central, snap.Inbounds)
		return nil
	}
	if !skipStructure {
		if err := pairInbounds(); err != nil {
			return false, err
		}
	}

	if len(fences.inbounds) > 0 {
		snap = fences.filterSnapshot(snap, central, tagToCentral)
	}

	coreChanges := newTrafficMutationBatch()
	var renamedClients map[string]string
	// Before anything is read by a client's name.
	if !skipStructure && !lifecycleFrozen {
		verdicts.begin()
		if names := clientsRenamedOnNode(central, tagToCentral, snap, &settingsCache); len(names) > 0 {
			if tx == nil {
				txStarted = time.Now()
				tx = db.WithContext(ctx).Begin()
				if tx.Error != nil {
					return false, tx.Error
				}
				if err := database.LockPostgresWriter(tx); err != nil {
					return false, err
				}
				readDB = tx
			}
			if renamedClients, err = s.followClientRenames(tx, nodeID, names, fencedEmails, verdicts); err != nil {
				return false, err
			}
			if len(renamedClients) > 0 {
				central = nil
				if err := readDB.Model(model.Inbound{}).Where("node_id = ?", nodeID).Find(&central).Error; err != nil {
					return false, err
				}
				if err := pairInbounds(); err != nil {
					return false, err
				}
			}
		}
	}

	namesHere := verdicts.namesHere()
	putNamesHere(snap, namesHere)
	// putNamesInSettings is left out for an unchanged report, whose settings nobody reads.
	listedThere := make(map[*model.Inbound]string)
	putNamesInSettings := func() error {
		for _, ib := range snap.Inbounds {
			if ib == nil {
				continue
			}
			settings, err := editSettingsClients(ib.Settings, "email", namesHere)
			if err != nil {
				return err
			}
			if settings != ib.Settings {
				listedThere[ib], ib.Settings = ib.Settings, settings
			}
		}
		return nil
	}
	if !skipStructure {
		if err := putNamesInSettings(); err != nil {
			return false, err
		}
	}

	var centralClientStats []xray.ClientTraffic
	if len(central) > 0 {
		ids := make([]int, 0, len(central))
		for i := range central {
			ids = append(ids, central[i].Id)
		}
		query := readDB.Model(xray.ClientTraffic{}).Where("inbound_id IN ?", ids)
		if masterRevision != "" {
			query = query.Order("id")
		}
		if err := query.Find(&centralClientStats).Error; err != nil {
			return false, err
		}
	}
	lifecycleRevision := ""

	type csKey struct {
		inboundID int
		email     string
	}
	centralCS := make(map[csKey]*xray.ClientTraffic, len(centralClientStats))
	centralCSByEmail := make(map[string]*xray.ClientTraffic, len(centralClientStats))
	for i := range centralClientStats {
		centralCS[csKey{centralClientStats[i].InboundId, centralClientStats[i].Email}] = &centralClientStats[i]
		centralCSByEmail[centralClientStats[i].Email] = &centralClientStats[i]
	}

	owedResets, err := pendingNodeResets(readDB, nodeID)
	if err != nil {
		return false, err
	}
	owedInboundResets, err := owedNodeInboundResets(readDB, nodeID)
	if err != nil {
		return false, err
	}
	var resetThere, resetPushed []int
	var endedPeriods []model.NodePendingReset
	var endedInboundPeriods []model.NodePendingInboundReset
	foldInboundCounters := func(c, reported *model.Inbound) map[string]any {
		var owed *model.NodePendingInboundReset
		if row, owes := owedInboundResets[c.Id]; owes {
			owed = &row
		} else if row, owes := endedPeriodInboundReset(c, reported, nodeID); owes {
			owedInboundResets[c.Id] = row
			endedInboundPeriods = append(endedInboundPeriods, row)
		}
		if _, owes := owedInboundResets[c.Id]; owes && c.Enable && offByItsCap(reported, now) {
			// The reset takes those counts away and switches it on again.
			reported.Enable = true
		}
		updates, began := foldNodeInboundCounters(c, reported, owed, now)
		switch {
		case owed == nil || !owed.OnSchedule:
		case began:
			resetThere = append(resetThere, c.Id)
		default:
			resetPushed = append(resetPushed, c.Id)
		}
		return updates
	}

	nodeBaselines := make(map[string]nodeTrafficCounter)
	nodeCounterEpochs := make(map[string]int64)
	nodeResetCounts := make(map[string]int)
	dippedWhileFrozen := make(map[string]bool)
	var baselineRows []model.NodeClientTraffic
	if err := readDB.Model(&model.NodeClientTraffic{}).
		Where("node_id = ?", nodeID).
		Find(&baselineRows).Error; err != nil {
		return false, err
	}
	for i := range baselineRows {
		nodeBaselines[baselineRows[i].Email] = nodeTrafficCounter{Up: baselineRows[i].Up, Down: baselineRows[i].Down}
		nodeCounterEpochs[baselineRows[i].Email] = baselineRows[i].CounterEpoch
		nodeResetCounts[baselineRows[i].Email] = baselineRows[i].ResetCount
		if baselineRows[i].DippedWhileFrozen {
			dippedWhileFrozen[baselineRows[i].Email] = true
		}
	}

	var defaultUserId int
	if len(central) > 0 {
		defaultUserId = central[0].UserId
	} else {
		var u model.User
		if err := readDB.Model(model.User{}).Order("id asc").First(&u).Error; err == nil {
			defaultUserId = u.Id
		} else {
			defaultUserId = 1
		}
	}

	// dippedSince reports counters that started again since the last report, of which base is what is left to
	// count from. Only of a node that does not tell is a lower count the sign of a reset.
	dippedSince := func(base nodeTrafficCounter, known bool, lastEpoch int64, canon nodeTrafficCounter, epoch int64) (nodeTrafficCounter, bool) {
		if !known {
			return base, false
		}
		base, began := countingFrom(base, lastEpoch, canon, epoch)
		return base, began || (epoch == 0 || lastEpoch == 0) && (canon.Up < base.Up || canon.Down < base.Down)
	}

	// Union of every email the snapshot still reports, across all inbounds.
	// The (node, email) baseline rows are keyed per node, not per inbound, so
	// the sweeps below must only drop one when the email left the node
	// entirely — an email whose stats moved to (or always lived under) a
	// sibling inbound still needs its baseline for the sibling's delta
	// computation (#5202).
	//
	// Xray counts traffic per email, not per inbound, so a multi-attached
	// client's shared counter is copied onto every inbound it's on. Fold each
	// email to its per-field max (nodeEmailTotals) so divergent copies can't make
	// the reset clamp re-add a lower sibling as fresh traffic (#5274).
	snapEmailsAll := make(map[string]struct{})
	reportedEmails := make(map[string]struct{})
	nodeEmailTotals := make(map[string]nodeTrafficCounter)
	for _, snapIb := range snap.Inbounds {
		if snapIb == nil {
			continue
		}
		for i := range snapIb.ClientStats {
			email := snapIb.ClientStats[i].Email
			snapEmailsAll[email] = struct{}{}
			reportedEmails[email] = struct{}{}
			cur := nodeEmailTotals[email]
			nodeEmailTotals[email] = nodeTrafficCounter{
				Up:   max(cur.Up, clampTrafficCounter(snapIb.ClientStats[i].Up)),
				Down: max(cur.Down, clampTrafficCounter(snapIb.ClientStats[i].Down)),
			}
		}
		if skipStructure {
			for email := range cached.attached[snapIb.Id] {
				reportedEmails[email] = struct{}{}
			}
		} else {
			settingsCache.pin(snapIb.Settings)
			settingsCache.addClientEmails(snapIb.Settings, reportedEmails)
		}
	}

	// The stored row of every reported email, wherever it is homed, so the merge
	// can skip a write that would leave it unchanged. Homed rows share centralCS's pointer.
	statByEmail := make(map[string]*xray.ClientTraffic, len(reportedEmails))
	if len(reportedEmails) > 0 {
		snapEmailList := make([]string, 0, len(reportedEmails))
		for email := range reportedEmails {
			if homed, ok := centralCSByEmail[email]; ok {
				statByEmail[email] = homed
				continue
			}
			snapEmailList = append(snapEmailList, email)
		}
		for _, batch := range chunkStrings(snapEmailList, sqliteMaxVars) {
			var found []xray.ClientTraffic
			if err := readDB.Model(xray.ClientTraffic{}).Where("email IN ?", batch).Find(&found).Error; err != nil {
				return false, err
			}
			for i := range found {
				if homed, ok := centralCSByEmail[found[i].Email]; ok {
					statByEmail[found[i].Email] = homed
					continue
				}
				statByEmail[found[i].Email] = &found[i]
			}
		}
	}

	if masterRevision != "" {
		// A shared accumulator may be homed outside this node. Its stats-only lifecycle
		// changes must invalidate the cache even when the client record is unchanged.
		var outside []xray.ClientTraffic
		for email, row := range statByEmail {
			if centralCSByEmail[email] == nil {
				outside = append(outside, *row)
			}
		}
		lifecycleRows := centralClientStats
		if len(outside) > 0 {
			lifecycleRows = append(slices.Clone(centralClientStats), outside...)
			sort.Slice(lifecycleRows, func(i, j int) bool { return lifecycleRows[i].Id < lifecycleRows[j].Id })
		}
		lifecycleRevision = snapshotLifecycleRevision(lifecycleRows)
		if skipStructure && cached.lifecycleRevision != lifecycleRevision {
			skipStructure = false
			if err := pairInbounds(); err != nil {
				return false, err
			}
			if err := putNamesInSettings(); err != nil {
				return false, err
			}
		}
	}
	if replay != nil {
		if replay.checked && (replay.lifecycle != lifecycleRevision || !maps.Equal(replay.owedResets, owedResets)) {
			delete(s.snapshotMerges, nodeID)
			return false, ErrStaleNodeAccountingSnapshot
		}
		*replay = nodeAccountingReplay{
			checked: true, master: masterRevision, lifecycle: lifecycleRevision,
			dirty: dirty, dirtyAt: nodeRow.ConfigDirtyAt, owedResets: maps.Clone(owedResets),
		}
	}

	// The host rows the node's inbounds already hold count against this merge's adoption.
	hostGroups := adoptableHostGroups(snap.HostGroups)
	hostGroupsSkipped := len(snap.HostGroups) - len(hostGroups)
	hostRowBudget := 0
	var hostGroupIds map[string]string
	if len(hostGroups) > 0 {
		if hostRowBudget, err = adoptedHostRowBudget(readDB, nodeID); err != nil {
			return false, err
		}
	}

	var conflictingTags, resolvedTags []string
	adoptionWaits := false
	var oversizeTags map[string]string
	var claimInputs nodeClaimInputs
	if !skipStructure {
		for _, snapIb := range snap.Inbounds {
			if snapIb != nil {
				settingsCache.pin(snapIb.Settings)
			}
		}
		claimInputs = readNodeClaimInputsCached(snap, &settingsCache)
	}
	if tx == nil {
		txStarted = time.Now()
		tx = db.WithContext(ctx).Begin()
		if tx.Error != nil {
			return false, tx.Error
		}
		if err := database.LockPostgresWriter(tx); err != nil {
			return false, err
		}
	}

	claims := &nodeClientClaims{}
	rawSettings := make(map[*model.Inbound]string, len(snap.Inbounds))
	if !skipStructure {
		oversizeTags = make(map[string]string)
		var knownHere func(*model.ClientRecord) bool
		if authority != nil && authority.adopt && nodeRow.InboundsAdoptedAt == 0 {
			knownHere = reportedWithStoredCredential(snap, &settingsCache)
		}
		claims, err = loadNodeClientClaims(tx, nodeID, claimInputs, knownHere)
		if err != nil {
			return false, err
		}
		if verdicts.judging() {
			if err := verdicts.judgeClientVersions(tx, claims, &clientReport{
				snap: snap, central: tagToCentral, rows: statByEmail, cache: &settingsCache,
				settled: func(c *model.Inbound, email string) bool {
					_, moving := fencedEmails[strings.ToLower(email)]
					_, owed := owedResets[email]
					return !moving && !owed && !fences.protectsInbound(c)
				},
				renewed: func(row *xray.ClientTraffic, cs xray.ClientTraffic) bool {
					base, seen := nodeBaselines[cs.Email]
					_, dipped := dippedSince(base, seen, nodeCounterEpochs[cs.Email], nodeEmailTotals[cs.Email], cs.CounterEpoch)
					return seen && nodeClientRenewed(row, cs, nodeResetCounts[cs.Email], dipped || dippedWhileFrozen[cs.Email])
				},
			}); err != nil {
				return false, err
			}
			verdicts.settle()
			claims.take(verdicts.taken)
		}
		claims.deadlines = verdicts.deadlinesHere(statByEmail)
		// The raw blob stays for the usage-only lookup: those entries are refused from the stored
		// settings, yet the node's usage under them still counts.
		for _, snapIb := range snap.Inbounds {
			if snapIb != nil {
				rawSettings[snapIb] = snapIb.Settings
				applied := claims.applyCached(snapIb, tagToCentral[snapIb.Tag], &settingsCache)
				if applied != snapIb.Settings {
					snapIb.Settings = applied
					settingsCache.pin(applied)
				}
			}
		}
		if len(claims.usageOnly) == 0 {
			settingsCache.retainInbounds(snap.Inbounds)
		}
	}

	structuralChange := len(renamedClients) > 0
	activatedEmails := make(map[string]struct{})
	storedSettingsChanged := structuralChange
	renewals := make(map[string]nodeRenewal)
	var renewedExpiries []model.ClientChangeLog
	var cutOff map[string]struct{}
	var cutOffHere, begunThere, pushedThere []string
	// owesConfig: the node needs something of the panel's, as a deadline, a time zone or where a fallback leads.
	owesConfig := false
	lifecycleLifted := false
	// keptOffThere are clients the node has switched off that this panel allows.
	var keptOffThere []string
	var sweptTags []string
	renamedTags := make(map[string]string)

	var adoptedInbounds []*model.Inbound
	type pendingAdopt struct {
		wireSettings string
		config       map[string]any
	}
	pendingAdopts := make(map[int]pendingAdopt)
	hostIds := make(map[int]int)
	degradedInbounds := map[int]string{}

	newInboundIDs := make(map[int]struct{})

	if !skipStructure {
		// Every pass below walks a central inbound's clients once per snapshot entry that
		// resolves to it, so only the first such entry is merged; repeats are dropped.
		mergedCentral := make(map[int]struct{}, len(central))
		fallbackHosts, err := s.fallbackService.hostsOnNode(tx, nodeID)
		if err != nil {
			return false, err
		}

		var reportedLinks []model.NodeInboundLink
		snapTags := make(map[string]struct{}, len(snap.Inbounds))
		for _, snapIb := range snap.Inbounds {
			if snapIb != nil {
				snapTags[snapIb.Tag] = struct{}{}
			}
		}
		paired := make(map[int]struct{}, len(tagToCentral))
		for _, c := range tagToCentral {
			paired[c.Id] = struct{}{}
		}
		for snapIdx, snapIb := range snap.Inbounds {
			if snapIb == nil {
				continue
			}
			if links.owedInboundDelete(owedDeletes, snapIb) {
				snap.Inbounds[snapIdx] = nil
				continue
			}
			// OpenVPN daemons are local-only; a node snapshot must never create a master row.
			if virtualtunnel.IsVirtualInboundProtocol(snapIb.Protocol) {
				snap.Inbounds[snapIdx] = nil
				continue
			}
			snapTags[snapIb.Tag] = struct{}{}
			c, ok := tagToCentral[snapIb.Tag]
			// The tag of a row the node has not taken may name another inbound there: one of this panel that was
			// moved onto the tag on the node, or one of the node's own.
			if ok && !c.KnownToNode() && !sameNodeInbound(c, snapIb) {
				if links.linkedOnNode(central, paired, snapIb) != nil {
					ok = false
				} else if dirty || !c.Enable || fences.protectsInbound(c) {
					conflictingTags = append(conflictingTags, snapIb.Tag)
					snap.Inbounds[snapIdx] = nil
					continue
				}
			}
			if !ok {
				if c = links.linkedOnNode(central, paired, snapIb); c != nil {
					ok = true
					tagToCentral[snapIb.Tag] = c
					paired[c.Id] = struct{}{}
				}
			}
			if ok && !dirty && !links.renaming(c) && !fences.protectsInbound(c) && links.misnames(c, snapIb, snapTags) {
				before, err := followNodeRename(tx, nodeID, c, snapIb.Tag)
				if err != nil {
					return false, err
				}
				if before != "" {
					renamedTags[before] = c.Tag
					structuralChange = true
					sampledNode = withInboundTag(sampledNode, c.Tag)
				}
			}
			if !ok {
				origin := originGuidFor(snapIb)
				var compatible []*model.Inbound
				for i := range central {
					candidate := &central[i]
					// An empty origin is a master-created inbound not yet tag-matched: hosted here.
					candidateOrigin := candidate.OriginNodeGuid
					if candidateOrigin == "" {
						candidateOrigin = selfKey
					}
					if _, elsewhere := paired[candidate.Id]; elsewhere {
						continue
					}
					if candidateOrigin == origin && listenerOf(candidate) == listenerOf(snapIb) && !links.renaming(candidate) &&
						(candidate.KnownToNode() || !dirty && candidate.Enable && !fences.protectsInbound(candidate) || sharesInboundIdentity(candidate, snapIb)) {
						compatible = append(compatible, candidate)
					}
				}
				switch len(compatible) {
				case 1:
					c, ok = compatible[0], true
					tagToCentral[snapIb.Tag] = c
					paired[c.Id] = struct{}{}
				case 0:
					// A genuinely new inbound follows the normal adoption path.
				default:
					return false, fmt.Errorf("setRemoteTraffic: inbound %q has ambiguous compatible central aliases", snapIb.Tag)
				}
			}
			if ok {
				if _, merged := mergedCentral[c.Id]; merged {
					snap.Inbounds[snapIdx] = nil
					continue
				}
				mergedCentral[c.Id] = struct{}{}
				if !dirty && !fences.protectsInbound(c) {
					reportedLinks = append(reportedLinks, links.to(c.Id, snapIb.Id, snapIb.Tag, c.Tag, snap.ConfigMark))
				}
			}
			if reason := oversizeNodeInbound(snapIb); reason != "" {
				oversizeTags[snapIb.Tag] = reason
				if !ok {
					snap.Inbounds[snapIdx] = nil
					continue
				}
				// The panel's own inbound may be this large: its config stays, its usage still counts.
				snapIb.StreamSettings, snapIb.Sniffing, snapIb.Remark = c.StreamSettings, c.Sniffing, c.Remark
			}
			if !ok {
				// A tag outside the selection is in the snapshot only as a renamed managed inbound.
				if _, selected := picked[snapIb.Tag]; dirty || !selected {
					continue
				}
				if snap.HostGroupsUnknown {
					adoptionWaits = true
					continue
				}
				// The node will need this tag for an inbound of the panel that still has another one there.
				if slices.ContainsFunc(central, func(c model.Inbound) bool { return strings.TrimPrefix(c.Tag, prefix) == snapIb.Tag }) {
					conflictingTags = append(conflictingTags, snapIb.Tag)
					snap.Inbounds[snapIdx] = nil
					continue
				}
				// The n<id>- form lets this panel and the node both own a port. A tag that starts like it
				// always gets it, or a push would strip what belongs to the node's tag.
				pickFreeTag := func() (string, error) {
					candidates := []string{snapIb.Tag, prefix + snapIb.Tag}
					if strings.HasPrefix(snapIb.Tag, prefix) {
						candidates = candidates[1:]
					}
					for _, t := range candidates {
						var owner model.Inbound
						err := tx.Where("tag = ?", t).First(&owner).Error
						if errors.Is(err, gorm.ErrRecordNotFound) {
							return t, nil
						}
						if err != nil {
							return "", err
						}
					}
					return "", nil
				}
				chosenTag, err := pickFreeTag()
				if err != nil {
					return false, err
				}
				if chosenTag == "" {
					conflictingTags = append(conflictingTags, snapIb.Tag)
					continue
				}
				resolvedTags = append(resolvedTags, snapIb.Tag)
				newIb := model.Inbound{
					UserId:                defaultUserId,
					NodeID:                &nodeID,
					OriginNodeGuid:        originGuidFor(snapIb),
					Tag:                   chosenTag,
					Listen:                snapIb.Listen,
					Port:                  snapIb.Port,
					Protocol:              snapIb.Protocol,
					Settings:              snapIb.Settings,
					StreamSettings:        snapIb.StreamSettings,
					Sniffing:              snapIb.Sniffing,
					TrafficReset:          snapIb.TrafficReset,
					TrafficResetDay:       normalizeTrafficResetDay(snapIb.TrafficResetDay),
					TrafficResetZone:      snapIb.TrafficResetZone,
					LastTrafficResetTime:  snapIb.LastTrafficResetTime,
					Enable:                snapIb.Enable,
					Remark:                snapIb.Remark,
					SubSortIndex:          normalizeSubSortIndex(snapIb.SubSortIndex),
					ExcludeFromSub:        snapIb.ExcludeFromSub,
					Total:                 snapIb.Total,
					ExpiryTime:            snapIb.ExpiryTime,
					Up:                    snapIb.Up,
					Down:                  snapIb.Down,
					NodeCounterUp:         snapIb.Up,
					NodeCounterDown:       snapIb.Down,
					NodeCounterEpoch:      snapIb.CounterEpoch,
					DisableFlow:           snapIb.DisableFlow,
					PreserveClientTraffic: snapIb.PreserveClientTraffic,
				}
				newIb.ShareAddrStrategy, newIb.ShareAddr = adoptedShareAddress(&model.Inbound{ShareAddrStrategy: "node"}, snapIb)
				rejected, err := withMergeSavepoint(tx, func() error { return tx.Create(&newIb).Error })
				if err != nil {
					return false, err
				}
				if rejected != nil {
					if isNodeSerializationFailure(rejected) {
						return false, rejected
					}
					logger.Warningf("setRemoteTraffic: create central inbound for tag %q failed: %v", snapIb.Tag, rejected)
					continue
				}
				tagToCentral[snapIb.Tag] = &newIb
				if hostGroupIds == nil {
					if hostGroupIds, err = adoptedGroupIds(tx, nodeID, hostGroups); err != nil {
						return false, err
					}
				}
				rows, skipped := adoptedHostRows(hostGroups, hostGroupIds, snapIb.Id, newIb.Id, hostRowBudget)
				hostGroupsSkipped += skipped
				if len(rows) > 0 {
					rejected, err := withMergeSavepoint(tx, func() error { return tx.Create(&rows).Error })
					if err != nil {
						return false, err
					}
					if rejected == nil {
						hostRowBudget -= len(rows)
						adoptedHostIds(hostGroups, hostGroupIds, snapIb.Id, rows, hostIds)
					} else if isNodeSerializationFailure(rejected) {
						return false, rejected
					} else {
						logger.Warningf("setRemoteTraffic: adopt host rows for tag %q failed: %v", newIb.Tag, rejected)
					}
				}
				newInboundIDs[newIb.Id] = struct{}{}
				pendingAdopts[newIb.Id] = pendingAdopt{wireSettings: snapIb.Settings}
				mergedCentral[newIb.Id] = struct{}{}
				reportedLinks = append(reportedLinks, links.to(newIb.Id, snapIb.Id, snapIb.Tag, newIb.Tag, snap.ConfigMark))
				structuralChange = true
				continue
			}

			// Adopting the node's settings verbatim would re-add a client the master
			// deleted moments ago if this snapshot was fetched before the deletion
			// push landed — filter just-deleted emails out while their tombstone lives.
			adoptedSettings := snapIb.Settings
			if stripped, changed := stripTombstonedClientsCached(adoptedSettings, &settingsCache); changed {
				adoptedSettings = stripped
			}
			if deduped, changed := dedupeSettingsClientsCached(adoptedSettings, &settingsCache); changed {
				adoptedSettings = deduped
			}
			if _, managed := fallbackHosts[c.Id]; managed {
				adoptedSettings = model.SettingsWithoutFallbacks(adoptedSettings)
			}
			updates := foldInboundCounters(c, snapIb)
			if updates == nil {
				updates = map[string]any{}
			}
			protected := fences.protectsInbound(c)
			if !dirty && !protected && snapshotDropsEveryHubClient(tx, c.Id, adoptedSettings, snap.ConfigMark.VouchesForAnEmptyList(), &settingsCache) {
				degradedInbounds[c.Id] = c.Tag
			} else if !dirty && !protected {
				if c.ExcludeFromSub && !snapIb.ExcludeFromSub || c.DisableFlow && !snapIb.DisableFlow {
					if err := loadInboundBasesTx(tx, []*model.Inbound{c}); err != nil {
						return false, err
					}
				}
				pendingAdopts[c.Id] = pendingAdopt{wireSettings: adoptedSettings, config: nodeInboundConfigUpdates(c, snapIb)}
				owesConfig = owesConfig || missesResetZone(c, snapIb, snap) || missesFlags(c, snapIb)
				// A rule to an inbound that was off may be missing there until now.
				if fallbackTargetChanged(c, snapIb) || snapIb.Enable && !c.Enable {
					linked, err := s.fallbackService.HasDerivedFallbackTo(tx, c.Id)
					if err != nil {
						return false, err
					}
					owesConfig = owesConfig || linked
				}
			}
			// Physical-home attribution is independent of config-dirty state, so
			// keep it current even while the node has pending offline edits. Writes
			// once to backfill an existing row, then stays equal (#4983).
			if og := originGuidFor(snapIb); !protected && c.OriginNodeGuid != og {
				updates["origin_node_guid"] = og
			}

			if len(updates) > 0 {
				if err := tx.Model(model.Inbound{}).
					Where("id = ?", c.Id).
					Updates(updates).Error; err != nil {
					return false, err
				}
			}
		}

		if err := saveNodeInboundLinks(tx, nodeID, links, reportedLinks); err != nil {
			return false, err
		}
		if hostGroupsSkipped > 0 {
			logger.Warningf(
				"setRemoteTraffic: node %d: left out %d host group adoption(s) — a group is limited to %d bytes and the node's inbounds to %d host rows",
				nodeID, hostGroupsSkipped, maxAdoptedHostGroupBytes, maxAdoptedHostRows,
			)
		}

		// The inbound each reported email now lives under, so a swept inbound's
		// accumulator rows follow the email instead of being dropped and re-seeded at 0.
		snapEmailHome := make(map[string]int, len(snapEmailsAll))
		for _, snapIb := range snap.Inbounds {
			if snapIb == nil {
				continue
			}
			home, ok := tagToCentral[snapIb.Tag]
			if !ok {
				continue
			}
			for i := range snapIb.ClientStats {
				if _, taken := snapEmailHome[snapIb.ClientStats[i].Email]; !taken {
					snapEmailHome[snapIb.ClientStats[i].Email] = home.Id
				}
			}
		}

		for _, c := range central {
			if dirty || fences.protectsInbound(&c) {
				continue
			}
			if len(snapTags) == 0 && !snap.ConfigMark.VouchesForAnEmptyList() {
				continue
			}
			if _, kept := paired[c.Id]; kept {
				continue
			}
			if !absenceMeansDeleted(selection, &nodeRow, &c) || snap.HeldBackOrigin != "" && c.OriginNodeGuid == snap.HeldBackOrigin {
				continue
			}
			// This drops the central inbound and its unreported clients' history, so say
			// so: silent removal is indistinguishable from an inbound never arriving.
			logger.Warningf("setRemoteTraffic: node %d no longer reports inbound %q (id %d, port %d) — removing it centrally", nodeID, c.Tag, c.Id, c.Port)
			var goneEmails []string
			if err := tx.Model(xray.ClientTraffic{}).
				Where("inbound_id = ?", c.Id).
				Pluck("email", &goneEmails).Error; err != nil {
				return false, err
			}
			if len(goneEmails) > 0 {
				// Baselines are per (node, email), not per inbound: keep them for
				// emails the snapshot still reports under a sibling inbound (#5202).
				baselineGone := make([]string, 0, len(goneEmails))
				for _, e := range goneEmails {
					if _, still := snapEmailsAll[e]; !still {
						baselineGone = append(baselineGone, e)
					}
				}
				// Chunk to avoid SQLite bind var limit when a node has many clients
				// removed (e.g. after API bulk delete or structural change on node inbound).
				for _, batch := range chunkStrings(baselineGone, sqliteMaxVars) {
					if err := tx.Where("node_id = ? AND email IN ?", nodeID, batch).
						Delete(&model.NodeClientTraffic{}).Error; err != nil {
						return false, err
					}
				}
				// The per-email row is the shared accumulator across every inbound
				// (and node) the email is attached to. Only drop it when this was the
				// email's last inbound — wiping it while a sibling still feeds it
				// loses the summed history, and the next node sync would re-seed the
				// row with that node's counter alone.
				sharedEmails, sErr := s.emailsUsedByOtherInbounds(tx, goneEmails, c.Id)
				if sErr != nil {
					return false, sErr
				}
				kept, sErr := clientRecordEmails(tx, goneEmails)
				if sErr != nil {
					return false, sErr
				}
				delEmails := make([]string, 0, len(goneEmails))
				rehome := make(map[int][]string)
				for _, e := range goneEmails {
					if home, still := snapEmailHome[e]; still {
						rehome[home] = append(rehome[home], e)
						if row, ok := centralCS[csKey{c.Id, e}]; ok {
							delete(centralCS, csKey{c.Id, e})
							row.InboundId = home
							centralCS[csKey{home, e}] = row
						}
						continue
					}
					// Usage, quota and expiry of a client that stays on the panel live on this row.
					if _, stays := kept[e]; !stays && !sharedEmails[strings.ToLower(strings.TrimSpace(e))] {
						delEmails = append(delEmails, e)
					}
				}
				for home, emails := range rehome {
					for _, batch := range chunkStrings(emails, sqliteMaxVars) {
						if err := tx.Model(xray.ClientTraffic{}).
							Where("inbound_id = ? AND email IN ?", c.Id, batch).
							Update("inbound_id", home).Error; err != nil {
							return false, err
						}
					}
				}
				for _, batch := range chunkStrings(delEmails, sqliteMaxVars) {
					if err := tx.Where("inbound_id = ? AND email IN ?", c.Id, batch).
						Delete(&xray.ClientTraffic{}).Error; err != nil {
						return false, err
					}
				}
			}
			var left []int
			if err := tx.Model(&model.ClientInbound{}).Where("inbound_id = ?", c.Id).Pluck("client_id", &left).Error; err != nil {
				return false, err
			}
			fallbackServers, err := s.deleteInboundRow(tx, c.Id)
			if err != nil {
				return false, err
			}
			owesConfig = owesConfig || slices.Contains(fallbackServers, nodeID)
			if err := noteClientsLeftByNode(tx, left, nodeID); err != nil {
				return false, err
			}
			sweptTags = append(sweptTags, c.Tag)
			structuralChange = true
		}

	} else {
		for _, ib := range snap.Inbounds {
			if ib == nil {
				continue
			}
			c := tagToCentral[ib.Tag]
			if c == nil {
				continue
			}
			if updates := foldInboundCounters(c, ib); len(updates) > 0 {
				if err := tx.Model(&model.Inbound{}).Where("id = ?", c.Id).Updates(updates).Error; err != nil {
					return false, err
				}
			}
		}
	}

	baselineChanges := make(map[string]model.NodeClientTraffic)
	var trafficWrites []nodeClientTrafficWrite
	stageBaseline := func(email string, counter nodeTrafficCounter, epoch int64, resetCount int, dipped bool) {
		baselineChanges[email] = model.NodeClientTraffic{
			NodeId: nodeID, Email: email, Up: counter.Up, Down: counter.Down, DippedWhileFrozen: dipped,
			ResetCount: resetCount, CounterEpoch: epoch,
		}
		nodeBaselines[email] = counter
		nodeCounterEpochs[email] = epoch
		nodeResetCounts[email] = resetCount
		if dipped {
			dippedWhileFrozen[email] = true
		} else {
			delete(dippedWhileFrozen, email)
		}
	}
	panelPlans, err := panelOwnedPlans(tx, nodeID, snap, statByEmail)
	if err != nil {
		return false, err
	}
	maps.DeleteFunc(panelPlans, func(email string, _ struct{}) bool { _, taken := verdicts.taken[email]; return taken })
	deadlinesHere := verdicts.deadlinesHere(statByEmail)
	switches, err := loadNodeSwitches(tx, nodeID, snap)
	if err != nil {
		return false, err
	}
	for _, snapIb := range snap.Inbounds {
		if snapIb == nil {
			continue
		}
		c, ok := tagToCentral[snapIb.Tag]
		if !ok {
			continue
		}
		protected := fences.protectsInbound(c)
		snapEmails := make(map[string]struct{}, len(snapIb.ClientStats))
		// Parsed once per inbound on the first renewal candidate, not per client.
		var snapExpiries map[string]int64
		var attachedOnNode map[string]struct{}
		var membershipKnown bool
		if skipStructure {
			attachedOnNode, membershipKnown = cached.attached[snapIb.Id]
		} else {
			attachedOnNode, membershipKnown = snapshotAttachedEmailsCached(snapIb.Settings, &settingsCache)
		}
		usageOnly := claims.usageOnlyInCached(rawSettings[snapIb], &settingsCache)
		if membershipKnown && !skipStructure {
			maps.Copy(attachedOnNode, usageOnly)
		}
		for _, cs := range snapIb.ClientStats {
			// A node detach keeps the stat row, so its quota and verdict are stale (#6724).
			if _, attached := attachedOnNode[strings.ToLower(cs.Email)]; membershipKnown && !attached {
				continue
			}
			snapEmails[cs.Email] = struct{}{}
			cs.LastOnline = min(cs.LastOnline, now)
			if _, ours := panelPlans[cs.Email]; ours {
				copyTrafficPlan(&cs, statByEmail[cs.Email])
			}
			if deadline, ours := deadlinesHere[cs.Email]; ours {
				cs.ExpiryTime = deadline
			}
			nodeCount, lastCount := cs.ResetCount, nodeResetCounts[cs.Email]

			// Node-wide total, not this inbound's possibly-stale copy (#5274).
			canon := nodeEmailTotals[cs.Email]
			base, seen := nodeBaselines[cs.Email]
			lastEpoch := nodeCounterEpochs[cs.Email]
			owedReset, owes := owedResets[cs.Email]
			mayHaveBegun := owes && (owedReset.AfterRenewal || owedReset.OnSchedule)
			// known is a baseline to judge by; only a seen one may be counted from.
			known := seen
			if mayHaveBegun && !seen && owedReset.NodeSeen {
				base = nodeTrafficCounter{Up: owedReset.NodeUp, Down: owedReset.NodeDown}
				lastEpoch, lastCount, known = owedReset.NodeCounterEpoch, owedReset.NodeResetCount, true
			}
			base, dippedNow := dippedSince(base, known, lastEpoch, canon, cs.CounterEpoch)
			// A dip seen while frozen stays owed until an unfrozen tick judges it.
			counterDipped := dippedWhileFrozen[cs.Email] || dippedNow
			// fromZero: its counters started again, and none of that has been counted yet.
			sameRenewal, fromZero := false, false
			if master := statByEmail[cs.Email]; master != nil && mayHaveBegun {
				switch {
				case owedReset.AfterRenewal && nodeRenewedItself(master, cs, lastCount, known, counterDipped, now):
					sameRenewal = true
					fromZero = known && (dippedNow || countsOwnRenewals(cs, lastCount))
					owesConfig = owesConfig || cs.ExpiryTime != master.ExpiryTime
				case owedReset.OnSchedule && dippedNow:
					fromZero = true
				case owedReset.OnSchedule || cs.ExpiryTime <= 0 || cs.ExpiryTime >= master.ExpiryTime:
					owedReset.AfterRenewal, owedReset.OnSchedule = false, false
					owedResets[cs.Email] = owedReset
					pushedThere = append(pushedThere, cs.Email)
				}
				if sameRenewal || fromZero {
					delete(owedResets, cs.Email)
					begunThere = append(begunThere, cs.Email)
				}
			}
			if fromZero {
				base = nodeTrafficCounter{}
			}
			// One the panel keeps off has to stay off, and a reset would switch it on there.
			if row := statByEmail[cs.Email]; seen && !owes && row != nil && row.Enable && countsEndedPeriod(lastEpoch, cs.CounterEpoch) {
				owedResets[cs.Email] = endedPeriodReset(nodeID, cs.Email, canon, nodeCount, cs.CounterEpoch)
				endedPeriods = append(endedPeriods, owedResets[cs.Email])
			}
			// Until the node applies a reset it owes, its verdict rests on the
			// pre-reset counters: only usage may move for this client.
			_, owed := owedResets[cs.Email]
			_, onlyUsage := usageOnly[strings.ToLower(cs.Email)]
			_, movingEmail := fencedEmails[strings.ToLower(cs.Email)]
			_, rejoined := claims.rejoined[cs.Email]
			clientFrozen := lifecycleFrozen || owed || onlyUsage || protected || movingEmail || rejoined

			var deltaUp, deltaDown int64
			if known {
				if deltaUp = canon.Up - base.Up; deltaUp < 0 {
					deltaUp = 0
				}
				if deltaDown = canon.Down - base.Down; deltaDown < 0 {
					deltaDown = 0
				}
			}

			if _, rowExists := statByEmail[cs.Email]; !rowExists {
				if dirty || protected || movingEmail {
					continue
				}
				_, isNewInbound := newInboundIDs[c.Id]
				// On a known inbound a missing row plus a live tombstone means the
				// master just deleted this client and the snapshot predates the
				// deletion push — recreating the row (at zero) would resurrect the
				// client. A freshly adopted inbound still gets its row (seeded at
				// zero) so adoption semantics stay intact.
				if !isNewInbound && isClientEmailTombstoned(cs.Email) {
					continue
				}
				var seedUp, seedDown int64
				if isNewInbound && !isClientEmailTombstoned(cs.Email) {
					seedUp, seedDown = canon.Up, canon.Down
				}
				row := &xray.ClientTraffic{
					InboundId:    c.Id,
					Email:        cs.Email,
					Enable:       cs.Enable,
					Total:        cs.Total,
					ExpiryTime:   cs.ExpiryTime,
					Reset:        cs.Reset,
					ResetDay:     cs.ResetDay,
					ResetWeekday: cs.ResetWeekday,
					ResetMax:     cs.ResetMax,
					ResetCount:   cs.ResetCount,
					Up:           seedUp,
					Down:         seedDown,
					LastOnline:   cs.LastOnline,
				}
				if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "email"}}, DoNothing: true}).
					Create(row).Error; err != nil {
					return false, err
				}
				centralCS[csKey{c.Id, cs.Email}] = row
				centralCSByEmail[cs.Email] = row
				statByEmail[cs.Email] = row
				switches.adopt(&cs)
				if row.ExpiryTime > 0 {
					activatedEmails[row.Email] = struct{}{}
				}
				structuralChange = true
				stageBaseline(cs.Email, canon, cs.CounterEpoch, nodeCount, false)
				continue
			}

			existing := statByEmail[cs.Email]
			_, edited := verdicts.edited[cs.Email]
			deadline := cs.ExpiryTime
			if existing != nil && !edited {
				deadline = mergeActivationExpiry(existing.ExpiryTime, cs.ExpiryTime)
			}
			if existing != nil {
				expiryChanged := !clientFrozen && existing.ExpiryTime != deadline
				// Only a real latch to disabled is structural; one-way merge never
				// re-enables from the node.
				enableChanged := !clientFrozen && existing.Enable && !cs.Enable &&
					!nodeDisableIsStale(existing, canon.Up+canon.Down, now, deltaUp, deltaDown)
				metaChanged := !clientFrozen && trafficPlanDiffers(existing, &cs)
				if enableChanged || metaChanged || expiryChanged {
					structuralChange = true
				}
			}

			// A switch by the node's own admin is an edit, unlike a cut-off by the limits it runs with.
			enable, switched := false, false
			if existing != nil && !clientFrozen {
				planned := *existing
				planned.ExpiryTime = deadline
				copyTrafficPlan(&planned, &cs)
				enable, switched = switches.judge(&cs, existing.Enable, masterLimitsAllowClient(existing, now, 0, 0),
					masterLimitsAllowClient(&planned, now, deltaUp, deltaDown))
				structuralChange = structuralChange || switched
			}

			unjudged := clientFrozen && !sameRenewal
			renewed := !clientFrozen && !sameRenewal && known && existing != nil && nodeClientRenewed(existing, cs, lastCount, counterDipped)
			if renewed {
				// Reject when the node's own settings still carry the old absolute:
				// lagging ClientStats after a master shorten mimic a renew (#6228).
				if snapExpiries == nil {
					snapExpiries = settingsClientAbsoluteExpiriesCached(snapIb.Settings, &settingsCache)
				}
				if se, ok := snapExpiries[cs.Email]; ok && se <= existing.ExpiryTime {
					renewed, unjudged = false, true
				}
			}
			if renewed && existing.ResetMax > 0 && existing.ResetCount >= existing.ResetMax {
				// The node counted fewer periods than the panel allows in all: the plan has ended.
				renewed, lifecycleLifted = false, true
			}
			if renewed && renewsOnPanelCalendar(existing, cs, now) {
				renewed, unjudged = false, true
			}
			if renewed {
				renewal := nodeRenewal{deadline: cs.ExpiryTime}
				cs.ResetCount = existing.ResetCount + renewedPeriods(existing.ExpiryTime, cs, nodeCount-lastCount)
				renewedExpiries = append(renewedExpiries, renewedExpiryChange(cs.Email, existing.ExpiryTime, cs.ExpiryTime))
				period := cs
				period.Up, period.Down = canon.Up, canon.Down
				inForce := masterLimitsAllowClient(&period, now, 0, 0)
				switch {
				case !existing.Enable:
					// The node cannot tell: old ones switch every client on, others keep off one they were told
					// is off. And the core checks no limit, so the period must run by the master's clock too.
					if cutOff == nil {
						if cutOff, err = cutOffClients(tx, statByEmail); err != nil {
							return false, err
						}
					}
					_, cs.Enable = cutOff[cs.Email]
					cs.Enable = cs.Enable && inForce
					renewal.restore = cs.Enable
				case !cs.Enable && inForce:
					cs.Enable = true
				case !cs.Enable:
					cutOffHere = append(cutOffHere, cs.Email)
				}
				if switched {
					cs.Enable = enable
				}
				renewals[cs.Email] = renewal
				// A renewal starts a fresh quota window: adopt the node's counters
				// and enable state, drop stale pushes (mirrors autoRenewClients).
				trafficWrites = append(trafficWrites, nodeClientTrafficWrite{stats: cs, canon: canon, renewed: true})
				existing.Up = canon.Up
				existing.Down = canon.Down
				existing.Enable = cs.Enable
				copyTrafficPlan(existing, &cs)
				existing.ExpiryTime = cs.ExpiryTime
				activatedEmails[cs.Email] = struct{}{}
				existing.ResetCount = cs.ResetCount
				existing.LastOnline = max(existing.LastOnline, cs.LastOnline)
				structuralChange = true
			} else {
				// The row as the UPDATE below would leave it, computed from its
				// pre-update values exactly as the SQL reads them.
				row := statByEmail[cs.Email]
				next := *row
				next.Up = clampTrafficCounter(row.Up + deltaUp)
				next.Down = clampTrafficCounter(row.Down + deltaDown)
				next.LastOnline = max(row.LastOnline, cs.LastOnline)
				if !clientFrozen {
					if !cs.Enable && !nodeDisableIsStale(row, canon.Up+canon.Down, now, deltaUp, deltaDown) {
						next.Enable = false
					}
					next.ExpiryTime = deadline
					copyTrafficPlan(&next, &cs)
				}
				if switched {
					next.Enable = enable
				}
				// A multi-attached client is reported once per inbound and an idle one
				// every tick: rewriting an unchanged row only holds its lock longer.
				if next != *row {
					trafficWrites = append(trafficWrites, nodeClientTrafficWrite{
						stats: cs, canon: canon, frozen: clientFrozen, edited: edited, deltaUp: deltaUp, deltaDown: deltaDown,
					})
					if row.ExpiryTime <= 0 && next.ExpiryTime > 0 {
						activatedEmails[cs.Email] = struct{}{}
					}
					if row.Enable && !next.Enable {
						cutOffHere = append(cutOffHere, cs.Email)
					}
					*row = next
				}
			}
			// The baseline follows the node so a delta is added once. A tick that cannot judge a renewal keeps
			// its evidence, the old count and the dip, unless that was seen in a period that has ended.
			stillOwed := (clientFrozen || unjudged) && counterDipped && !owedResets[cs.Email].AfterRenewal
			if known && unjudged {
				nodeCount = lastCount
			}
			if seen && nodeBaselines[cs.Email] == canon && lastEpoch == cs.CounterEpoch && lastCount == nodeCount && stillOwed == dippedWhileFrozen[cs.Email] {
				continue
			}
			stageBaseline(cs.Email, canon, cs.CounterEpoch, nodeCount, stillOwed)
		}

		if skipStructure || protected {
			continue
		}
		for k, existing := range centralCS {
			if dirty {
				continue
			}
			if k.inboundID != c.Id {
				continue
			}
			if _, moving := fencedEmails[strings.ToLower(k.email)]; moving {
				continue
			}
			if _, degraded := degradedInbounds[c.Id]; degraded {
				continue
			}
			if _, kept := snapEmails[k.email]; kept {
				continue
			}
			// Gone from this inbound's stats but still reported by the node under
			// a sibling inbound: both the shared accumulator row and the (node,
			// email) baseline must survive, or the sibling's next delta would
			// compute against nothing and freeze the counter (#5202).
			if _, still := snapEmailsAll[k.email]; still {
				continue
			}
			baseline := tx.Where("node_id = ? AND email = ?", nodeID, existing.Email).Delete(&model.NodeClientTraffic{})
			if baseline.Error != nil {
				return false, baseline.Error
			}
			// Same shared-accumulator rule as the inbound-removal sweep above:
			// the row stays with the email's other inbound, or every later merge finds it here again.
			home, hErr := otherInboundOf(tx, existing.Email, c.Id)
			if hErr != nil {
				return false, hErr
			}
			row := tx.Model(&xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", c.Id, existing.Email)
			switch {
			case home != 0:
				row = row.Update("inbound_id", home)
				existing.InboundId = home
			case clientRecordExists(tx, existing.Email):
				// Usage, quota and expiry live on this row, so a client the orphan
				// sweep will mark keeps it until the reaper confirms the removal.
				structuralChange = structuralChange || baseline.RowsAffected > 0
				continue
			default:
				row = row.Delete(&xray.ClientTraffic{})
			}
			if row.Error != nil {
				return false, row.Error
			}
			structuralChange = true
		}
	}

	syncFailedInbounds := map[int]struct{}{}
	if skipStructure && structuralChange {
		// A stats-only lifecycle transition can resume structural writes on a cache hit.
		// Recheck ownership in this transaction before trusting the node's client fields.
		if err := putNamesInSettings(); err != nil {
			return false, err
		}
		for _, ib := range snap.Inbounds {
			if ib != nil {
				settingsCache.pin(ib.Settings)
			}
		}
		claims, err = loadNodeClientClaims(tx, nodeID, readNodeClaimInputsCached(snap, &settingsCache), nil)
		if err != nil {
			return false, err
		}
		claims.deadlines = deadlinesHere
		for _, ib := range snap.Inbounds {
			if ib != nil {
				rawSettings[ib] = ib.Settings
				applied := claims.applyCached(ib, tagToCentral[ib.Tag], &settingsCache)
				if applied != ib.Settings {
					ib.Settings = applied
					settingsCache.pin(applied)
				}
			}
		}
		settingsCache.retainInbounds(snap.Inbounds)
	}
	if !skipStructure || structuralChange {
		unconfirmed, err := inboundsWithRosterRemovals(tx, nodeID)
		if err != nil {
			return false, err
		}
		baseSources, err := inboundBaseSources(tx, nodeID)
		if err != nil {
			return false, err
		}
		detached := make(map[int]struct{})
		// What the node has of a client that waits for a move is judged later; pushing the old state over it
		// would take that away.
		judged := statByEmail
		if len(movingEmails) > 0 {
			judged = maps.Clone(statByEmail)
			maps.DeleteFunc(judged, func(email string, _ *xray.ClientTraffic) bool {
				_, waits := movingEmails[strings.ToLower(email)]
				return waits
			})
		}
		for _, snapIb := range snap.Inbounds {
			if snapIb == nil {
				continue
			}
			c, ok := tagToCentral[snapIb.Tag]
			if !ok {
				continue
			}
			if dirty || fences.protectsInbound(c) {
				continue
			}
			clients, gcErr := settingsCache.clients(snapIb.Settings)
			if gcErr != nil {
				logger.Warningf("setRemoteTraffic: parse clients for tag %q failed: %v", snapIb.Tag, gcErr)
				syncFailedInbounds[c.Id] = struct{}{}
				continue
			}
			csByEmail := make(map[string]xray.ClientTraffic, len(snapIb.ClientStats))
			for _, cs := range snapIb.ClientStats {
				csByEmail[cs.Email] = cs
			}
			filtered := clients[:0]
			rejoins, gives := false, false
			for i := range clients {
				if isClientEmailTombstoned(clients[i].Email) {
					continue
				}
				existing := statByEmail[clients[i].Email]
				var csPtr *xray.ClientTraffic
				if cs, hit := csByEmail[clients[i].Email]; hit {
					csCopy := cs
					csPtr = &csCopy
				}
				applyMasterClientLifecycle(&clients[i], existing, csPtr)
				if _, waits := movingEmails[strings.ToLower(clients[i].Email)]; waits && existing != nil {
					clients[i].ExpiryTime = existing.ExpiryTime
				}
				filtered = append(filtered, clients[i])
				if _, back := claims.rejoined[clients[i].Email]; back {
					rejoins = true
				}
				if _, back := verdicts.given[clients[i].Email]; back {
					gives = true
				}
			}
			// A degraded node (reset/restart/removal) reports zero clients for an inbound the
			// hub populates; adopting it empties links and ReapSyncOrphans deletes shared clients (#6734).
			if _, degraded := degradedInbounds[c.Id]; degraded {
				// The push that brings them back claims every one of them.
				if err := tx.Where("inbound_id = ?", c.Id).Delete(&model.NodeInboundBase{}).Error; err != nil {
					return false, err
				}
				logger.Warningf("setRemoteTraffic: node %d reported zero clients for tag %q while the hub still has attached clients — keeping them and re-pushing", nodeID, snapIb.Tag)
				syncFailedInbounds[c.Id] = struct{}{}
				continue
			}
			p, adopt := pendingAdopts[c.Id]
			_, isNew := newInboundIDs[c.Id]
			adoptedSettings := p.wireSettings
			liftChanged, mayWait := false, false
			var off []string
			if adopt && !isNew {
				// Use the staged traffic values before flushing their SQL updates (#6228).
				if lifted, changed := liftClientLifecycleInSettingsCached(p.wireSettings, judged, &settingsCache); changed {
					adoptedSettings, liftChanged = lifted, true
					off, mayWait = clientsOnlyKeptOff(p.wireSettings, judged, &settingsCache)
					off = switches.notHeld(off)
				}
			}
			updates := p.config
			settingsChanged := adopt && c.Settings != adoptedSettings
			if settingsChanged {
				if updates == nil {
					updates = make(map[string]any, 1)
				}
				updates["settings"] = adoptedSettings
			}
			var linkResult nodeInboundSyncResult
			wireChanged := gives || liftChanged || c.Settings != p.wireSettings || adoptedWireConfigChanged(c, snapIb)
			reported, hasRaw := rawSettings[snapIb]
			if !hasRaw {
				reported = snapIb.Settings
			}
			// This panel's version of a client is no push that the node already took.
			if owesConfig = owesConfig || gives; gives {
				p.wireSettings = cmp.Or(listedThere[snapIb], reported)
			}
			var seededFP string
			var wireForMemory *model.Inbound
			rejected, err := withMergeSavepoint(tx, func() error {
				if len(updates) > 0 {
					if err := tx.Model(model.Inbound{}).Where("id = ?", c.Id).Updates(updates).Error; err != nil {
						return err
					}
				}
				if err := s.clientService.syncInboundClients(tx, c.Id, filtered, nil, true, &linkResult); err != nil {
					return err
				}
				if isNew {
					if err := bindAdoptedHosts(tx, filtered, snap.HostRules, hostIds); err != nil {
						return err
					}
				}
				if _, ok := unconfirmed[c.Id]; ok && !dirty && !justPushed {
					if err := confirmRosterRemovalsTx(tx, c.Id, reported); err != nil {
						return err
					}
				}
				if adopt && !dirty && !justPushed && !rejoins && (isNew || c.NodeDeliveredFp == "" || wireChanged) {
					wireIb := adoptedWireInboundForRow(c, snapIb, p.wireSettings, isNew)
					if built, bErr := s.buildInboundAsHeld(tx, wireIb, reported); bErr == nil {
						wireForMemory = built
						fp := runtime.InboundWireFingerprint(built, nodeID)
						if fp != "" && fp != c.NodeDeliveredFp {
							if err := setInboundDeliveredFingerprintTx(tx, c.Id, nodeID, fp); err != nil {
								return err
							}
							seededFP = fp
						}
					}
				}
				if !adopt || dirty || justPushed {
					return nil
				}
				source := runtime.InboundWireFingerprint(adoptedWireInboundForRow(c, snapIb, reported, isNew), nodeID) + verdicts.mark()
				if source == baseSources[c.Id] {
					return nil
				}
				pushed, err := s.buildInboundAsHeld(tx, adoptedWireInboundForRow(c, snapIb, adoptedSettings, isNew), reported)
				if err != nil {
					return err
				}
				return adoptInboundBaseTx(tx, pushed, reported, source, nodeID, verdicts)
			})
			if err != nil {
				return false, err
			}
			if rejected != nil {
				if isNodeSerializationFailure(rejected) {
					return false, rejected
				}
				logger.Warningf("setRemoteTraffic: sync clients for tag %q failed: %v", snapIb.Tag, rejected)
				syncFailedInbounds[c.Id] = struct{}{}
				// The row holds what the node reported: pushing it back gets refused there and keeps the node dirty.
				if isNew {
					adoptedInbounds = append(adoptedInbounds, adoptedWireInboundForRow(c, snapIb, p.wireSettings, true))
				}
				continue
			}
			if seededFP != "" {
				c.NodeDeliveredFp = seededFP
			}
			if len(updates) > 0 {
				structuralChange = true
			}
			for _, id := range linkResult.detached {
				detached[id] = struct{}{}
			}
			storedSettingsChanged = storedSettingsChanged || settingsChanged
			lifecycleLifted = lifecycleLifted || liftChanged && !mayWait || rejoins
			keptOffThere = append(keptOffThere, off...)
			// Stamp the un-lifted wire blob so reconciliation can push lifecycle lifts.
			if adopt && !rejoins && (isNew || wireChanged) {
				if wireForMemory == nil {
					wireForMemory = adoptedWireInboundForRow(c, snapIb, p.wireSettings, isNew)
				}
				adoptedInbounds = append(adoptedInbounds, wireForMemory)
			}
		}

		// A client detached here may have been attached to another inbound by the same snapshot.
		marked, err := markDetachedSyncOrphans(tx, slices.Sorted(maps.Keys(detached)), nodeID, now)
		if err != nil {
			return false, fmt.Errorf("mark node %d sync orphans: %w", nodeID, err)
		}
		structuralChange = structuralChange || marked
	}
	cacheableClaims := len(claims.refused) == 0 && len(claims.storedSubID) == 0
	keepPostAttached := !skipStructure && unfenced && cacheableClaims && trustedMembership && masterRevision != "" && !dirty && !justPushed && !structuralChange && len(degradedInbounds) == 0 && len(adoptedInbounds) == 0 && len(syncFailedInbounds) == 0
	settingsCache.compactForPostCommit(keepPostAttached)

	if err := upsertNodeBaselines(tx, baselineChanges); err != nil {
		return false, err
	}
	// Client reconciliation used the planned traffic values in memory. Lock
	// the existing traffic rows only now, in snapshot order, before commit.
	if err := recordRenewedPeriodsTx(tx, slices.Sorted(maps.Keys(renewals)), renewedExpiries); err != nil {
		return false, err
	}
	if err := applyNodeTrafficWrites(tx, trafficWrites, now); err != nil {
		return false, err
	}
	if err := switches.save(tx); err != nil {
		return false, err
	}
	activated := slices.Sorted(maps.Keys(activatedEmails))
	for _, emails := range chunkStrings(activated, sqlInChunk) {
		if err := liftActivatedClientRecordExpiries(tx.Model(&model.ClientRecord{}).Where("email IN ?", emails)); err != nil {
			return false, err
		}
	}
	activatedInbounds, err := linkedInboundIDs(tx, activated)
	if err != nil {
		return false, err
	}
	lifted, err := liftActivatedInboundExpiries(tx, activatedInbounds)
	if err != nil {
		return false, err
	}
	storedSettingsChanged = storedSettingsChanged || lifted
	carried, err := carryNodeRenewals(tx, renewals, coreChanges)
	if err != nil {
		return false, err
	}
	broughtBack, err := bringBackOnInbounds(tx, nodeID, switches.on, coreChanges)
	if err != nil {
		return false, err
	}
	storedSettingsChanged = storedSettingsChanged || carried || broughtBack
	if err := settleNodePeriods(tx, nodeID, begunThere, pushedThere); err != nil {
		return false, err
	}
	if err := settleScheduledInboundResets(tx, resetThere, resetPushed); err != nil {
		return false, err
	}
	if err := queueEndedPeriodResets(tx, endedPeriods, endedInboundPeriods); err != nil {
		return false, err
	}
	if err := closeNodePeriods(tx, slices.Sorted(maps.Keys(renewals)), nodeID); err != nil {
		return false, err
	}
	if len(cutOffHere) > 0 {
		if err := s.spreadNodeCutOff(tx, nodeID, cutOffHere, now, cutSessions, coreChanges); err != nil {
			return false, err
		}
	}

	var legacyDomains map[string]legacyCounterDomain
	if authority != nil {
		locked := nodeRow
		if !nodeLockedInTx {
			locked, err = loadLockedNodeScope(tx, sampledNode)
			if err != nil {
				return false, err
			}
		}
		if !authority.permitsConfig(locked) {
			return false, ErrStaleNodeAccountingSnapshot
		}
		legacyDomains, err = bindLegacyCounterDomains(tx, nodeID, authority.domains)
		if err != nil {
			return false, err
		}
		if authority.adopt && locked.InboundsAdoptedAt == 0 && !moving && !adoptionWaits {
			if err := tx.Model(&model.Node{}).Where("id = ? AND inbounds_adopted_at = 0", nodeID).
				UpdateColumn("inbounds_adopted_at", time.Now().Unix()).Error; err != nil {
				return false, err
			}
		}
	}
	if !skipStructure && !dirty && !snap.ConfigMark.KeepsInboundPasswords() {
		settled, unfit, err := settleOneNodePasswords(tx, nodeID, nil, nil)
		if err != nil {
			return false, err
		}
		if len(unfit) > 0 {
			logger.Warningf("node %d cannot hold the two passwords of client %.64q and %d more: update it", nodeID, unfit[0].Email, len(unfit)-1)
		}
		owesConfig, storedSettingsChanged = owesConfig || settled, storedSettingsChanged || settled
	}
	// Only now: the check above takes a node marked in the meantime for one whose sample is out of date.
	if owesConfig {
		if err := (&NodeService{}).MarkNodeDirtyTx(tx, nodeID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit().Error; err != nil {
		return false, nodeAccountingCommitError(db.Name(), err)
	}
	committed = true
	verdicts.commit()
	if oversizeTags != nil {
		logOversizeNodeInbounds(nodeID, oversizeTags)
	}
	for _, tag := range conflictingTags {
		key := fmt.Sprintf("%d:%s", nodeID, tag)
		if _, seen := reportedRemoteTagConflict.LoadOrStore(key, struct{}{}); !seen {
			logger.Warningf("setRemoteTraffic: tag %q from node %d collides with an existing inbound even after the n%d- prefix — skipping (rename one side to remove the duplicate)", tag, nodeID, nodeID)
		}
	}
	for before, after := range renamedTags {
		logger.Infof("setRemoteTraffic: node %d renamed inbound %q to %q", nodeID, before, after)
		sweptTags = append(sweptTags, before)
		if routingChanged, err := (&XraySettingService{}).PropagateInboundTagRename(before, after); err != nil {
			logger.Warningf("setRemoteTraffic: follow the rename of %q in the routing rules: %v", before, err)
		} else if routingChanged {
			(&XrayService{}).SetToNeedRestart()
		}
	}
	for _, taken := range []struct {
		emails []string
		state  string
	}{{switches.off, "off"}, {switches.on, "on"}} {
		if len(taken.emails) > 0 {
			logger.Infof("setRemoteTraffic: the admin of node %d switched %d client(s) %s, so they are here too", nodeID, len(taken.emails), taken.state)
		}
	}
	for before, after := range renamedClients {
		logger.Infof("setRemoteTraffic: node %d renamed client %q to %q", nodeID, before, after)
	}
	for _, tag := range resolvedTags {
		reportedRemoteTagConflict.Delete(fmt.Sprintf("%d:%s", nodeID, tag))
	}
	logger.Debugf("node traffic transaction: node_id=%d tx_ms=%d committed=true", nodeID, time.Since(txStarted).Milliseconds())
	if storedSettingsChanged {
		InvalidateSubData()
	}
	if s.applyTrafficMutationBatch(coreChanges) {
		(&XrayService{}).SetToNeedRestart()
	}
	if len(cutOffHere) > 0 {
		queueLocalDepletionRestart(coreChanges)
	}
	if replay != nil {
		replay.renewedEmails = slices.Sorted(maps.Keys(renewals))
	}

	delete(s.snapshotMerges, nodeID)
	// Refused usage-only claims need revalidation on every tick; shared ownership
	// is already part of masterSnapshotRevision and is rechecked before structural writes.
	if unfenced && cacheableClaims && trustedMembership && masterRevision != "" && !dirty && !justPushed && !structuralChange && len(degradedInbounds) == 0 && len(adoptedInbounds) == 0 && len(syncFailedInbounds) == 0 {
		var next *nodeMergeCache
		validationErr := readNodeSnapshot(db, func(read *gorm.DB) error {
			after, _, afterTrusted, err := masterSnapshotRevision(read, nodeID, snap, &nodeRow, selfKey)
			if err != nil || !afterTrusted || after != masterRevision {
				return err
			}
			attached := make(map[int]map[string]struct{}, len(snap.Inbounds))
			if skipStructure {
				attached = cached.attached
			}
			valid := true
			if !skipStructure {
				for _, ib := range snap.Inbounds {
					if ib == nil {
						continue
					}
					if tagToCentral[ib.Tag] == nil {
						valid = false
						break
					}
					members, known := snapshotAttachedEmailsCached(ib.Settings, &settingsCache)
					if !known {
						valid = false
						break
					}
					attached[ib.Id] = members
				}
			}
			if valid && !skipStructure {
				valid = snapshotMembershipMatches(read, nodeID, snap, tagToCentral, attached)
			}
			ids, mapped := snapshotInboundMapping(snap, tagToCentral)
			if valid && mapped {
				next = &nodeMergeCache{db: db, revision: masterRevision, lifecycleRevision: lifecycleRevision, central: append([]model.Inbound(nil), central...), attached: attached, inboundIDs: ids}
			}
			return nil
		})
		if validationErr == nil && next != nil {
			if s.snapshotMerges == nil {
				s.snapshotMerges = make(map[int]*nodeMergeCache)
			}
			s.snapshotMerges[nodeID] = next
		}
	}

	if len(degradedInbounds) > 0 {
		if mgr := runtime.GetManager(); mgr != nil {
			if rt, rtErr := mgr.RuntimeFor(&nodeID); rtErr == nil {
				if rem, ok := rt.(*runtime.Remote); ok {
					for _, tag := range degradedInbounds {
						rem.ForgetPushedInbound(tag)
					}
				}
			}
		}
		if err := (&NodeService{}).MarkNodeDirty(nodeID); err != nil {
			logger.Warningf("setRemoteTraffic: mark node %d dirty after an empty snapshot failed: %v", nodeID, err)
		}
	}

	if len(keptOffThere) > 0 && !dirty {
		if authority == nil || authority.fence.lifts.due(keptOffThere, observedAt) {
			lifecycleLifted = true
		} else {
			logger.Debugf("setRemoteTraffic: node %d keeps %d clients off that are allowed here", nodeID, len(keptOffThere))
		}
	}
	if lifecycleLifted && !dirty {
		var already model.Node
		if err := database.GetDB().Select("config_dirty", "config_dirty_at").Where("id = ?", nodeID).First(&already).Error; err == nil && already.ConfigDirty &&
			already.ConfigDirtyAt != nodeRow.ConfigDirtyAt {
			logger.Debugf("setRemoteTraffic: node %d lifecycle lift; already dirty", nodeID)
		} else {
			logger.Infof("setRemoteTraffic: node %d lifecycle lift; marking dirty for re-push", nodeID)
			if err := (&NodeService{}).MarkNodeDirty(nodeID); err != nil {
				logger.Warningf("setRemoteTraffic: mark node %d dirty after lifecycle lift failed: %v", nodeID, err)
			}
		}
	}

	if authority != nil {
		current, err := loadCurrentNodeScope(ctx, sampledNode)
		if err != nil || authority.phase.pending(current) || current.ConfigDirtyAt != authority.dirtyAt ||
			authority.phase != authority.fence.phase.Load() {
			if poll != nil {
				s.FailNodeOnlinePoll(*poll, "skipped")
			}
			return structuralChange, nil
		}
	}
	if len(adoptedInbounds) > 0 || len(sweptTags) > 0 {
		if mgr := runtime.GetManager(); mgr != nil {
			var rt runtime.Runtime
			var rtErr error
			if authority != nil {
				rt, rtErr = ScheduledRemote(ctx, mgr, sampledNode)
			} else {
				rt, rtErr = mgr.RuntimeFor(&nodeID)
			}
			if rtErr == nil {
				if rem, ok := rt.(*runtime.Remote); ok {
					for _, ib := range adoptedInbounds {
						rem.RecordAdoptedInbound(ib)
					}
					for _, tag := range sweptTags {
						rem.ForgetInbound(tag)
					}
				}
			}
		}
	}

	ownOnlineTotal := reportedOwnOnlineTotal(snap, nodeRow.Guid)
	var missingOnlineReason string

	// The online report outlives this merge, so it is cut first to the node's own clients.
	if len(snap.OnlineTree) > 0 || len(snap.OnlineEmails) > 0 {
		attached, err := nodeAttachedEmailSubset(db, nodeID, snapshotOnlineEmails(snap))
		if err != nil {
			logger.Warningf("setRemoteTraffic: load the clients of node %d failed, dropping its online report: %v", nodeID, err)
			snap.OnlineTree = nil
			snap.OnlineEmails = nil
			missingOnlineReason = "merge"
		} else {
			keepAttachedOnlineEmails(snap, attached)
		}
	}

	publishNodeSnapshotOnline(ctx, poll, snap, nodeRow, tagToCentral, observedAt, ownOnlineTotal, missingOnlineReason)
	if authority != nil {
		authority.metrics = snap
		authority.rememberLegacyCounters(nodeRow, legacyDomains)
	}
	return structuralChange, nil
}

func nodeSnapshotOriginKey(ib *model.Inbound, nodeGuid, selfKey string) string {
	if ib.OriginNodeGuid != "" && ib.OriginNodeGuid != nodeGuid && len(ib.OriginNodeGuid) <= maxPanelGuidLen {
		return ib.OriginNodeGuid
	}
	return selfKey
}

func publishNodeSnapshotOnline(ctx context.Context, poll *xray.NodeOnlinePoll, snap *runtime.TrafficSnapshot, nodeRow model.Node,
	tagToCentral map[string]*model.Inbound, observedAt time.Time, ownOnlineTotal int, missingOnlineReason string,
) {
	nodeID := nodeRow.Id
	selfKey := effectiveNodeKey(&nodeRow)
	guidShared := nodeRow.Guid != "" && selfKey != nodeRow.Guid
	originGuidFor := func(ib *model.Inbound) string { return nodeSnapshotOriginKey(ib, nodeRow.Guid, selfKey) }
	_, ownOnlineReported := snap.OnlineTree[nodeRow.Guid]
	available := ownOnlineReported || len(snap.OnlineTree) == 0 && snap.OnlineEmails != nil
	if missingOnlineReason == "" && (!available || slices.Contains(snap.ActiveInboundTree[nodeRow.Guid], xray.PartialInboundActivityTag)) {
		missingOnlineReason = "unavailable"
	}
	process := onlineState()
	hostedGuids := activeInboundGuidKeys(snap.Inbounds, tagToCentral, originGuidFor)
	tree := snap.OnlineTree
	switch {
	case tree == nil && snap.OnlineEmails != nil:
		// Old-build node (no GUID tree): key its flat online list under its
		// own effective identity so attribution still works for that branch.
		tree = map[string][]string{selfKey: snap.OnlineEmails}
	case guidShared && len(tree) > 0:
		// A cloned node reports its own clients under the shared panelGuid: only that entry moves to the
		// node-unique key, as descendants keep GUIDs of their own.
		if _, ok := tree[nodeRow.Guid]; ok {
			tree = remapGuidTreeKey(tree, nodeRow.Guid, selfKey)
		}
	}
	tree = filterGuidTreeKeys(tree, hostedGuids)

	activeTree := normalizeActiveInboundTreeTags(snap.ActiveInboundTree, tagToCentral)
	if guidShared && len(activeTree) > 0 {
		if _, ok := activeTree[nodeRow.Guid]; ok {
			activeTree = remapGuidTreeKey(activeTree, nodeRow.Guid, selfKey)
		}
	}
	if len(activeTree) > 0 {
		activeTree = filterGuidTreeKeys(activeTree, hostedGuids)
	}
	if _, hosted := hostedGuids[selfKey]; hosted && snap.LegacyInboundActivity {
		if activeTree == nil {
			activeTree = make(map[string][]string)
		}
		activeTree[selfKey] = nil
	}
	switch {
	case poll == nil:
		process.SetNodeOnlineTree(nodeID, tree)
		process.SetNodeOnlineTotal(nodeID, ownOnlineTotal)
		process.SetNodeActiveInboundTree(nodeID, activeTree)
	case ctx.Err() != nil:
		poll.Fail(process, "canceled")
	default:
		poll.Publish(process, tree, activeTree, selfKey, ownOnlineTotal, observedAt, missingOnlineReason)
	}
}

func (*InboundService) BeginNodeOnlinePoll(nodeID int) xray.NodeOnlinePoll {
	return onlineState().BeginNodeOnlinePoll(nodeID)
}

func (*InboundService) FailNodeOnlinePoll(poll xray.NodeOnlinePoll, reason string) {
	poll.Fail(onlineState(), reason)
}

// GetKernelOnlineClients returns independently fresh kernel-mode AmneziaWG online emails.
func (s *InboundService) GetKernelOnlineClients() []string {
	return amneziawgkern.GetCollector().OnlineEmails(time.Now())
}

func (s *InboundService) GetOnlineClients() []string {
	now := time.Now()
	// Kernel-mode AmneziaWG peers are invisible to Xray's online-users set;
	// their handshakes are the equivalent signal, unioned in once here.
	kernelOnline := amneziawgkern.GetCollector().OnlineEmails(now)
	openvpnOnline, _, err := virtualtunnel.OpenVPNOnline()
	if err != nil {
		logger.Warning("OpenVPN online clients:", err)
	}

	xrayOnline := onlineState().GetOnlineClientsAt(now, onlineGracePeriodMs)
	seen := make(map[string]struct{}, len(xrayOnline)+len(kernelOnline)+len(openvpnOnline))
	out := make([]string, 0, len(xrayOnline)+len(kernelOnline)+len(openvpnOnline))
	for _, email := range append(append(append([]string{}, xrayOnline...), kernelOnline...), openvpnOnline...) {
		if _, dup := seen[email]; dup {
			continue
		}
		seen[email] = struct{}{}
		out = append(out, email)
	}
	return out
}

// GetOnlineClientsByGuid returns online emails keyed by the panelGuid of the
// node that physically hosts each set: this panel's own clients under its own
// GUID, plus every node in the tree under its GUID (#4983). Replaces the old
// node-id keying so a client three hops down is attributed to its real node,
// not the intermediate one it was synced through.
func (s *InboundService) GetOnlineClientsByGuid() map[string][]string {
	process := onlineState()
	out := process.GetMergedNodeTrees()
	if local, _ := process.LocalOnlineSnapshot(time.Now().UnixMilli(), onlineGracePeriodMs); local != nil {
		if guid := s.panelGuid(); guid != "" {
			out[guid] = mergeEmails(out[guid], local)
		}
	}
	if openvpnOnline, _, err := virtualtunnel.OpenVPNOnline(); err == nil && len(openvpnOnline) > 0 {
		if guid := s.panelGuid(); guid != "" {
			out[guid] = mergeEmails(out[guid], openvpnOnline)
		}
	}
	return out
}

// GetActiveInboundsByGuid returns the inbound tags that carried traffic within
// the grace window, keyed by the panelGuid of the node that physically hosts
// each inbound. An absent GUID means the node did not supply usable activity
// data; an empty slice means idle and nil denotes a confirmed legacy node.
// The reserved NUL tag marks a partial report: unlisted inbounds remain unknown.
func (s *InboundService) GetActiveInboundsByGuid() map[string][]string {
	process := onlineState()
	out := process.GetMergedActiveInboundTrees()
	if _, active := process.LocalOnlineSnapshot(time.Now().UnixMilli(), onlineGracePeriodMs); active != nil {
		if guid := s.panelGuid(); guid != "" {
			out[guid] = mergeEmails(out[guid], active)
		}
	}
	if _, tags, err := virtualtunnel.OpenVPNOnline(); err == nil && len(tags) > 0 {
		if guid := s.panelGuid(); guid != "" {
			out[guid] = mergeEmails(out[guid], tags)
		}
	}
	return out
}

func (s *InboundService) SetNodeOnlineTree(nodeID int, tree map[string][]string) {
	onlineState().SetNodeOnlineTree(nodeID, tree)
}

// GetNodeOnlineTotals returns, per direct node id, how many clients that node reported
// online on its own core, including those on inbounds this panel does not sync.
func (s *InboundService) GetNodeOnlineTotals() map[int]int {
	return onlineState().GetNodeOnlineTotals()
}

func (s *InboundService) ClearNodeOnlineClients(nodeID int) {
	onlineState().ClearNodeOnlineClients(nodeID)
}

// RetainSyncedNodeOnlineClients keeps online clients only for nodes the traffic
// sync still fetches; a node missing from nodes was deleted.
func (s *InboundService) RetainSyncedNodeOnlineClients(nodes []*model.Node) {
	synced := make(map[int]bool, len(nodes))
	for _, n := range nodes {
		synced[n.Id] = n.Enable && n.Status == "online"
	}
	onlineState().RetainNodeOnlineClients(func(nodeID int) bool { return synced[nodeID] })
}

// panelGuid returns this panel's stable self-identifier, used to key the local
// panel's own clients in the per-node online maps (#4983).
func (s *InboundService) panelGuid() string {
	guid, _ := (&SettingService{}).GetPanelGuid()
	return guid
}

// synthNodeGuid is the stable per-node fallback identity for a directly-attached
// node whose panel hasn't reported a panelGuid yet (old build). Node ids are
// master-local, so this only composes for direct nodes — exactly the pre-#4983
// flat-topology case where an old-build node appears.
func synthNodeGuid(nodeID int) string {
	return model.SyntheticNodeGuid(nodeID)
}

// mergeEmails returns the deduped union of two email slices.
func mergeEmails(a, b []string) []string {
	if len(a) == 0 {
		return b
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, e := range a {
		if _, ok := seen[e]; !ok {
			seen[e] = struct{}{}
			out = append(out, e)
		}
	}
	for _, e := range b {
		if _, ok := seen[e]; !ok {
			seen[e] = struct{}{}
			out = append(out, e)
		}
	}
	return out
}

func remapGuidTreeKey(tree map[string][]string, from, to string) map[string][]string {
	if from == "" || to == "" || from == to {
		return tree
	}
	remapped := make(map[string][]string, len(tree))
	for guid, values := range tree {
		if guid == from {
			guid = to
		}
		if prior, exists := remapped[guid]; !exists || values != nil {
			remapped[guid] = mergeEmails(prior, values)
		}
	}
	return remapped
}

// reportedOwnOnlineTotal counts the clients a node reports online on its own core, synced
// here or not. An old build's flat list is all it sends, so its sub-nodes' clients count too.
func reportedOwnOnlineTotal(snap *runtime.TrafficSnapshot, nodeGuid string) int {
	emails := snap.OnlineEmails
	if len(snap.OnlineTree) > 0 {
		emails = snap.OnlineTree[nodeGuid]
	}
	distinct := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		distinct[email] = struct{}{}
	}
	return len(distinct)
}

func snapshotOnlineEmails(snap *runtime.TrafficSnapshot) []string {
	var emails []string
	emails = append(emails, snap.OnlineEmails...)
	for _, list := range snap.OnlineTree {
		emails = append(emails, list...)
	}
	return emails
}

// keepAttachedOnlineEmails cuts a node's online report to the clients linked to its inbounds,
// once each per GUID, into fresh slices so the reported ones are not pinned.
func keepAttachedOnlineEmails(snap *runtime.TrafficSnapshot, attached map[string]struct{}) {
	keep := func(emails []string) []string {
		var kept []string
		seen := make(map[string]struct{})
		for _, email := range emails {
			if _, ok := attached[email]; !ok {
				continue
			}
			if _, dup := seen[email]; dup {
				continue
			}
			seen[email] = struct{}{}
			kept = append(kept, email)
		}
		return kept
	}
	if snap.OnlineEmails != nil {
		snap.OnlineEmails = keep(snap.OnlineEmails)
		if snap.OnlineEmails == nil {
			snap.OnlineEmails = []string{}
		}
	}
	if snap.OnlineTree == nil {
		return
	}
	tree := make(map[string][]string, len(snap.OnlineTree))
	for guid, emails := range snap.OnlineTree {
		if emails == nil {
			continue
		}
		kept := keep(emails)
		if kept == nil {
			kept = []string{}
		}
		tree[guid] = kept
	}
	snap.OnlineTree = tree
}

func normalizeActiveInboundTreeTags(tree map[string][]string, tagToCentral map[string]*model.Inbound) map[string][]string {
	if len(tree) == 0 {
		return nil
	}
	out := make(map[string][]string, len(tree))
	for guid, tags := range tree {
		if guid == "" {
			continue
		}
		if tags == nil {
			out[guid] = nil
			continue
		}
		out[guid] = []string{}
		seen := make(map[string]struct{}, len(tags))
		for _, tag := range tags {
			if tag == "" {
				continue
			}
			if central, ok := tagToCentral[tag]; tag != xray.PartialInboundActivityTag && ok && central != nil && central.Tag != "" {
				tag = central.Tag
			}
			if _, dup := seen[tag]; dup {
				continue
			}
			seen[tag] = struct{}{}
			out[guid] = append(out[guid], tag)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func activeInboundGuidKeys(inbounds []*model.Inbound, tagToCentral map[string]*model.Inbound, originGuidFor func(*model.Inbound) string) map[string]struct{} {
	allowed := make(map[string]struct{})
	for _, ib := range inbounds {
		if ib == nil {
			continue
		}
		if _, ok := tagToCentral[ib.Tag]; !ok {
			continue
		}
		if guid := originGuidFor(ib); guid != "" {
			allowed[guid] = struct{}{}
		}
	}
	return allowed
}

func filterGuidTreeKeys(tree map[string][]string, allowed map[string]struct{}) map[string][]string {
	if len(tree) == 0 || len(allowed) == 0 {
		return nil
	}
	out := make(map[string][]string, len(tree))
	for guid, values := range tree {
		if _, ok := allowed[guid]; !ok {
			continue
		}
		out[guid] = values
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *InboundService) GetClientsLastOnline() (map[string]int64, error) {
	return clientsLastOnline(database.GetDB())
}

func clientsLastOnline(db *gorm.DB) (map[string]int64, error) {
	var rows []xray.ClientTraffic
	err := db.Model(&xray.ClientTraffic{}).Select("email, last_online").Find(&rows).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	result := make(map[string]int64, len(rows))
	for _, r := range rows {
		result[r.Email] = r.LastOnline
	}
	return result, nil
}

// HasFreshXrayOnlineSample reports freshness independently of sidecar observations.
func (*InboundService) HasFreshXrayOnlineSample() bool {
	return onlineState().HasFreshXrayOnlineSample(time.Now().UnixMilli(), onlineGracePeriodMs)
}

// RefreshLocalOnlineClients adds sidecar activity or prunes the local window
// without treating it as a successful Xray poll. Pass nil slices to only prune.
func (s *InboundService) RefreshLocalOnlineClients(activeEmails, activeInboundTags []string) {
	onlineState().RefreshLocalOnline(activeEmails, activeInboundTags, time.Now().UnixMilli(), onlineGracePeriodMs)
}

// PublishXrayOnlineSample records timestamped Xray observations on the current running core.
func (s *InboundService) PublishXrayOnlineSample(process *xray.Process, sample xray.XrayOnlineSample, now int64) {
	if process != nil && process == currentXrayProcess() && process.IsRunning() {
		process.RecordXrayOnlineObservations(sample, now, onlineGracePeriodMs)
	}
}

func (s *InboundService) FilterAndSortClientEmails(emails []string) ([]string, []string, error) {
	db := database.GetDB()

	// Step 1: Get ClientTraffic records for emails in the input list.
	// Chunked to stay under SQLite's bind-variable limit on huge inputs.
	uniqEmails := uniqueNonEmptyStrings(emails)
	clients := make([]xray.ClientTraffic, 0, len(uniqEmails))
	for _, batch := range chunkStrings(uniqEmails, sqliteMaxVars) {
		var page []xray.ClientTraffic
		if err := db.Where("email IN ?", batch).Find(&page).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, err
		}
		clients = append(clients, page...)
	}

	// Step 2: Sort clients by (Up + Down) descending
	sort.Slice(clients, func(i, j int) bool {
		return (clients[i].Up + clients[i].Down) > (clients[j].Up + clients[j].Down)
	})

	// Step 3: Extract sorted valid emails and track found ones
	validEmails := make([]string, 0, len(clients))
	found := make(map[string]bool)
	for _, client := range clients {
		validEmails = append(validEmails, client.Email)
		found[client.Email] = true
	}

	// Step 4: Identify emails that were not found in the database
	extraEmails := make([]string, 0)
	for _, email := range emails {
		if !found[email] {
			extraEmails = append(extraEmails, email)
		}
	}

	return validEmails, extraEmails, nil
}
