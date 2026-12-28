package service

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// nodeBulkResetter is a node runtime that can zero many clients in one call.
type nodeBulkResetter interface {
	ResetClientTraffics(ctx context.Context, emails []string) error
}

// ScheduledResetWindow is how long after a scheduled reset its delivery is still that reset; a later one
// waits for the merge, as the node has made it by itself unless it was down.
const ScheduledResetWindow = 10 * time.Second

// ResetReason tells the nodes' queue whether a node makes the reset by itself too.
type ResetReason int

const (
	ResetByHand ResetReason = iota
	ResetOnSchedule
	// ResetMissed makes up for one on schedule: sent now, it would wipe what a node that made it counted since.
	ResetMissed
)

func (r ResetReason) queuedAt(now time.Time) int64 {
	if r == ResetMissed {
		now = now.Add(-ScheduledResetWindow)
	}
	return now.UnixNano()
}

// queueNodeResets records a reset for every node that counts one of emails (every client when nil), and
// returns the nodes involved. It runs before the reset drops the node baselines.
func queueNodeResets(tx *gorm.DB, emails []string, reason ResetReason) ([]int, error) {
	return queueNodeResetsOn(tx, emails, 0, model.NodePendingReset{QueuedAt: reason.queuedAt(time.Now()), OnSchedule: reason != ResetByHand})
}

// closeNodePeriods has the nodes hosting a renewed client drop the counters of the period that just ended,
// unless they renew it themselves. renewedOn is the node that began the new one, 0 for this panel.
func closeNodePeriods(tx *gorm.DB, emails []string, renewedOn int) error {
	if len(emails) == 0 {
		return nil
	}
	_, err := queueNodeResetsOn(tx, emails, renewedOn, model.NodePendingReset{QueuedAt: time.Now().UnixNano(), AfterRenewal: true})
	return err
}

// settleNodePeriods records what a snapshot showed about resets the node may have made by itself: begun
// clients owe nothing any more, pushed ones still run on the old counters and need the reset sent.
func settleNodePeriods(tx *gorm.DB, nodeID int, begun, pushed []string) error {
	open := func(batch []string) *gorm.DB {
		return tx.Model(&model.NodePendingReset{}).
			Where("node_id = ? AND (after_renewal = ? OR on_schedule = ?) AND email IN ?", nodeID, true, true, batch)
	}
	for _, batch := range chunkStrings(begun, sqlInChunk) {
		if err := open(batch).Delete(&model.NodePendingReset{}).Error; err != nil {
			return err
		}
	}
	for _, batch := range chunkStrings(pushed, sqlInChunk) {
		if err := open(batch).Updates(map[string]any{"after_renewal": false, "on_schedule": false}).Error; err != nil {
			return err
		}
	}
	return nil
}

