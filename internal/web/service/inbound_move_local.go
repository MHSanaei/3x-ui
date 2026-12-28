package service

import (
	"context"
	"errors"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// QuiesceLocalInboundMoveSource stops new connections after the coordinator
// has committed the disabled state. The destination will stay disabled.
func (s *XrayService) QuiesceLocalInboundMoveSource(ctx context.Context, operationID string, epoch int64) error {
	return s.checkLocalInboundMoveSource(ctx, operationID, epoch, true, false)
}

func (s *XrayService) verifyLocalInboundMoveSourceDisabled(ctx context.Context, operationID string, epoch int64) error {
	return s.checkLocalInboundMoveSource(ctx, operationID, epoch, false, false)
}

// recoverLocalInboundMoveSource is only called after the explicit recovery
// path has revalidated the destination and committed the fenced disabled state.
func (s *XrayService) recoverLocalInboundMoveSource(ctx context.Context, operationID string, epoch int64) error {
	return s.checkLocalInboundMoveSource(ctx, operationID, epoch, true, true)
}

func (s *XrayService) checkLocalInboundMoveSource(ctx context.Context, operationID string, epoch int64, detach, recovering bool) error {
	end, ok := BeginDatabaseWork()
	if !ok {
		return ErrDatabaseRestoring
	}
	defer end()
	db := database.GetDB().WithContext(ctx)
	var job model.InboundMoveJob
	if err := db.Where("operation_id = ?", operationID).Take(&job).Error; err != nil {
		return err
	}
	if job.Epoch != epoch {
		return inboundmove.ErrIdentityMismatch
	}
	if !job.KeepDisabled || job.SourceNodeID != 0 ||
		job.ActiveInboundID == nil || *job.ActiveInboundID != job.InboundID ||
		job.PendingStep != string(inboundmove.QuiesceSource) || job.StepDispatchUntil == 0 {
		return inboundmove.ErrInvalidPhase
	}
	if (recovering && job.Phase != inboundmove.RecoveryRequired) || (!recovering && job.Phase != inboundmove.Executing && (detach || job.Phase != inboundmove.RecoveryRequired)) {
		return inboundmove.ErrInvalidPhase
	}
	if job.CoordinatorIncarnation != "" && job.CoordinatorIncarnation != inboundmove.CurrentIncarnation() {
		return inboundmove.ErrPeerRecovery
	}
	var inbound model.Inbound
	if err := db.Select("id", "tag", "node_id", "enable", "protocol").Take(&inbound, job.InboundID).Error; err != nil {
		return err
	}
	if inbound.NodeID != nil || inbound.Tag != job.InboundTag || inbound.Enable {
		return inboundmove.ErrIdentityMismatch
	}
	switch inbound.Protocol {
	case model.MTProto, model.TUIC, model.AmneziaWG, model.Tsubasa:
		return xray.ErrInboundDrainUnsupported
	}
	return checkMoveSourceListener(ctx, inbound.Tag, detach)
}

func checkMoveSourceListener(ctx context.Context, tag string, detach bool) error {
	lock.Lock()
	defer lock.Unlock()
	process := currentXrayProcess()
	if process == nil || !process.IsRunning() {
		return ErrXrayNotRunning
	}
	var api xray.XrayAPI
	if err := api.Init(process.GetAPIPort()); err != nil {
		return err
	}
	defer api.Close()
	if err := api.CheckInboundUnregistered(ctx, tag); detach && errors.Is(err, xray.ErrInboundStillListening) {
		if err := api.DelInboundContext(ctx, tag); err != nil {
			return err
		}
		if err := api.CheckInboundUnregistered(ctx, tag); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if !process.IsRunning() {
		return ErrXrayNotRunning
	}
	if detach {
		process.DropInbound(tag)
	}
	return nil
}
