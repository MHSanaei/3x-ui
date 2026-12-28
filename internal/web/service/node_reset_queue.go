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

// scheduledResetWindow is how long after a scheduled reset its delivery is still that reset; a later one
// waits for the merge, as the node has made it by itself unless it was down.
const scheduledResetWindow = 10 * time.Second

// ranScheduleWith reports an inbound whose node was running its own reset schedule when this panel queued
// the same one, in ns: proof of that reset once the node counts more than it did before.
func ranScheduleWith(reported *model.Inbound, queuedAt int64) bool {
	return time.UnixMilli(reported.LastTrafficResetTime).Sub(time.Unix(0, queuedAt)).Abs() <= heartbeatClockSlack
}

// clientsResetOnSchedule lists the clients owed a scheduled reset that the node made with this panel: with
// their inbound, or on a cycle of their own.
func clientsResetOnSchedule(db *gorm.DB, owed map[string]model.NodePendingReset, reported []*model.Inbound) (map[string]struct{}, error) {
	var emails []string
	for email, row := range owed {
		if row.OnSchedule {
			emails = append(emails, email)
		}
	}
	ownCycle := make(map[string]struct{})
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var found []string
		if err := db.Model(&model.ClientRecord{}).
			Where("email IN ? AND traffic_reset NOT IN ?", batch, []string{"", "never"}).Pluck("email", &found).Error; err != nil {
			return nil, err
		}
		for _, email := range found {
			ownCycle[email] = struct{}{}
		}
	}
	reset := make(map[string]struct{}, len(emails))
	for _, ib := range reported {
		if ib == nil || len(emails) == 0 {
			continue
		}
		withInbound := ib.HasTrafficResetSchedule() && !ib.PreservesClientTraffic()
		for i := range ib.ClientStats {
			email := ib.ClientStats[i].Email
			_, own := ownCycle[email]
			if row := owed[email]; row.OnSchedule && (withInbound || own) && ranScheduleWith(ib, row.QueuedAt) {
				reset[email] = struct{}{}
			}
		}
	}
	return reset, nil
}

// queueNodeResets records a reset for every node hosting one of emails (all node-hosted clients when
// emails is nil) and returns the nodes involved. It runs before the reset drops the node baselines.
func queueNodeResets(tx *gorm.DB, emails []string, onSchedule bool) ([]int, error) {
	return queueNodeResetsOn(tx, emails, 0, model.NodePendingReset{OnSchedule: onSchedule})
}

// closeNodePeriods has the nodes hosting a renewed client drop the counters of the period that just ended,
// unless they renew it themselves. renewedOn is the node that began the new one, 0 for this panel.
func closeNodePeriods(tx *gorm.DB, emails []string, renewedOn int) error {
	if len(emails) == 0 {
		return nil
	}
	_, err := queueNodeResetsOn(tx, emails, renewedOn, model.NodePendingReset{AfterRenewal: true})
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
	base := func() *gorm.DB {
		return tx.Table("clients").
			Select("DISTINCT inbounds.node_id AS node_id, clients.email AS email, nct.id IS NOT NULL AS node_seen, "+
				"COALESCE(nct.up, 0) AS node_up, COALESCE(nct.down, 0) AS node_down, COALESCE(nct.reset_count, 0) AS node_reset_count").
			Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Joins("LEFT JOIN node_client_traffics nct ON nct.node_id = inbounds.node_id AND nct.email = clients.email").
			Where("inbounds.node_id IS NOT NULL AND inbounds.node_id <> ?", except)
	}
	var rows []model.NodePendingReset
	if emails == nil {
		if err := base().Scan(&rows).Error; err != nil {
			return nil, err
		}
	} else {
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
	now := time.Now().UnixNano()
	nodes := make(map[int]struct{})
	for i := range rows {
		rows[i].QueuedAt, rows[i].AfterRenewal, rows[i].OnSchedule = now, kind.AfterRenewal, kind.OnSchedule
		nodes[rows[i].NodeId] = struct{}{}
	}
	updates := clause.AssignmentColumns([]string{"queued_at", "after_renewal", "on_schedule"})
	// An earlier reset of the same outage has dropped the baseline: what it kept is still the last count.
	for _, column := range []string{"node_up", "node_down", "node_reset_count", "node_seen"} {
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
	fresh := time.Now().Add(-scheduledResetWindow).UnixNano()
	if err := db.Where("node_id = ? AND after_renewal = ? AND (on_schedule = ? OR node_seen = ? OR queued_at > ?)", nodeID, false, false, false, fresh).Order("queued_at, id").Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) > 0 {
		var err error
		if rows, err = dropUnhostedNodeResets(db, nodeID, rows); err != nil {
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
		return settleWith(func(db *gorm.DB) error { return settleNodeResets(db, rows) })
	}
	failed := deliverNodeInboundResets(ctx, rt, inboundRows, settleWith)
	if failed != nil && ctx.Err() != nil {
		return failed
	}
	bulk, canBulk := rt.(nodeBulkResetter)
	for start := 0; start < len(rows); start += sqlInChunk {
		batch := rows[start:min(start+sqlInChunk, len(rows))]
		emails := make([]string, len(batch))
		for i := range batch {
			emails[i] = batch[i].Email
		}
		if canBulk && len(batch) > nodeBulkPushThreshold {
			if err := bulk.ResetClientTraffics(ctx, emails); err != nil {
				return err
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
				// To the back of the queue, so it cannot spend the next attempt's budget first. The stamp of
				// a scheduled one says when its window ends.
				db.Model(&model.NodePendingReset{}).Where("id = ? AND queued_at = ? AND on_schedule = ?", batch[i].Id, batch[i].QueuedAt, false).
					Update("queued_at", time.Now().UnixNano())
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

// dropUnhostedNodeResets forgets resets of clients the node no longer hosts, deleted or moved since:
// it would refuse them on every sync.
func dropUnhostedNodeResets(db *gorm.DB, nodeID int, rows []model.NodePendingReset) ([]model.NodePendingReset, error) {
	hosted := make(map[string]struct{}, len(rows))
	emails := make([]string, len(rows))
	for i := range rows {
		emails[i] = rows[i].Email
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var found []string
		if err := db.Table("client_inbounds ci").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").
			Where("i.node_id = ? AND c.email IN ?", nodeID, batch).
			Distinct().Pluck("c.email", &found).Error; err != nil {
			return nil, err
		}
		for _, email := range found {
			hosted[email] = struct{}{}
		}
	}
	var owed, gone []model.NodePendingReset
	for _, row := range rows {
		if _, ok := hosted[row.Email]; ok {
			owed = append(owed, row)
		} else {
			gone = append(gone, row)
		}
	}
	for start := 0; start < len(gone); start += sqlInChunk {
		if err := settleNodeResets(db, gone[start:min(start+sqlInChunk, len(gone))]); err != nil {
			return nil, err
		}
	}
	return owed, nil
}

// settleNodeResets drops a bounded batch of delivered rows with one conditional
// delete. A reset re-queued during delivery has a new queued_at and stays queued.
func settleNodeResets(db *gorm.DB, rows []model.NodePendingReset) error {
	matches := make([]clause.Expression, 0, len(rows))
	for _, row := range rows {
		matches = append(matches, clause.And(
			clause.Eq{Column: "id", Value: row.Id},
			clause.Eq{Column: "queued_at", Value: row.QueuedAt},
		))
	}
	return db.Where(clause.Or(matches...)).Delete(&model.NodePendingReset{}).Error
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
