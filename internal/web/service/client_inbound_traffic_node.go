package service

import (
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func markInboundUsageAwaitingReset(tx *gorm.DB, emails []string) error {
	update := func(ids *gorm.DB) error {
		return tx.Model(&model.ClientInboundTraffic{}).
			Where("source_period > 0 AND EXISTS (SELECT 1 FROM client_inbounds ci JOIN inbounds i ON i.id = ci.inbound_id WHERE i.node_id IS NOT NULL AND ci.inbound_id = client_inbound_traffics.inbound_id AND ci.client_id = client_inbound_traffics.client_id)").
			Where("client_id IN (?)", ids).Update("awaiting_reset", true).Error
	}
	clients := tx.Model(&model.ClientRecord{}).Select("id")
	if emails == nil {
		return update(clients)
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		if err := update(clients.Session(&gorm.Session{}).Where("email IN ?", batch)); err != nil {
			return err
		}
	}
	return nil
}

func mappedNodeUsage(snap *runtime.TrafficSnapshot, central map[string]*model.Inbound) map[inboundUsageKey]runtime.NodeClientInboundTraffic {
	ids := make(map[int]int, len(snap.Inbounds))
	for _, inbound := range snap.Inbounds {
		if inbound != nil && central[inbound.Tag] != nil {
			ids[inbound.Id] = central[inbound.Tag].Id
		}
	}
	byPair := make(map[inboundUsageKey]runtime.NodeClientInboundTraffic, len(snap.ClientInboundTraffic))
	for _, counter := range snap.ClientInboundTraffic {
		if id := ids[counter.InboundID]; id != 0 {
			byPair[inboundUsageKey{id, counter.Email}] = counter
		}
	}
	return byPair
}

func mergeRemoteInboundUsage(
	tx *gorm.DB, nodeID int, now int64, snap *runtime.TrafficSnapshot, central map[string]*model.Inbound,
	owed map[string]struct{}, staleResetEmails, renewed map[string]bool,
) error {
	epoch := snap.InboundTrafficEpoch
	var knownEpoch bool
	if epoch != "" {
		var previous model.NodeInboundUsageSnapshot
		err := tx.Where("node_id = ?", nodeID).Take(&previous).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if snap.FetchedAt > 0 && snap.FetchedAt <= previous.FetchedAt {
			return nil
		}
		knownEpoch = epoch == previous.Epoch
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&model.NodeInboundUsageSnapshot{
			NodeID: nodeID, Epoch: epoch, FetchedAt: snap.FetchedAt,
		}).Error; err != nil {
			return err
		}
	}
	counters := mappedNodeUsage(snap, central)
	if len(counters) == 0 {
		return nil
	}
	var pairs []inboundUsageIdentity
	if err := inboundUsageIdentities(tx).Where("i.node_id = ?", nodeID).Scan(&pairs).Error; err != nil {
		return err
	}
	var saved []model.ClientInboundTraffic
	if err := tx.Where("inbound_id IN (?)", tx.Model(&model.Inbound{}).Select("id").Where("node_id = ?", nodeID)).Find(&saved).Error; err != nil {
		return err
	}
	type pairID struct{ client, inbound int }
	byID := make(map[pairID]model.ClientInboundTraffic, len(saved))
	for _, row := range saved {
		byID[pairID{row.ClientID, row.InboundID}] = row
	}
	updates := make([]model.ClientInboundTraffic, 0, len(pairs))
	for _, pair := range pairs {
		counter, ok := counters[inboundUsageKey{pair.InboundID, pair.Email}]
		if _, pending := owed[pair.Email]; !ok || pending || staleResetEmails[pair.Email] {
			continue
		}
		row := byID[pairID{pair.ClientID, pair.InboundID}]
		row.ClientID, row.InboundID, row.InboundName = pair.ClientID, pair.InboundID, pair.InboundName
		if applyRemoteInboundUsage(&row, counter, now, epoch, knownEpoch, renewed[pair.Email]) {
			updates = append(updates, row)
		}
	}
	if len(updates) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "client_id"}, {Name: "inbound_id"}}, UpdateAll: true,
	}).CreateInBatches(updates, inboundUsageBatchSize).Error
}

func applyRemoteInboundUsage(
	row *model.ClientInboundTraffic, counter runtime.NodeClientInboundTraffic, now int64, epoch string, knownEpoch, renewed bool,
) bool {
	regressed := counter.Period < row.SourcePeriod || counter.LifetimeUp < row.SourceUp || counter.LifetimeDown < row.SourceDown
	newEpoch := epoch != "" && row.SourceEpoch != epoch
	newInbound := row.SourceInboundID > 0 && counter.InboundID > 0 && row.SourceInboundID != counter.InboundID
	newClient := row.SourceClientID > 0 && counter.ClientID > 0 && row.SourceClientID != counter.ClientID
	newSource := newInbound || newClient
	missingSource := (row.SourceInboundID == 0 && counter.InboundID > 0) ||
		(row.SourceClientID == 0 && counter.ClientID > 0)
	if regressed && !newEpoch && !newSource && !missingSource {
		return false
	}
	samePeriodAfterReset := row.AwaitingReset && counter.Period == row.SourcePeriod
	if samePeriodAfterReset && !newEpoch && !newSource && !regressed {
		return false
	}
	var up, down int64
	switch {
	case newSource && !newEpoch:
		// A replacement inbound or client starts an independent counter.
		up, down = counter.Up, counter.Down
	case newSource || regressed || samePeriodAfterReset:
		// After a restore or an unidentified regression, preserve existing usage and establish a baseline.
	case (row.AwaitingReset || renewed) && counter.Period > row.SourcePeriod:
		up, down = counter.Up, counter.Down
	case row.SourcePeriod > 0:
		up, down = counter.LifetimeUp-row.SourceUp, counter.LifetimeDown-row.SourceDown
	case knownEpoch:
		up, down = counter.Up, counter.Down
	}
	row.Up, row.Down = addUsageBytes(row.Up, up), addUsageBytes(row.Down, down)
	row.LifetimeUp, row.LifetimeDown = addUsageBytes(row.LifetimeUp, up), addUsageBytes(row.LifetimeDown, down)
	if row.StartedAt == 0 {
		row.StartedAt = now
	}
	if row.Period == 0 {
		row.Period = now
	}
	row.SourcePeriod, row.SourceUp, row.SourceDown = counter.Period, counter.LifetimeUp, counter.LifetimeDown
	row.SourceInboundID = counter.InboundID
	if counter.ClientID > 0 || newEpoch || newInbound {
		row.SourceClientID = counter.ClientID
	}
	row.SourceEpoch = epoch
	row.Synchronized, row.AwaitingReset = now, false
	return true
}
