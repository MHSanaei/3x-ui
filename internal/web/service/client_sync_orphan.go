package service

import (
	"context"
	"errors"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// How long a client stays recoverable after a node merge concluded it is gone.
// Attaching it again inside this window, by a merge or an admin, clears the mark.
const syncOrphanReapGrace = 15 * time.Minute

// A traffic row with no clients row behind it is drift the orphan sweep will
// never mark, so it stays on the old delete-immediately path.
func clientRecordExists(tx *gorm.DB, email string) bool {
	var n int64
	if err := tx.Model(&model.ClientRecord{}).Where("email = ?", email).Count(&n).Error; err != nil {
		return false
	}
	return n > 0
}

func clientRecordEmails(tx *gorm.DB, emails []string) (map[string]struct{}, error) {
	stored := make(map[string]struct{}, len(emails))
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var found []string
		if err := tx.Model(&model.ClientRecord{}).Where("email IN ?", batch).Pluck("email", &found).Error; err != nil {
			return nil, err
		}
		for _, email := range found {
			stored[email] = struct{}{}
		}
	}
	return stored, nil
}

// noteClientsLeftByNode names the node on clients whose last inbound vanished there: they stay on the
// panel, are never reaped, and the node may take them back.
func noteClientsLeftByNode(tx *gorm.DB, ids []int, nodeID int) error {
	for _, batch := range chunkInts(ids, sqlInChunk) {
		if err := tx.Model(&model.ClientRecord{}).
			Where("id IN ? AND sync_orphaned_at = 0", batch).Where(noClientMembership).
			UpdateColumn("sync_orphaned_by", nodeID).Error; err != nil {
			return err
		}
	}
	return nil
}

func markDetachedSyncOrphans(tx *gorm.DB, ids []int, nodeID int, nowMs int64) (bool, error) {
	marked := false
	for _, batch := range chunkInts(ids, sqlInChunk) {
		result := tx.Model(&model.ClientRecord{}).
			Where("id IN ? AND email <> '' AND sync_orphaned_at = 0", batch).
			Where("NOT EXISTS (SELECT 1 FROM client_inbounds WHERE client_inbounds.client_id = clients.id)").
			Updates(map[string]any{"sync_orphaned_at": nowMs, "sync_orphaned_by": nodeID})
		if result.Error != nil {
			return false, result.Error
		}
		marked = marked || result.RowsAffected > 0
	}
	return marked, nil
}

// A client that is attached again is not orphaned, whatever an earlier merge
// concluded — this is what makes a bad merge recoverable instead of fatal.
func clearSyncOrphanMarks(tx *gorm.DB, ids []int) error {
	for _, batch := range chunkInts(ids, sqlInChunk) {
		scope := tx.Model(&model.ClientRecord{}).Where("id IN ?", batch)
		if err := clearAttachedSyncOrphanMarks(scope); err != nil {
			return err
		}
	}
	return nil
}

func clearAttachedSyncOrphanMarks(scope *gorm.DB) error {
	return scope.Where("(sync_orphaned_at > 0 OR sync_orphaned_by > 0) AND EXISTS (SELECT 1 FROM client_inbounds WHERE client_inbounds.client_id = clients.id)").
		Updates(map[string]any{"sync_orphaned_at": 0, "sync_orphaned_by": 0}).Error
}

func reapableSyncOrphans(tx *gorm.DB, cutoff int64) *gorm.DB {
	return tx.Model(&model.ClientRecord{}).
		Where("sync_orphaned_at > 0 AND sync_orphaned_at <= ?", cutoff).
		Where(noClientMembership)
}

// ReapSyncOrphans deletes the clients the node-snapshot sweep marked and nothing
// attached again since. It is the only path that hard-deletes for that sweep.
func (s *ClientService) ReapSyncOrphans() (int, error) {
	return reapSyncOrphans(context.Background())
}

