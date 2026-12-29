package service

import (
	"context"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// queueNodeInboundResets records a reset for one node-hosted inbound (all of them for id 0) and
// returns the nodes involved. It runs before the reset, while the inbound holds what the node counted.
func queueNodeInboundResets(tx *gorm.DB, id int, reason ResetReason) ([]int, error) {
	query := tx.Model(&model.Inbound{}).Select("id AS inbound_id, node_id, up AS node_up, down AS node_down").Where("node_id IS NOT NULL")
	if id > 0 {
		query = query.Where("id = ?", id)
	} else {
		query = query.Where("user_id > ?", 0)
	}
	var rows []model.NodePendingInboundReset
	if err := query.Scan(&rows).Error; err != nil || len(rows) == 0 {
		return nil, err
	}
	now := time.Now().UnixNano()
	seen := make(map[int]struct{})
	var nodeIDs []int
	for i := range rows {
		rows[i].QueuedAt, rows[i].OnSchedule, rows[i].Missed = now, reason != ResetByHand, reason == ResetMissed
		if _, dup := seen[rows[i].NodeId]; !dup {
			seen[rows[i].NodeId] = struct{}{}
			nodeIDs = append(nodeIDs, rows[i].NodeId)
		}
	}
	// A row that waits already keeps the node's counters: the panel's are its own since that reset.
	return nodeIDs, tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "inbound_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"node_id", "queued_at", "on_schedule", "missed"}),
	}).CreateInBatches(rows, 200).Error
}

// owedNodeInboundResets lists the inbounds whose counters the node has yet to zero.
func owedNodeInboundResets(db *gorm.DB, nodeID int) (map[int]model.NodePendingInboundReset, error) {
	var rows []model.NodePendingInboundReset
	if err := db.Where("node_id = ?", nodeID).Find(&rows).Error; err != nil {
		return nil, err
	}
	owed := make(map[int]model.NodePendingInboundReset, len(rows))
	for _, row := range rows {
		owed[row.InboundId] = row
	}
	return owed, nil
}

// settleScheduledInboundResets records what a snapshot showed about scheduled resets: begun inbounds were
// reset by the node itself, pushed ones still run on the old counters.
func settleScheduledInboundResets(tx *gorm.DB, begun, pushed []int) error {
	for _, batch := range chunkInts(begun, sqlInChunk) {
		if err := tx.Where("inbound_id IN ? AND on_schedule = ?", batch, true).Delete(&model.NodePendingInboundReset{}).Error; err != nil {
			return err
		}
	}
	for _, batch := range chunkInts(pushed, sqlInChunk) {
		if err := tx.Model(&model.NodePendingInboundReset{}).Where("inbound_id IN ?", batch).Update("on_schedule", false).Error; err != nil {
			return err
		}
	}
	return nil
}

// deliverNodeInboundResets sends the resets one by one, each settled on its own; settle outlives ctx
// because a reset the node took must not be sent again over the usage made since.
func deliverNodeInboundResets(ctx context.Context, rt runtime.Runtime, rows []model.NodePendingInboundReset, settle func(func(db *gorm.DB) error) error) error {
	db := database.GetDB().WithContext(ctx)
	var failed error
	for _, row := range rows {
		var ib model.Inbound
		if err := db.Where("id = ? AND node_id = ?", row.InboundId, row.NodeId).Limit(1).Find(&ib).Error; err != nil {
			return err
		}
		// An inbound the node never took has nothing to zero; one it holds under an older tag waits for the pass.
		if ib.Id != 0 && ib.KnownToNode() {
			if held, err := nodeHoldsTag(db, ib.Id); err != nil {
				return err
			} else if !held {
				continue
			}
			err := rt.ResetInboundTraffic(resetContext(ctx, row.OnSchedule), &ib)
			if runtime.IsInboundNotOnNode(err) {
				// With config still owed the node may be about to get it back; otherwise it has nothing to zero.
				_, _, owesConfig, _, stateErr := (&NodeService{}).NodeSyncStateContext(ctx, row.NodeId)
				if stateErr != nil {
					return stateErr
				}
				if !owesConfig {
					err = nil
				}
			}
			if err != nil {
				failed = err
				// Behind the others, as a client's; a scheduled one keeps the stamp its window ends by.
				if err := settle(func(db *gorm.DB) error {
					return db.Model(&model.NodePendingInboundReset{}).
						Where("inbound_id = ? AND queued_at = ? AND on_schedule = ?", row.InboundId, row.QueuedAt, false).
						Update("queued_at", time.Now().UnixNano()).Error
				}); err != nil {
					return err
				}
				if ctx.Err() != nil {
					return failed
				}
				continue
			}
		}
		if err := settle(func(db *gorm.DB) error {
			return db.Where("inbound_id = ? AND queued_at = ?", row.InboundId, row.QueuedAt).Delete(&model.NodePendingInboundReset{}).Error
		}); err != nil {
			return err
		}
	}
	return failed
}

