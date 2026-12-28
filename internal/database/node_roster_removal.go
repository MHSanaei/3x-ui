package database

import (
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// RemovedClient is a client taken off an inbound: its email and its created_at, 0 when that is not known.
type RemovedClient struct {
	Email  string
	MadeAt int64
}

func rosterEmails(emails []string) []string {
	out := make([]string, 0, len(emails))
	for _, email := range emails {
		if email = strings.TrimSpace(email); email != "" {
			out = append(out, email)
		}
	}
	return uniqueSortedStrings(out)
}

// RecordRosterRemovalsTx notes clients removed from a node inbound. Rows are
// replaced, so a repeated removal outnumbers the mark of a push already in flight.
func RecordRosterRemovalsTx(tx *gorm.DB, inboundID int, removed []RemovedClient) error {
	names := make([]string, 0, len(removed))
	madeAt := make(map[string]int64, len(removed))
	for _, client := range removed {
		names = append(names, client.Email)
		email := strings.TrimSpace(client.Email)
		madeAt[email] = max(madeAt[email], client.MadeAt)
	}
	emails := rosterEmails(names)
	if inboundID <= 0 || len(emails) == 0 {
		return nil
	}
	if err := ClearRosterRemovalsTx(tx, inboundID, emails); err != nil {
		return err
	}
	rows := make([]model.NodeRosterRemoval, 0, len(emails))
	now := time.Now().UnixMilli()
	for _, email := range emails {
		rows = append(rows, model.NodeRosterRemoval{InboundId: inboundID, Email: email, ClientMadeAt: madeAt[email], RemovedAt: now})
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

// AckRosterRemovalsTx settles the rows a delivered push carried.
func AckRosterRemovalsTx(tx *gorm.DB, inboundID int, mark int64) error {
	if mark <= 0 {
		return nil
	}
	return settleRosterRemovals(tx, "inbound_id = ? AND id <= ?", inboundID, mark)
}

func settleRosterRemovals(tx *gorm.DB, which string, args ...any) error {
	if err := tx.Where("email = ''").Where(which, args...).Delete(&model.NodeRosterRemoval{}).Error; err != nil {
		return err
	}
	return tx.Model(&model.NodeRosterRemoval{}).Where("settled_at = 0").Where(which, args...).
		UpdateColumn("settled_at", time.Now().UnixMilli()).Error
}

// ReopenRosterRemovalsTx asks again for every removal the node had taken before it went back in time.
func ReopenRosterRemovalsTx(tx *gorm.DB, nodeID int) error {
	return tx.Model(&model.NodeRosterRemoval{}).Where("settled_at > 0").
		Where("inbound_id IN (?)", tx.Model(&model.Inbound{}).Select("id").Where("node_id = ?", nodeID)).
		UpdateColumn("settled_at", 0).Error
}

// ConfirmRosterRemovalsTx settles the rows whose email the node no longer lists.
func ConfirmRosterRemovalsTx(tx *gorm.DB, inboundID int, listed map[string]struct{}) error {
	var rows []model.NodeRosterRemoval
	if err := tx.Where("inbound_id = ? AND settled_at = 0", inboundID).Find(&rows).Error; err != nil {
		return err
	}
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		if _, ok := listed[row.Email]; !ok {
			ids = append(ids, row.Id)
		}
	}
	for batch := range slices.Chunk(ids, replicaBatchChunk) {
		if err := settleRosterRemovals(tx, "id IN ?", batch); err != nil {
			return err
		}
	}
	return nil
}

// ClearInboundNodeStateTx drops what is kept about an inbound's copy on the node it left.
func ClearInboundNodeStateTx(tx *gorm.DB, inboundID int) error {
	if err := tx.Where("inbound_id = ?", inboundID).Delete(&model.NodeInboundBase{}).Error; err != nil {
		return err
	}
	return tx.Where("inbound_id = ?", inboundID).Delete(&model.NodeRosterRemoval{}).Error
}

// nodeRemovalKeptFor is how old a backup may be for a node to be told of the removals it forgot.
const nodeRemovalKeptFor = 180 * 24 * time.Hour

func pruneNodeRemovals() error {
	oldest := time.Now().Add(-nodeRemovalKeptFor).UnixMilli()
	if err := db.Exec("DELETE FROM node_pending_inbound_deletes WHERE settled_at > 0 AND settled_at < ?", oldest).Error; err != nil {
		return err
	}
	if err := db.Exec("DELETE FROM node_inbound_bases WHERE inbound_id NOT IN (SELECT id FROM inbounds)").Error; err != nil {
		return err
	}
	return db.Exec("DELETE FROM node_roster_removals WHERE inbound_id NOT IN (SELECT id FROM inbounds) OR settled_at > 0 AND settled_at < ?",
		oldest).Error
}
