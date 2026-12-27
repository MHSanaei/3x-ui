package database

import (
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func rosterEmails(emails []string) []string {
	out := make([]string, 0, len(emails))
	for _, email := range emails {
		if email = strings.TrimSpace(email); email != "" {
			out = append(out, email)
		}
	}
	return uniqueSortedStrings(out)
}

// RecordRosterRemovalsTx notes emails removed from a node inbound. Rows are
// replaced, so a repeated removal outnumbers the mark of a push already in flight.
func RecordRosterRemovalsTx(tx *gorm.DB, inboundID int, emails []string) error {
	emails = rosterEmails(emails)
	if inboundID <= 0 || len(emails) == 0 {
		return nil
	}
	if err := ClearRosterRemovalsTx(tx, inboundID, emails); err != nil {
		return err
	}
	rows := make([]model.NodeRosterRemoval, 0, len(emails))
	for _, email := range emails {
		rows = append(rows, model.NodeRosterRemoval{InboundId: inboundID, Email: email})
	}
	return tx.CreateInBatches(rows, 200).Error
}

// ClearRosterRemovalsTx forgets the removal of emails the inbound wants again.
func ClearRosterRemovalsTx(tx *gorm.DB, inboundID int, emails []string) error {
	for batch := range slices.Chunk(rosterEmails(emails), replicaBatchChunk) {
		if err := tx.Where("inbound_id = ? AND email IN ?", inboundID, batch).
			Delete(&model.NodeRosterRemoval{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// AckRosterRemovalsTx drops the rows a delivered push carried.
func AckRosterRemovalsTx(tx *gorm.DB, inboundID int, mark int64) error {
	if mark <= 0 {
		return nil
	}
	return tx.Where("inbound_id = ? AND id <= ?", inboundID, mark).Delete(&model.NodeRosterRemoval{}).Error
}

// ConfirmRosterRemovalsTx drops the rows whose email the node no longer lists.
func ConfirmRosterRemovalsTx(tx *gorm.DB, inboundID int, listed map[string]struct{}) error {
	var rows []model.NodeRosterRemoval
	if err := tx.Where("inbound_id = ?", inboundID).Find(&rows).Error; err != nil {
		return err
	}
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		if _, ok := listed[row.Email]; !ok {
			ids = append(ids, row.Id)
		}
	}
	for batch := range slices.Chunk(ids, replicaBatchChunk) {
		if err := tx.Where("id IN ?", batch).Delete(&model.NodeRosterRemoval{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// ClearInboundRosterRemovalsTx drops the rows of an inbound that left its node.
func ClearInboundRosterRemovalsTx(tx *gorm.DB, inboundID int) error {
	return tx.Where("inbound_id = ?", inboundID).Delete(&model.NodeRosterRemoval{}).Error
}

// predatesRosterRemovals reports a panel database written before removals were recorded.
func predatesRosterRemovals(tx *gorm.DB) bool {
	return tx.Migrator().HasTable(&model.Node{}) && !tx.Migrator().HasTable(&model.NodeRosterRemoval{})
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

func pruneOrphanedRosterRemovals() error {
	return db.Exec("DELETE FROM node_roster_removals WHERE inbound_id NOT IN (SELECT id FROM inbounds)").Error
}
