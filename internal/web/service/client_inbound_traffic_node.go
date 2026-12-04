package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// A local reset can change pair state without changing the remote counters.
func invalidateInboundUsageFingerprints(tx *gorm.DB, emails []string) error {
	invalid := tx.Model(&model.NodeInboundUsageSnapshot{}).Where("fingerprint <> ''")
	if emails == nil {
		return invalid.Update("fingerprint", "").Error
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		nodes := tx.Table("client_inbounds ci").Select("i.node_id").Joins("JOIN clients c ON c.id = ci.client_id").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").Where("c.email IN ? AND i.node_id IS NOT NULL", batch)
		if err := invalid.Session(&gorm.Session{}).Where("node_id IN (?)", nodes).Update("fingerprint", "").Error; err != nil {
			return err
		}
	}
	return nil
}

func markInboundUsageAwaitingReset(tx *gorm.DB, emails []string) error {
	if err := invalidateInboundUsageFingerprints(tx, emails); err != nil {
		return err
	}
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

// Called after the shared traffic transaction commits, while the writer still owns this node.
func mergeNodeBreakdown(db *gorm.DB, nodeID int, now int64, snap *runtime.TrafficSnapshot,
	tagToCentral map[string]*model.Inbound, owedResets map[string]struct{}, staleResetEmails, pendingPairRenewals map[string]bool,
	revision string, rejected bool,
) {
	breakdownUnavailable := snap.InboundTrafficEpoch == "" || rejected
	if !breakdownUnavailable || len(pendingPairRenewals) != 0 {
		// Keep the accepted aggregate and its baselines even if attribution fails.
		pairCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := db.WithContext(pairCtx).Transaction(func(pairTx *gorm.DB) error {
			if err := database.LockPostgresWriter(pairTx); err != nil {
				return err
			}
			for _, emails := range chunkStrings(slices.Sorted(maps.Keys(pendingPairRenewals)), sqlInChunk) {
				if err := resetClientInboundUsage(pairTx, emails); err != nil {
					return err
				}
				if err := markInboundUsageAwaitingReset(pairTx, emails); err != nil {
					return err
				}
				if err := pairTx.Model(&model.NodeClientTraffic{}).Where("node_id = ? AND email IN ?", nodeID, emails).Update("inbound_reset_pending", false).Error; err != nil {
					return err
				}
			}
			if breakdownUnavailable {
				return nil
			}
			return mergeRemoteInboundUsage(pairTx, nodeID, now, snap, tagToCentral, owedResets, staleResetEmails, pendingPairRenewals, revision)
		})
		cancel()
		if err != nil {
			breakdownUnavailable = true
			logger.Warningf("node %d inbound traffic breakdown is stale: %v", nodeID, err)
		}
	}
	if breakdownUnavailable {
		statusCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		state := db.WithContext(statusCtx).Model(&model.NodeInboundUsageSnapshot{}).Where("node_id = ?", nodeID)
		updates := map[string]any{"unavailable": true}
		if snap.FetchedAt > 0 {
			// A late successful response must not supersede a newer failed or legacy observation.
			state = state.Where("fetched_at < ? OR (fetched_at = ? AND unavailable = FALSE)", snap.FetchedAt, snap.FetchedAt)
			updates["fetched_at"] = snap.FetchedAt
		} else {
			state = state.Where("unavailable = FALSE")
		}
		if err := state.Updates(updates).Error; err != nil {
			logger.Warningf("node %d could not mark inbound traffic stale: %v", nodeID, err)
		}
	}
}

func mergeRemoteInboundUsage(
	tx *gorm.DB, nodeID int, now int64, snap *runtime.TrafficSnapshot, central map[string]*model.Inbound,
	owed map[string]struct{}, staleResetEmails, renewed map[string]bool, revision string,
) error {
	epoch := snap.InboundTrafficEpoch
	if epoch == "" {
		return nil
	}
	var previous model.NodeInboundUsageSnapshot
	err := tx.Where("node_id = ?", nodeID).Take(&previous).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if snap.FetchedAt > 0 && snap.FetchedAt <= previous.FetchedAt {
		return nil
	}
	knownEpoch := epoch == previous.Epoch
	fingerprint := ""
	if revision != "" && len(owed) == 0 && len(staleResetEmails) == 0 && len(renewed) == 0 {
		// The durable revision covers membership and identities on both panels.
		// Operator resets invalidate the fingerprint in the same transaction.
		hash := sha256.New()
		_, _ = hash.Write([]byte(revision))
		if err := json.NewEncoder(hash).Encode(snap.ClientInboundTraffic); err != nil {
			return err
		}
		fingerprint = hex.EncodeToString(hash.Sum(nil))
	}
	observation := model.NodeInboundUsageSnapshot{
		NodeID: nodeID, Epoch: epoch, FetchedAt: snap.FetchedAt, ObservedAt: now, Fingerprint: fingerprint,
	}
	if knownEpoch && fingerprint != "" && fingerprint == previous.Fingerprint {
		return tx.Save(&observation).Error
	}
	counters := mappedNodeUsage(snap, central)
	var pairs []inboundUsageIdentity
	if err := inboundUsageIdentities(tx).Where("i.node_id = ?", nodeID).Scan(&pairs).Error; err != nil {
		return err
	}
	var saved []model.ClientInboundTraffic
	if err := tx.Where("observed OR EXISTS (SELECT 1 FROM client_inbounds ci WHERE ci.client_id = client_inbound_traffics.client_id AND ci.inbound_id = client_inbound_traffics.inbound_id)").Where("inbound_id IN (?)", tx.Model(&model.Inbound{}).Select("id").Where("node_id = ?", nodeID)).Find(&saved).Error; err != nil {
		return err
	}
	type pairID struct{ client, inbound int }
	byID := make(map[pairID]model.ClientInboundTraffic, len(saved))
	for _, row := range saved {
		byID[pairID{row.ClientID, row.InboundID}] = row
	}
	updates := make([]model.ClientInboundTraffic, 0)
	for _, pair := range pairs {
		counter, ok := counters[inboundUsageKey{pair.InboundID, pair.Email}]
		if _, pending := owed[pair.Email]; !ok || pending || staleResetEmails[pair.Email] {
			continue
		}
		key := pairID{pair.ClientID, pair.InboundID}
		original := byID[key]
		row := original
		row.ClientID, row.InboundID, row.InboundName = pair.ClientID, pair.InboundID, pair.InboundName
		if applyRemoteInboundUsage(&row, counter, now, epoch, knownEpoch, renewed[pair.Email]) {
			delete(byID, key)
			row.Observed = true
			row.Synchronized = original.Synchronized
			if row != original {
				row.Synchronized = now
				updates = append(updates, row)
			}
		}
	}
	// Freeze the last confirmed observation when a pair disappears or is rejected.
	for _, row := range byID {
		if row.Observed {
			row.Observed = false
			row.Synchronized = max(previous.ObservedAt, row.Synchronized)
			updates = append(updates, row)
		}
	}
	if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&observation).Error; err != nil {
		return err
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