func queueNodeResetsOn(tx *gorm.DB, emails []string, except int, kind model.NodePendingReset) ([]int, error) {
	counters := func(nodeID string) string {
		return "DISTINCT " + nodeID + " AS node_id, clients.email AS email, nct.id IS NOT NULL AS node_seen, " +
			"COALESCE(nct.up, 0) AS node_up, COALESCE(nct.down, 0) AS node_down, COALESCE(nct.reset_count, 0) AS node_reset_count, " +
			"COALESCE(nct.counter_epoch, 0) AS node_counter_epoch"
	}
	hosted := func() *gorm.DB {
		return tx.Table("clients").Select(counters("inbounds.node_id")).
			Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Joins("LEFT JOIN node_client_traffics nct ON nct.node_id = inbounds.node_id AND nct.email = clients.email").
			Where("inbounds.node_id IS NOT NULL AND inbounds.node_id <> ?", except)
	}
	// A node a client was taken off still has its counters, and goes on with them if the client comes back.
	left := func() *gorm.DB {
		return tx.Table("clients").Select(counters("nct.node_id")).
			Joins("JOIN node_client_traffics nct ON nct.email = clients.email").
			Where("nct.node_id <> ?", except).
			Where("NOT EXISTS (SELECT 1 FROM client_inbounds JOIN inbounds ON inbounds.id = client_inbounds.inbound_id " +
				"WHERE client_inbounds.client_id = clients.id AND inbounds.node_id = nct.node_id)")
	}
	var rows []model.NodePendingReset
	for _, base := range []func() *gorm.DB{hosted, left} {
		if emails == nil {
			var page []model.NodePendingReset
			if err := base().Scan(&page).Error; err != nil {
				return nil, err
			}
			rows = append(rows, page...)
			continue
		}
		for _, batch := range chunkStrings(uniqueNonEmptyStrings(emails), sqlInChunk) {
			var page []model.NodePendingReset
			if err := base().Where("clients.email IN ?", batch).Scan(&page).Error; err != nil {
				return nil, err
			}
			rows = append(rows, page...)
		}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	nodes := make(map[int]struct{})
	for i := range rows {
		rows[i].QueuedAt, rows[i].AfterRenewal, rows[i].OnSchedule = kind.QueuedAt, kind.AfterRenewal, kind.OnSchedule
		nodes[rows[i].NodeId] = struct{}{}
	}
	updates := clause.AssignmentColumns([]string{"queued_at", "after_renewal", "on_schedule"})
	// An earlier reset of the same outage has dropped the baseline: what it kept is still the last count.
	for _, column := range []string{"node_up", "node_down", "node_reset_count", "node_counter_epoch", "node_seen"} {
		kept := fmt.Sprintf("CASE WHEN excluded.node_seen THEN excluded.%[1]s ELSE node_pending_resets.%[1]s END", column)
		updates = append(updates, clause.Assignment{Column: clause.Column{Name: column}, Value: gorm.Expr(kept)})
	}
	if err := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "node_id"}, {Name: "email"}},
		DoUpdates: updates,
	}).CreateInBatches(rows, 200).Error; err != nil {
		return nil, err
	}
	ids := make([]int, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	return ids, nil
}

// countsEndedPeriod reports counters from before a reset the node had made already: it runs a backup, and by
// them it would end the period that runs now.
func countsEndedPeriod(lastEpoch, epoch int64) bool {
	return epoch > 0 && epoch < lastEpoch
}

// endedPeriodReset is the reset that is owed again by a node whose counters of a client are of an ended period.
func endedPeriodReset(nodeID int, email string, counter nodeTrafficCounter, resetCount int, epoch int64) model.NodePendingReset {
	return model.NodePendingReset{
		NodeId: nodeID, Email: email, QueuedAt: time.Now().UnixNano(), NodeSeen: true,
		NodeUp: counter.Up, NodeDown: counter.Down, NodeResetCount: resetCount, NodeCounterEpoch: epoch,
	}
}

// queueEndedPeriodResets leaves a reset that waits already as it is.
func queueEndedPeriodResets(tx *gorm.DB, clients []model.NodePendingReset, inbounds []model.NodePendingInboundReset) error {
	if len(clients) > 0 {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(clients, 200).Error; err != nil {
			return err
		}
	}
	if len(inbounds) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(inbounds, 200).Error
}

// pendingNodeResets lists the resets a node still owes, by client.
func pendingNodeResets(tx *gorm.DB, nodeID int) (map[string]model.NodePendingReset, error) {
	var rows []model.NodePendingReset
	if err := tx.Where("node_id = ?", nodeID).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]model.NodePendingReset, len(rows))
	for _, row := range rows {
		out[row.Email] = row
	}
	return out, nil
}

var nodeResetDeliveryLocks sync.Map

type nodeResetDelivery struct {
	gate  chan struct{}
	epoch atomic.Uint64
}

func resetDeliveryFor(nodeID int) *nodeResetDelivery {
	if lock, ok := nodeResetDeliveryLocks.Load(nodeID); ok {
		return lock.(*nodeResetDelivery)
	}
	lock, _ := nodeResetDeliveryLocks.LoadOrStore(nodeID, &nodeResetDelivery{gate: make(chan struct{}, 1)})
	return lock.(*nodeResetDelivery)
}