// countingFrom returns the count from which a sample's is new. began reports counters that started again
// from zero. An epoch that went back is a node restored from a backup, all of whose count was added before.
func countingFrom(last nodeTrafficCounter, lastEpoch int64, sample nodeTrafficCounter, epoch int64) (from nodeTrafficCounter, began bool) {
	switch {
	case lastEpoch <= 0 || epoch <= 0 || epoch == lastEpoch:
		return last, false
	case epoch > lastEpoch:
		return nodeTrafficCounter{}, true
	default:
		return sample, false
	}
}

// endedPeriodInboundReset returns the reset a node owes again for an inbound it counts an ended period of. One
// that is off here stays as it is: a reset would switch it on there.
func endedPeriodInboundReset(c, reported *model.Inbound, nodeID int) (model.NodePendingInboundReset, bool) {
	return model.NodePendingInboundReset{
		InboundId: c.Id, NodeId: nodeID, QueuedAt: time.Now().UnixNano(), NodeUp: reported.Up, NodeDown: reported.Down,
	}, c.Enable && countsEndedPeriod(c.NodeCounterEpoch, reported.CounterEpoch)
}

// offByItsCap reports an inbound of a node that its counters, and nothing else, keep off.
func offByItsCap(reported *model.Inbound, now int64) bool {
	return !reported.Enable && reported.Total > 0 && reported.Up+reported.Down >= reported.Total &&
		(reported.ExpiryTime <= 0 || reported.ExpiryTime > now)
}

// foldNodeInboundCounters returns what a sample changes in the panel's own count of a node inbound, which
// it only adds to: a reset on either side costs nothing then. began reports a copy that started from zero.
func foldNodeInboundCounters(c, reported *model.Inbound, owed *model.NodePendingInboundReset, now int64) (updates map[string]any, began bool) {
	next := *c
	if reported.CounterEpoch != 0 && c.NodeCounterEpoch != 0 {
		from := nodeTrafficCounter{Up: c.NodeCounterUp, Down: c.NodeCounterDown}
		sample := nodeTrafficCounter{Up: reported.Up, Down: reported.Down}
		if c.NodeCounterEpoch == model.NodeCountersUnknown {
			from = sample
		} else {
			from, began = countingFrom(from, c.NodeCounterEpoch, sample, reported.CounterEpoch)
		}
		next.Up = clampTrafficCounter(c.Up + max(sample.Up-from.Up, 0))
		next.Down = clampTrafficCounter(c.Down + max(sample.Down-from.Down, 0))
	} else {
		// Nothing to add to: the node is too old to tell a restart, or this is its first sample.
		began = owed != nil && (reported.Up < owed.NodeUp || reported.Down < owed.NodeDown)
		if owed != nil && (!owed.OnSchedule || !began) {
			return nil, began
		}
		next.Up, next.Down = clampTrafficCounter(reported.Up), clampTrafficCounter(reported.Down)
		if inResetGrace(c.LastTrafficResetTime, now) && uint64(next.Up)+uint64(next.Down) > uint64(c.Up)+uint64(c.Down) {
			return nil, began
		}
	}
	updates = map[string]any{}
	if next.Up != c.Up || next.Down != c.Down {
		updates["up"], updates["down"] = next.Up, next.Down
	}
	if reported.CounterEpoch != c.NodeCounterEpoch || reported.CounterEpoch != 0 && (reported.Up != c.NodeCounterUp || reported.Down != c.NodeCounterDown) {
		updates["node_counter_up"], updates["node_counter_down"] = reported.Up, reported.Down
		updates["node_counter_epoch"] = reported.CounterEpoch
	}
	return updates, began
}

// inResetGrace holds back a snapshot taken before a reset that has just run. A stamp from a node whose
// clock runs ahead must not hold its counters until then.
func inResetGrace(resetAt, now int64) bool {
	return resetAt > now-resetGracePeriodMs && resetAt <= now+resetGracePeriodMs
}
