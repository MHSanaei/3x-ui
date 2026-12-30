package database

import (
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

// unrecordedNodeWork is what a panel database from before the queues may still owe its nodes. It is read
// before the schema upgrade creates the tables and marked after it.
type unrecordedNodeWork struct {
	rosterRemovals bool
	inboundDeletes bool
}

func readUnrecordedNodeWork(tx *gorm.DB) unrecordedNodeWork {
	migrator := tx.Migrator()
	if !migrator.HasTable(&model.Node{}) {
		return unrecordedNodeWork{}
	}
	return unrecordedNodeWork{
		rosterRemovals: !migrator.HasTable(&model.NodeRosterRemoval{}),
		inboundDeletes: !migrator.HasTable(&model.NodePendingInboundDelete{}),
	}
}

func (w unrecordedNodeWork) mark(tx *gorm.DB) error {
	if w.rosterRemovals {
		if err := markUnrecordedRosterRemovals(tx); err != nil {
			return err
		}
	}
	if w.inboundDeletes {
		return markUnrecordedInboundDeletes(tx)
	}
	return nil
}

// Nodes still owed a push may be owed removals nobody recorded before the table existed.
func markUnrecordedRosterRemovals(tx *gorm.DB) error {
	var ids []int
	if err := tx.Model(&model.Inbound{}).
		Where("node_id IN (?)", tx.Model(&model.Node{}).Select("id").Where("config_dirty = ?", true)).
		Pluck("id", &ids).Error; err != nil || len(ids) == 0 {
		return err
	}
	rows := make([]model.NodeRosterRemoval, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, model.NodeRosterRemoval{InboundId: id})
	}
	return tx.CreateInBatches(rows, 200).Error
}

// The same nodes may still hold inbounds deleted here. A row without a tag asks the next pass to look
// for them; a node whose inbounds were never imported has none.
func markUnrecordedInboundDeletes(tx *gorm.DB) error {
	var ids []int
	if err := tx.Model(&model.Node{}).Where("config_dirty = ? AND inbounds_adopted_at <> 0", true).
		Pluck("id", &ids).Error; err != nil || len(ids) == 0 {
		return err
	}
	rows := make([]model.NodePendingInboundDelete, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, model.NodePendingInboundDelete{NodeId: id})
	}
	return tx.CreateInBatches(rows, 200).Error
}
