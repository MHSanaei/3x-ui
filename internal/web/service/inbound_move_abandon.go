package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// abandonInboundMove ends a stuck move without its nodes, for one that is gone for good. The inbound stays on
// the host this panel has for it; a node that comes back is told, and drops the copy it should not have.
func abandonInboundMove(ctx context.Context, db *gorm.DB, operationID string, epoch int64) error {
	release, err := acquireDisabledMoveDriver(operationID)
	if err != nil {
		return err
	}
	defer release()
	var job model.InboundMoveJob
	if err := submitTrafficWrite(func() error {
		job, err = inboundmove.Abandon(ctx, db, operationID, epoch, settleAbandonedMoveTx)
		return err
	}); err != nil {
		return err
	}
	if manager := runtime.GetManager(); manager != nil {
		for _, id := range []int{job.SourceNodeID, job.DestinationNodeID} {
			if id != 0 {
				manager.InvalidateNode(id)
			}
		}
	}
	if job.SourceNodeID == 0 || job.DestinationNodeID == 0 {
		// The core may still listen for a source whose stop failed halfway.
		new(XrayService).SetToNeedRestart()
	}
	InvalidateSubData()
	return nil
}

// settleAbandonedMoveTx leaves each node owing what the rest of the move would have done there.
func settleAbandonedMoveTx(tx *gorm.DB, job model.InboundMoveJob, moved bool) error {
	var inbound model.Inbound
	if err := tx.Take(&inbound, job.InboundID).Error; err != nil {
		return err
	}
	switch {
	case moved && job.SourceNodeID != 0:
		if err := reopenMovedInboundDeleteTx(tx, job.SourceNodeID, job.SourceBinding.InboundID, inbound.Tag); err != nil {
			return err
		}
	case !moved && job.DestinationNodeID != 0 && job.Phase != inboundmove.Reserved:
		staged := inbound
		staged.NodeID, staged.OriginNodeGuid = &job.DestinationNodeID, ""
		if err := recordNodeInboundDeleteTx(tx, &staged); err != nil {
			return err
		}
	}
	if !moved && job.PendingStep == string(inboundmove.QuiesceSource) {
		// The node may have stopped the inbound without this panel hearing of it, so the push has to go out.
		if err := tx.Exec("UPDATE inbounds SET node_delivered_fp = '' WHERE id = ?", inbound.Id).Error; err != nil {
			return err
		}
	}
	for _, id := range []int{job.SourceNodeID, job.DestinationNodeID} {
		if err := new(NodeService).MarkNodeDirtyTx(tx, id); err != nil {
			return err
		}
	}
	return nil
}

// releaseAbandonedMoves tells a node to let go of the inbounds of moves given up while it could not be reached.
// One that refuses for good still owes it, but is not pending for it: remindOfAbandonedMoves has it asked again.
func releaseAbandonedMoves(ctx context.Context, rt *runtime.Remote, n *model.Node) error {
	db := database.GetDB()
	jobs, err := inboundmove.OwedReleases(ctx, db, n.Id, n.Guid)
	if err != nil || len(jobs) == 0 {
		return err
	}
	guid, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		return err
	}
	settle := func(err error) error {
		if !runtime.InboundMovePeerRefused(err) {
			return err
		}
		logger.Warningf("node %s refuses to %v", n.Name, err)
		return nil
	}
	peer, err := rt.IdentifyInboundMovePeer(ctx)
	if err != nil {
		return settle(fmt.Errorf("release abandoned inbound moves: %w", err))
	}
	var errs []error
	for _, job := range jobs {
		role, binding := inboundmove.Destination, job.DestinationBinding
		if job.SourceNodeID == n.Id {
			role, binding = inboundmove.Source, job.SourceBinding
		}
		err := rt.ReleaseInboundMovePeer(ctx, runtime.InboundMovePeerRequest{
			Peer: peer, CoordinatorGUID: guid, CoordinatorIncarnation: inboundmove.CurrentIncarnation(),
			OperationID: job.OperationID, Epoch: job.Epoch, InboundID: job.InboundID, Role: role,
			Resource: binding.Resource, ExpectedLocalID: binding.InboundID, SnapshotDigest: job.SnapshotDigest, KeepDisabled: true,
			Step: string(inboundmove.AbandonMove), RequestDigest: job.SnapshotDigest,
		})
		if err == nil {
			err = submitTrafficWrite(func() error { return inboundmove.AcceptRelease(ctx, db, job.Epoch, role) })
		}
		if err != nil {
			errs = append(errs, settle(fmt.Errorf("release abandoned move of inbound %d: %w", job.InboundID, err)))
		}
	}
	return errors.Join(errs...)
}