// DeliverNodeResets sends the node every reset it has not confirmed. A row is
// dropped only after the node accepted it and only if nothing re-queued it since.
func (s *InboundService) DeliverNodeResets(ctx context.Context, nodeID int, rt runtime.Runtime) error {
	end, allowed := BeginDatabaseWork()
	if !allowed {
		return ErrDatabaseRestoring
	}
	defer end()
	delivery := resetDeliveryFor(nodeID)
	select {
	case delivery.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-delivery.gate }()
	db := database.GetDB().WithContext(ctx)
	var rows []model.NodePendingReset
	fresh := time.Now().Add(-ScheduledResetWindow).UnixNano()
	if err := db.Where("node_id = ? AND after_renewal = ? AND (on_schedule = ? OR node_seen = ? OR queued_at > ?)", nodeID, false, false, false, fresh).Order("queued_at, id").Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) > 0 {
		var err error
		if rows, err = deliverableNodeResets(db, nodeID, rows); err != nil {
			return err
		}
	}
	var inboundRows []model.NodePendingInboundReset
	if err := db.Where("node_id = ? AND (on_schedule = ? OR queued_at > ?)", nodeID, false, fresh).Order("queued_at, inbound_id").Find(&inboundRows).Error; err != nil {
		return err
	}
	if len(rows) == 0 && len(inboundRows) == 0 {
		return nil
	}
	delivery.epoch.Add(1)
	defer delivery.epoch.Add(1)
	settleWith := func(drop func(db *gorm.DB) error) error {
		// Once the peer has accepted a reset, give its local CAS a bounded
		// chance to commit even if the request context just expired.
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		return drop(db.WithContext(commitCtx))
	}
	settle := func(rows []model.NodePendingReset) error {
		return settleWith(func(db *gorm.DB) error { return settleNodeResets(db, nodeID, rows) })
	}
	// To the back of the queue, so it cannot spend the next attempt's budget first. A scheduled one
	// the node may have made by itself keeps the stamp, which says when its window ends.
	postpone := func(rows []model.NodePendingReset) {
		if err := settleWith(func(db *gorm.DB) error {
			return matchingNodeResets(db.Model(&model.NodePendingReset{}), rows).
				Where("on_schedule = ? OR node_seen = ?", false, false).
				Update("queued_at", time.Now().UnixNano()).Error
		}); err != nil {
			logger.Warningf("node %d: move a failed reset behind the others: %v", nodeID, err)
		}
	}
	failed := deliverNodeInboundResets(ctx, rt, inboundRows, settleWith)
	if failed != nil && ctx.Err() != nil {
		return failed
	}
	bulk, canBulk := rt.(nodeBulkResetter)
	for _, batch := range resetBatches(rows) {
		ctx := resetContext(ctx, batch[0].OnSchedule)
		emails := make([]string, len(batch))
		for i := range batch {
			emails[i] = batch[i].Email
		}
		if canBulk && len(batch) > nodeBulkPushThreshold {
			if err := bulk.ResetClientTraffics(ctx, emails); err != nil {
				failed = err
				postpone(batch)
				if ctx.Err() != nil {
					return failed
				}
				continue
			}
			if err := settle(batch); err != nil {
				return err
			}
			continue
		}
		// Each reset settles on its own: one the node never accepts must neither hold back
		// the rest nor have them re-sent, which would wipe the usage made in between.
		for i := range batch {
			if err := rt.ResetClientTraffic(ctx, nil, batch[i].Email); err != nil {
				failed = err
				postpone(batch[i : i+1])
				if ctx.Err() != nil {
					return failed
				}
				continue
			}
			if err := settle(batch[i : i+1]); err != nil {
				return err
			}
		}
	}
	return failed
}

// resetContext tells a node that passes the reset on which kind it is.
func resetContext(ctx context.Context, onSchedule bool) context.Context {
	if onSchedule {
		return runtime.WithScheduledReset(ctx)
	}
	return ctx
}

// resetBatches splits the queue, in its order, into calls that each hold resets of one kind.
func resetBatches(rows []model.NodePendingReset) [][]model.NodePendingReset {
	var batches [][]model.NodePendingReset
	for start, end := 0, 1; start < len(rows); end++ {
		if end == len(rows) || end-start == sqlInChunk || rows[end].OnSchedule != rows[start].OnSchedule {
			batches = append(batches, rows[start:end])
			start = end
		}
	}
	return batches
}

