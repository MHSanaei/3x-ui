package service

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	unattachedAuditDefaultLimit = 200
	unattachedAuditMaxLimit     = 1000
	unattachedAuditScanBatch    = 500
)

const (
	UnattachedClassManagedReplica    = "confirmed_managed_replica"
	UnattachedClassSyncOrphanMarked  = "sync_orphan_marked"
	UnattachedClassExplicitLocal     = "explicit_local_or_import"
	UnattachedClassUnknownHistorical = "unknown_historical"
)

type UnattachedClientAuditParams struct {
	AfterID        int  `form:"afterId"`
	Limit          int  `form:"limit"`
	IncludeSummary bool `form:"includeSummary"`
}

// UnattachedClientAuditItem exposes redacted diagnostic metadata only — never
// raw credentials or emails — so historical cohorts can be inspected safely.
type UnattachedClientAuditItem struct {
	ID                          int    `json:"id"`
	CreatedAt                   int64  `json:"createdAt"`
	Enable                      bool   `json:"enable"`
	HasTraffic                  bool   `json:"hasTraffic"`
	Classification              string `json:"classification"`
	Reason                      string `json:"reason"`
	SyncOrphanedAt              int64  `json:"syncOrphanedAt,omitempty"`
	HasPendingDelete            bool   `json:"hasPendingDelete,omitempty"`
	HasPendingReplicaRetirement bool   `json:"hasPendingReplicaRetirement,omitempty"`
}

type UnattachedClientAuditSummary struct {
	TotalUnattached                int64            `json:"totalUnattached"`
	EnabledCount                   int64            `json:"enabledCount"`
	WithTrafficCount               int64            `json:"withTrafficCount"`
	CountsByClass                  map[string]int64 `json:"countsByClass"`
	CountsByReason                 map[string]int64 `json:"countsByReason"`
	FormerPeerTracked              int64            `json:"formerPeerTracked"`
	PendingReplicaRetirements      int64            `json:"pendingReplicaRetirements"`
	QuarantinedRetirementsByReason map[string]int64 `json:"quarantinedRetirementsByReason"`
}

type UnattachedClientAuditReport struct {
	Items      []UnattachedClientAuditItem   `json:"items"`
	NextCursor int                           `json:"nextCursor"`
	HasMore    bool                          `json:"hasMore"`
	Summary    *UnattachedClientAuditSummary `json:"summary,omitempty"`
}

type unattachedAuditScanRow struct {
	ID                          int
	CreatedAt                   int64
	Enable                      bool
	SyncOrphanedAt              int64
	ReplicaOwnerGuid            string
	ReplicaProvenance           string
	HasTraffic                  bool
	HasPendingDelete            bool
	HasPendingReplicaRetirement bool
}

// AuditUnattachedClients performs a strictly read-only, bounded keyset-paginated
// classification of unattached client records. Historical rows lacking explicit
// provenance are always separated as unknown_historical and never assumed eligible
// for deletion from age, enable flag, or traffic absence.
func (s *ClientService) AuditUnattachedClients(ctx context.Context, p UnattachedClientAuditParams) (*UnattachedClientAuditReport, error) {
	if p.AfterID < 0 {
		return nil, errors.New("afterId must be non-negative")
	}
	limit := p.Limit
	if limit <= 0 {
		limit = unattachedAuditDefaultLimit
	}
	if limit > unattachedAuditMaxLimit {
		limit = unattachedAuditMaxLimit
	}
	db := database.GetDB().WithContext(ctx)
	report := &UnattachedClientAuditReport{
		Items: make([]UnattachedClientAuditItem, 0),
	}

	pageRows, err := queryUnattachedAuditRows(db, p.AfterID, limit+1)
	if err != nil {
		return nil, err
	}
	if len(pageRows) > limit {
		report.HasMore = true
		pageRows = pageRows[:limit]
	}
	for _, row := range pageRows {
		class, reason := classifyUnattachedAuditRow(row)
		report.Items = append(report.Items, UnattachedClientAuditItem{
			ID:                          row.ID,
			CreatedAt:                   row.CreatedAt,
			Enable:                      row.Enable,
			HasTraffic:                  row.HasTraffic,
			Classification:              class,
			Reason:                      reason,
			SyncOrphanedAt:              row.SyncOrphanedAt,
			HasPendingDelete:            row.HasPendingDelete,
			HasPendingReplicaRetirement: row.HasPendingReplicaRetirement,
		})
		report.NextCursor = row.ID
	}

	if p.IncludeSummary {
		summary, err := buildUnattachedAuditSummary(ctx, db)
		if err != nil {
			return nil, err
		}
		report.Summary = summary
	}
	return report, nil
}