// remindOfAbandonedMoves has a node that came back, perhaps as another build, asked again for what it owes.
func remindOfAbandonedMoves(ctx context.Context, nodeID int, guid string) error {
	jobs, err := inboundmove.OwedReleases(ctx, database.GetDB(), nodeID, guid)
	if err != nil || len(jobs) == 0 {
		return err
	}
	return new(NodeService).MarkNodeDirty(nodeID)
}

// releaseAbandonedMoveParticipant is this panel's side of releaseAbandonedMoves.
func releaseAbandonedMoveParticipant(ctx context.Context, p inboundmove.ParticipantRequest) (receipt model.InboundMoveParticipant, err error) {
	moveParticipantRuntimeMu.Lock()
	defer moveParticipantRuntimeMu.Unlock()
	err = submitTrafficWrite(func() error {
		receipt, err = inboundmove.ReleaseAbandoned(ctx, database.GetDB(), p)
		return err
	})
	return receipt, err
}

// HeldInbound is an inbound of this panel that another panel's move keeps from being changed.
type HeldInbound struct {
	OperationID string `json:"operationId" example:"6f1c2c7e-5c0e-4d1a-9f5e-2f0f6f2b7a10"`
	// InboundID is 0 while this panel only keeps the tag free for the inbound to come.
	InboundID int    `json:"inboundId" example:"42"`
	Tag       string `json:"tag" example:"in-443-tcp"`
	Remark    string `json:"remark" example:"Edge"`
	Role      string `json:"role" example:"source"`
	Since     int64  `json:"since" example:"1767225600000"`
}

func heldByOtherPanels(db *gorm.DB, userID int) *gorm.DB {
	owned := db.Session(&gorm.Session{NewDB: true}).Model(&model.Inbound{}).Select("id").Where("user_id = ?", userID)
	return inboundmove.HeldElsewhere(db).Where("local_inbound_id = 0 OR local_inbound_id IN (?)", owned)
}

// A move that goes well lets go of the inbound within seconds.
const heldInboundIsStuckAfter = 2 * time.Minute

// InboundsHeldByOtherPanels lists for the user those a move holds for so long that its panel may be gone.
func InboundsHeldByOtherPanels(ctx context.Context, userID int) ([]HeldInbound, error) {
	db := database.GetDB().WithContext(ctx)
	held := []HeldInbound{}
	err := heldByOtherPanels(db, userID).
		Where("inbound_move_participants.created_at < ?", time.Now().Add(-heldInboundIsStuckAfter).UnixMilli()).
		Select("inbound_move_participants.operation_id, inbound_move_participants.local_inbound_id AS inbound_id, inbound_move_participants.role, " +
			"inbound_move_participants.created_at AS since, SUBSTR(inbound_move_participants.active_resource, 5) AS tag, COALESCE(ib.remark, '') AS remark").
		Joins("LEFT JOIN inbounds AS ib ON ib.id = inbound_move_participants.local_inbound_id").
		Order("inbound_move_participants.created_at").Scan(&held).Error
	return held, err
}

// releaseInboundHeldElsewhere is the operator's word that the panel moving the inbound will not finish.
func releaseInboundHeldElsewhere(ctx context.Context, db *gorm.DB, userID int, operationID string) error {
	var held model.InboundMoveParticipant
	if err := heldByOtherPanels(db, userID).Where("operation_id = ?", operationID).Take(&held).Error; err != nil {
		return err
	}
	moveParticipantRuntimeMu.Lock()
	defer moveParticipantRuntimeMu.Unlock()
	return submitTrafficWrite(func() error {
		return inboundmove.ReleaseHeldElsewhere(ctx, db, operationID, held.Epoch)
	})
}