func reapSyncOrphans(ctx context.Context) (int, error) {
	generation := database.ConnectionGeneration()
	cutoff := time.Now().Add(-syncOrphanReapGrace).UnixMilli()
	reaped := 0
	var highWater int
	var cursor *int
	for {
		var listed []int
		var deleted int
		var promotedNodes []int
		err := runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
			if generation != database.ConnectionGeneration() {
				return ErrDatabaseRestoring
			}
			// Only currently marked rows in this ID window are considered. A
			// replacement must independently qualify against this pass's cutoff.
			marked := tx.Model(&model.ClientRecord{}).Where("sync_orphaned_at > 0")
			if cursor == nil {
				if err := marked.Session(&gorm.Session{}).Select("COALESCE(MAX(id), 0)").Scan(&highWater).Error; err != nil {
					return err
				}
			} else {
				marked = marked.Where("id > ?", *cursor)
			}
			if err := marked.Where("id <= ?", highWater).Order("id").Limit(sqlInChunk).Pluck("id", &listed).Error; err != nil || len(listed) == 0 {
				return err
			}
			var err error
			deleted, promotedNodes, err = reapSyncOrphanBatch(tx, cutoff, listed)
			return err
		}, func() { NotifyReplicaRetirementsPending(promotedNodes...) })
		if err != nil {
			return reaped, err
		}
		if deleted != 0 {
			reaped += deleted
			InvalidateSubData()
			logger.Infof("reaped %d client(s) confirmed removed on their node", deleted)
		}
		if len(listed) < sqlInChunk {
			return reaped, nil
		}
		cursor = &listed[len(listed)-1]
	}
}

func reapSyncOrphanBatch(tx *gorm.DB, cutoff int64, listed []int) (int, []int, error) {
	eligible := listed
	if tx.Name() == database.DialectPostgres {
		// Conflicts with the membership owner guard's KEY SHARE. If a direct
		// insert commits while we wait, the next statement sees its membership.
		var locked []int
		if err := reapableSyncOrphans(tx, cutoff).Where("id IN ?", listed).Order("id").
			Clauses(clause.Locking{Strength: "UPDATE"}).Pluck("id", &locked).Error; err != nil {
			return 0, nil, err
		}
		eligible = locked
	}
	// Repair attached marks from legacy databases and imports, including a
	// membership that won the lock race above.
	if err := clearSyncOrphanMarks(tx, listed); err != nil {
		return 0, nil, err
	}
	if len(eligible) == 0 {
		return 0, nil, nil
	}
	// Only recheck the parents we actually locked: a concurrent direct detach
	// could make a previously ineligible client appear here otherwise.
	var rows []struct {
		ID    int
		Email string
	}
	if err := reapableSyncOrphans(tx, cutoff).Where("id IN ?", eligible).Select("id", "email").Scan(&rows).Error; err != nil || len(rows) == 0 {
		return 0, nil, err
	}
	ids, emails := make([]int, 0, len(rows)), make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		emails = append(emails, row.Email)
	}
	promotedNodes, err := promoteClientReplicaRetirementsTx(tx, ids)
	if err != nil {
		return 0, nil, err
	}
	if err := adjustGroupBaselinesForRemovedTraffic(tx, emails); err != nil {
		return 0, nil, err
	}
	result := reapableSyncOrphans(tx, cutoff).Where("id IN ?", ids).Delete(&model.ClientRecord{})
	if result.Error != nil {
		return 0, nil, result.Error
	}
	if result.RowsAffected != int64(len(ids)) {
		return 0, nil, errors.New("sync orphan client eligibility changed during cleanup")
	}
	if err := tx.Where("client_id IN ?", ids).Delete(&model.ClientExternalLink{}).Error; err != nil {
		return 0, nil, err
	}
	// The node can authoritatively report this client again. Keep device
	// registrations and pending deliveries, and do not install a tombstone.
	return len(ids), promotedNodes, deleteFinalOrphanTraffic(tx, emails)
}