// deliverableNodeResets picks the resets of clients the node has now. One it counted for before waits until
// the client is back there; one that was deleted, or that the node never took, it would refuse forever.
func deliverableNodeResets(db *gorm.DB, nodeID int, rows []model.NodePendingReset) ([]model.NodePendingReset, error) {
	// Whether the node took one of the client's inbounds there, by client.
	taken, exists := make(map[string]bool, len(rows)), make(map[string]bool, len(rows))
	emails := make([]string, len(rows))
	for i := range rows {
		emails[i] = rows[i].Email
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var found []struct {
			Email string
			Taken bool
		}
		if err := db.Table("client_inbounds ci").
			Select("DISTINCT c.email, (i.origin_node_guid <> '' OR i.node_delivered_fp <> '') AS taken").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").
			Where("i.node_id = ? AND c.email IN ?", nodeID, batch).Scan(&found).Error; err != nil {
			return nil, err
		}
		var known []string
		if err := db.Model(&model.ClientRecord{}).Where("email IN ?", batch).Pluck("email", &known).Error; err != nil {
			return nil, err
		}
		for _, email := range known {
			exists[email] = true
		}
		for _, client := range found {
			taken[client.Email] = taken[client.Email] || client.Taken
		}
	}
	var owed, gone []model.NodePendingReset
	for _, row := range rows {
		there, attached := taken[row.Email]
		switch {
		case attached && (there || row.NodeSeen):
			owed = append(owed, row)
		case attached || !row.NodeSeen || !exists[row.Email]:
			gone = append(gone, row)
		}
	}
	for start := 0; start < len(gone); start += sqlInChunk {
		if err := matchingNodeResets(db, gone[start:min(start+sqlInChunk, len(gone))]).Delete(&model.NodePendingReset{}).Error; err != nil {
			return nil, err
		}
	}
	return owed, nil
}

// matchingNodeResets picks rows as they were read: one re-queued meanwhile has a new queued_at.
func matchingNodeResets(db *gorm.DB, rows []model.NodePendingReset) *gorm.DB {
	matches := make([]clause.Expression, 0, len(rows))
	for _, row := range rows {
		matches = append(matches, clause.And(
			clause.Eq{Column: "id", Value: row.Id},
			clause.Eq{Column: "queued_at", Value: row.QueuedAt},
		))
	}
	return db.Where(clause.Or(matches...))
}

// settleNodeResets drops a bounded batch of delivered rows. The node counts from zero now, so that is the
// baseline: without one, all it counts until the next sample would be taken for old usage.
func settleNodeResets(db *gorm.DB, nodeID int, rows []model.NodePendingReset) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var settled []model.NodePendingReset
		if err := matchingNodeResets(tx, rows).Find(&settled).Error; err != nil || len(settled) == 0 {
			return err
		}
		if err := matchingNodeResets(tx, settled).Delete(&model.NodePendingReset{}).Error; err != nil {
			return err
		}
		baselines := make([]model.NodeClientTraffic, 0, len(settled))
		for _, row := range settled {
			if row.NodeSeen {
				baselines = append(baselines, model.NodeClientTraffic{NodeId: nodeID, Email: row.Email, ResetCount: row.NodeResetCount})
			}
		}
		if len(baselines) == 0 {
			return nil
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "node_id"}, {Name: "email"}},
			DoUpdates: clause.AssignmentColumns([]string{"up", "down", "dipped_while_frozen", "counter_epoch"}),
		}).CreateInBatches(baselines, sqliteMaxVars/7).Error
	})
}

// deliverNodeResetsNow tries each node once right after a reset commits; what
// fails stays queued for the node sync job.
func (s *InboundService) deliverNodeResetsNow(nodeIDs []int) {
	mgr := runtime.GetManager()
	if mgr == nil || len(nodeIDs) == 0 {
		return
	}
	done := make(chan struct{})
	common.GoRecover("node-reset-delivery", func() {
		defer close(done)
		fanoutInboundResults(nodeIDs, nodeFanoutConcurrency, func(i int) struct{} {
			rt, err := mgr.RuntimeFor(&nodeIDs[i])
			if err != nil {
				return struct{}{}
			}
			ctx, cancel := nodePushContext()
			defer cancel()
			if err := s.DeliverNodeResets(ctx, nodeIDs[i], rt); err != nil {
				logger.Warning("reset delivery to", rt.Name(), "deferred to the next sync:", err)
			}
			return struct{}{}
		})
	})
	// A silent node must not hold the request that queued the reset (a node relaying its
	// master's reset): the master would time out and replay it, wiping usage made since.
	select {
	case <-done:
	case <-time.After(nodeResetInlineWait):
	}
}

const nodeResetInlineWait = time.Second
