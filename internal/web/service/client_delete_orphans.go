package service

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const noClientMembership = "NOT EXISTS (SELECT 1 FROM client_inbounds WHERE client_inbounds.client_id = clients.id)"

func (s *ClientService) DeleteOrphans() (int, error) {
	return s.DeleteOrphansContext(context.Background())
}

// DeleteOrphansContext deletes one bounded cohort atomically. No client,
// email, or subscription identity is captured before entering the writer.
func (s *ClientService) DeleteOrphansContext(ctx context.Context) (int, error) {
	var deleted int
	var emails []string
	var promotedReplicaNodes []int
	err := runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		ids, eligibleEmails, subIDs, err := lockOrphanClients(tx)
		if err != nil || len(ids) == 0 {
			return err
		}
		emails = eligibleEmails
		promotedReplicaNodes, err = promoteClientReplicaRetirementsTx(tx, ids)
		if err != nil {
			return err
		}
		if err := adjustGroupBaselinesForRemovedTraffic(tx, emails); err != nil {
			return err
		}
		for _, batch := range chunkInts(ids, sqlInChunk) {
			if err := tx.Where("client_id IN ?", batch).Delete(&model.ClientExternalLink{}).Error; err != nil {
				return err
			}
			result := tx.Where("id IN ?", batch).Where(noClientMembership).Delete(&model.ClientRecord{})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != int64(len(batch)) {
				return errors.New("orphan client eligibility changed during cleanup")
			}
			deleted += int(result.RowsAffected)
		}
		if err := deleteUnownedOrphanHWIDs(tx, subIDs); err != nil {
			return err
		}
		// Delivery obligations are intentionally left for their existing workers.
		// An unattached master record does not prove that a node has applied a reset,
		// depletion, or permanent delete.
		return deleteFinalOrphanTraffic(tx, emails)
	}, func() {
		tombstoneClientEmails(emails)
		NotifyReplicaRetirementsPending(promotedReplicaNodes...)
	})
	if err != nil {
		return 0, err
	}
	if deleted != 0 {
		InvalidateSubData()
	}
	return deleted, nil
}

// deleteFinalOrphanTraffic is only for final deletion. Callers establish
// eligibility and adjust group baselines before removing the traffic rows.
func deleteFinalOrphanTraffic(tx *gorm.DB, emails []string) error {
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		for _, row := range []any{&xray.ClientTraffic{}, &model.NodeClientTraffic{}, &model.NodeClientIp{}, &model.NodeClientSwitch{}} {
			if err := tx.Where("email IN ?", batch).Delete(row).Error; err != nil {
				return err
			}
		}
	}
	if err := (&InboundService{}).delClientIPsByEmails(tx, emails); err != nil {
		return err
	}
	return clearGlobalTraffic(tx, emails...)
}

func lockOrphanClients(tx *gorm.DB) (ids []int, emails, subIDs []string, err error) {
	var highWater int
	if err := tx.Model(&model.ClientRecord{}).Select("COALESCE(MAX(id), 0)").Scan(&highWater).Error; err != nil {
		return nil, nil, nil, err
	}
	var cursor *int
	for {
		var candidates []int
		q := tx.Model(&model.ClientRecord{}).Where("id <= ?", highWater).Where(noClientMembership).
			Order("id").Limit(sqlInChunk)
		if cursor != nil {
			q = q.Where("id > ?", *cursor)
		}
		if tx.Name() == database.DialectPostgres {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Pluck("id", &candidates).Error; err != nil {
			return nil, nil, nil, err
		}
		if len(candidates) == 0 {
			break
		}
		cursor = &candidates[len(candidates)-1]
		// PostgreSQL may have waited for a concurrent direct membership insert
		// while locking its client row. Recheck with a fresh statement snapshot.
		var current []struct {
			ID    int
			Email string
			SubID string
		}
		if err := tx.Model(&model.ClientRecord{}).Select("id", "email", "sub_id").
			Where("id IN ?", candidates).Where(noClientMembership).Scan(&current).Error; err != nil {
			return nil, nil, nil, err
		}
		for _, row := range current {
			ids = append(ids, row.ID)
			if row.Email != "" {
				emails = append(emails, row.Email)
			}
			if key := strings.TrimSpace(row.SubID); key != "" {
				subIDs = append(subIDs, key)
			}
		}
	}
	return ids, emails, subIDs, nil
}

func deleteUnownedOrphanHWIDs(tx *gorm.DB, subIDs []string) error {
	if len(subIDs) == 0 {
		return nil
	}
	unowned := make(map[string]struct{}, len(subIDs))
	for _, subID := range subIDs {
		unowned[subID] = struct{}{}
	}
	// Legacy imports can carry whitespace around a SubID. Stream the surviving
	// keys once, using the same normalization as the HWID service.
	rows, err := tx.Model(&model.ClientRecord{}).Select("sub_id").Where("sub_id <> ''").Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for len(unowned) != 0 && rows.Next() {
		var subID string
		if err := rows.Scan(&subID); err != nil {
			return err
		}
		delete(unowned, strings.TrimSpace(subID))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return clearClientHwidsBySubIDTx(tx, slices.Sorted(maps.Keys(unowned))...)
}
