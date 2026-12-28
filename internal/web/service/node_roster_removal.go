package service

import (
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

// rosterChange is what one inbound's link reconcile means for its removal rows.
type rosterChange struct {
	inboundID       int
	removed, wanted []int
	removedEmails   []string
}

func recordRosterChanges(tx *gorm.DB, changes []rosterChange) error {
	emailsOf := func(ids []int) ([]string, error) {
		var emails []string
		for _, batch := range chunkInts(uniqueInts(ids), sqlInChunk) {
			var found []string
			if err := tx.Model(&model.ClientRecord{}).Where("id IN ?", batch).Pluck("email", &found).Error; err != nil {
				return nil, err
			}
			emails = append(emails, found...)
		}
		return emails, nil
	}
	for _, change := range changes {
		removed, err := emailsOf(change.removed)
		if err != nil {
			return err
		}
		if err := database.RecordRosterRemovalsTx(tx, change.inboundID, append(removed, change.removedEmails...)); err != nil {
			return err
		}
		wanted, err := emailsOf(change.wanted)
		if err != nil {
			return err
		}
		if err := database.ClearRosterRemovalsTx(tx, change.inboundID, wanted); err != nil {
			return err
		}
	}
	return nil
}

// scopeRosterTx stamps node inbounds with the removals and the base their next full push names.
// tx must be the snapshot the inbounds were read in.
func scopeRosterTx(tx *gorm.DB, inbounds ...*model.Inbound) error {
	ids := make([]int, 0, len(inbounds))
	for _, ib := range inbounds {
		if ib.NodeID != nil {
			ids = append(ids, ib.Id)
		}
	}
	byInbound := make(map[int][]model.NodeRosterRemoval)
	for _, batch := range chunkInts(uniqueInts(ids), sqlInChunk) {
		var rows []model.NodeRosterRemoval
		if err := tx.Where("inbound_id IN ? AND settled_at = 0", batch).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			byInbound[row.InboundId] = append(byInbound[row.InboundId], row)
		}
	}
	for _, ib := range inbounds {
		if ib.NodeID == nil {
			continue
		}
		ib.RosterScoped, ib.RemovedClients, ib.RosterRemovalMark = true, nil, 0
		unrecorded := false
		for _, row := range byInbound[ib.Id] {
			ib.RosterRemovalMark = max(ib.RosterRemovalMark, row.Id)
			if row.Email == "" {
				unrecorded = true
				continue
			}
			ib.RemovedClients = append(ib.RemovedClients, row.Email)
		}
		if unrecorded {
			ib.RosterScoped, ib.RemovedClients = false, nil
		}
	}
	return loadInboundBasesTx(tx, inbounds)
}

func inboundsWithRosterRemovals(tx *gorm.DB, nodeID int) (map[int]struct{}, error) {
	var ids []int
	if err := tx.Model(&model.NodeRosterRemoval{}).Distinct("inbound_id").Where("settled_at = 0").
		Where("inbound_id IN (?)", tx.Model(&model.Inbound{}).Select("id").Where("node_id = ?", nodeID)).
		Pluck("inbound_id", &ids).Error; err != nil {
		return nil, err
	}
	out := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out, nil
}

// confirmRosterRemovalsTx settles the removals a node's own settings show as done.
func confirmRosterRemovalsTx(tx *gorm.DB, inboundID int, reported string) error {
	clients, err := ParseInboundSettingsClients(reported)
	if err != nil {
		return err
	}
	listed := make(map[string]struct{}, len(clients))
	for _, c := range clients {
		if c.Email != "" {
			listed[c.Email] = struct{}{}
		}
	}
	return database.ConfirmRosterRemovalsTx(tx, inboundID, listed)
}
