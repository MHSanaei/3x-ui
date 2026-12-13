package service

import (
	"context"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// inboundMoveSnapshot is the coordinator's source state. It includes credentials
// and is kept out of status responses and logs. Node baselines belong to the
// accounting handoff and must never be used as destination-local counters.
type inboundMoveSnapshot struct {
	Inbound        model.Inbound
	Clients        []model.ClientRecord
	Memberships    []model.ClientInbound
	Traffic        []xray.ClientTraffic
	NodeBaselines  []model.NodeClientTraffic
	Hosts          []model.Host
	Fallbacks      []model.InboundFallback
	SharedOnSource map[int]bool
}

func readInboundMoveSnapshot(ctx context.Context, db *gorm.DB, operationID string, epoch int64, step inboundmove.Step) (inboundMoveSnapshot, error) {
	var snap inboundMoveSnapshot
	err := readNodeSnapshot(db.WithContext(ctx), func(tx *gorm.DB) error {
		var job model.InboundMoveJob
		if err := tx.Where("operation_id = ?", operationID).Take(&job).Error; err != nil {
			return err
		}
		if job.Epoch != epoch {
			return inboundmove.ErrIdentityMismatch
		}
		if job.CoordinatorIncarnation != "" && job.CoordinatorIncarnation != inboundmove.CurrentIncarnation() {
			return inboundmove.ErrPeerRecovery
		}
		stagingDisabled := job.KeepDisabled && step == inboundmove.StageDestination
		capturePhase := job.Phase == inboundmove.Executing || (job.KeepDisabled && job.Phase == inboundmove.RecoveryRequired)
		if job.ActiveInboundID == nil || *job.ActiveInboundID != job.InboundID || !capturePhase ||
			job.PendingStep != string(step) || (step != inboundmove.CaptureSource && !stagingDisabled) {
			return inboundmove.ErrInvalidPhase
		}
		if err := tx.Take(&snap.Inbound, job.InboundID).Error; err != nil {
			return err
		}
		if job.KeepDisabled {
			snap.Inbound.Up = 0
			snap.Inbound.Down = 0
			if stagingDisabled {
				snap.Inbound.Enable = false
			}
		}
		source := 0
		if snap.Inbound.NodeID != nil {
			source = *snap.Inbound.NodeID
		}
		if source != job.SourceNodeID || snap.Inbound.Tag != job.InboundTag ||
			(source != 0 && snap.Inbound.OriginNodeGuid != "" && snap.Inbound.OriginNodeGuid != job.SourceNodeGUID) {
			return inboundmove.ErrIdentityMismatch
		}
		if source != 0 {
			var node model.Node
			if err := tx.Select("id", "guid", "enable").Take(&node, source).Error; err != nil {
				return err
			}
			if !node.Enable || job.SourceNodeGUID == "" || node.Guid != job.SourceNodeGUID {
				return inboundmove.ErrIdentityMismatch
			}
		}
		return snap.readAssociations(tx, &job)
	})
	if err != nil {
		return inboundMoveSnapshot{}, err
	}
	return snap, nil
}

func (snap *inboundMoveSnapshot) readAssociations(tx *gorm.DB, job *model.InboundMoveJob) error {
	id := job.InboundID
	if err := tx.Where("inbound_id = ?", id).Order("client_id").Find(&snap.Memberships).Error; err != nil {
		return err
	}
	members := tx.Model(&model.ClientInbound{}).Select("client_id").Where("inbound_id = ?", id)
	if err := tx.Where("id IN (?)", members).Order("id").Find(&snap.Clients).Error; err != nil {
		return err
	}
	if len(snap.Memberships) != len(snap.Clients) {
		return inboundmove.ErrIdentityMismatch
	}
	if !job.KeepDisabled {
		emails := tx.Model(&model.ClientRecord{}).Select("email").Where("id IN (?)", members)
		if err := tx.Where("email IN (?)", emails).Order("email").Find(&snap.Traffic).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id IN ? AND email IN (?)", []int{job.SourceNodeID, job.DestinationNodeID}, emails).
			Order("node_id, email").Find(&snap.NodeBaselines).Error; err != nil {
			return err
		}
	}
	if err := tx.Where("inbound_id = ?", id).Order("id").Find(&snap.Hosts).Error; err != nil {
		return err
	}
	if err := tx.Where("master_id = ? OR child_id = ?", id, id).Order("id").Find(&snap.Fallbacks).Error; err != nil {
		return err
	}
	var shared []int
	query := tx.Table("client_inbounds AS link").
		Joins("JOIN inbounds AS sibling ON sibling.id = link.inbound_id").
		Where("link.inbound_id <> ? AND link.client_id IN (?)", id, members)
	if job.SourceNodeID == 0 {
		query = query.Where("sibling.node_id IS NULL")
	} else {
		query = query.Where("sibling.node_id = ?", job.SourceNodeID)
	}
	if err := query.Distinct("link.client_id").Pluck("link.client_id", &shared).Error; err != nil {
		return err
	}
	snap.SharedOnSource = make(map[int]bool, len(shared))
	for _, id := range shared {
		snap.SharedOnSource[id] = true
	}
	return nil
}