func queryUnattachedAuditRows(db *gorm.DB, afterID, limit int) ([]unattachedAuditScanRow, error) {
	var rows []unattachedAuditScanRow
	err := db.Table("clients").
		Select("clients.id, clients.created_at, clients.enable, clients.sync_orphaned_at, "+
			"clients.replica_owner_guid, clients.replica_provenance, "+
			"EXISTS (SELECT 1 FROM client_traffics ct WHERE ct.email = clients.email) AS has_traffic, "+
			"EXISTS (SELECT 1 FROM node_pending_client_deletes npd WHERE npd.email = clients.email) AS has_pending_delete, "+
			"EXISTS (SELECT 1 FROM node_pending_replica_retirements npr WHERE npr.email = clients.email) AS has_pending_replica_retirement").
		Where("clients.id > ?", afterID).
		Where(noClientMembership).
		Order("clients.id").
		Limit(limit).
		Scan(&rows).Error
	return rows, err
}

func classifyUnattachedAuditRow(row unattachedAuditScanRow) (class, reason string) {
	if row.SyncOrphanedAt > 0 {
		return UnattachedClassSyncOrphanMarked, "sync_orphan_grace_pending"
	}
	if row.ReplicaOwnerGuid != "" {
		if row.HasPendingReplicaRetirement {
			return UnattachedClassManagedReplica, "managed_replica_pending_retirement"
		}
		return UnattachedClassManagedReplica, "managed_replica_detached"
	}
	switch row.ReplicaProvenance {
	case model.ClientReplicaProvenanceLocal:
		return UnattachedClassExplicitLocal, "local_created"
	case model.ClientReplicaProvenanceImport:
		return UnattachedClassExplicitLocal, "imported"
	case model.ClientReplicaProvenanceLocalClaimed:
		return UnattachedClassExplicitLocal, "local_claimed"
	case model.ClientReplicaProvenanceShared:
		return UnattachedClassExplicitLocal, "shared_multi_master"
	default:
		return UnattachedClassUnknownHistorical, "unknown_provenance_historical"
	}
}

func buildUnattachedAuditSummary(ctx context.Context, db *gorm.DB) (*UnattachedClientAuditSummary, error) {
	summary := &UnattachedClientAuditSummary{
		CountsByClass: map[string]int64{
			UnattachedClassManagedReplica:    0,
			UnattachedClassSyncOrphanMarked:  0,
			UnattachedClassExplicitLocal:     0,
			UnattachedClassUnknownHistorical: 0,
		},
		CountsByReason:                 make(map[string]int64),
		QuarantinedRetirementsByReason: make(map[string]int64),
	}

	var highWater int
	if err := db.Model(&model.ClientRecord{}).Select("COALESCE(MAX(id), 0)").Scan(&highWater).Error; err != nil {
		return nil, err
	}
	cursor := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var batch []unattachedAuditScanRow
		if err := db.Table("clients").
			Select("clients.id, clients.created_at, clients.enable, clients.sync_orphaned_at, "+
				"clients.replica_owner_guid, clients.replica_provenance, "+
				"EXISTS (SELECT 1 FROM client_traffics ct WHERE ct.email = clients.email) AS has_traffic, "+
				"EXISTS (SELECT 1 FROM node_pending_client_deletes npd WHERE npd.email = clients.email) AS has_pending_delete, "+
				"EXISTS (SELECT 1 FROM node_pending_replica_retirements npr WHERE npr.email = clients.email) AS has_pending_replica_retirement").
			Where("clients.id > ? AND clients.id <= ?", cursor, highWater).
			Where(noClientMembership).
			Order("clients.id").
			Limit(unattachedAuditScanBatch).
			Scan(&batch).Error; err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		for _, row := range batch {
			summary.TotalUnattached++
			if row.Enable {
				summary.EnabledCount++
			}
			if row.HasTraffic {
				summary.WithTrafficCount++
			}
			class, reason := classifyUnattachedAuditRow(row)
			summary.CountsByClass[class]++
			summary.CountsByReason[reason]++
			cursor = row.ID
		}
		if len(batch) < unattachedAuditScanBatch {
			break
		}
	}

	if err := db.Model(&model.NodeClientReplica{}).
		Where("state = ?", model.NodeClientReplicaStateDetached).
		Count(&summary.FormerPeerTracked).Error; err != nil {
		return nil, err
	}

	var retireCounts []struct {
		RecoveryState string
		Count         int64
	}
	if err := db.Model(&model.NodePendingReplicaRetirement{}).
		Select("recovery_state, COUNT(*) AS count").
		Group("recovery_state").
		Scan(&retireCounts).Error; err != nil {
		return nil, err
	}
	for _, rc := range retireCounts {
		if rc.RecoveryState == "" {
			summary.PendingReplicaRetirements += rc.Count
		} else {
			summary.QuarantinedRetirementsByReason[rc.RecoveryState] += rc.Count
		}
	}
	return summary, nil
}
