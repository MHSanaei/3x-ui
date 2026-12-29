package service

import (
	"context"
	"errors"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

var ErrMoveReservationExpired = errors.New("inbound move reservation was created before the panel restarted")

// reconcileDisabledMoveAuthority is used only by explicit recovery and abort.
// Each participant reconciles its own ledger before the coordinator rotates
// its job. A lost reply can be retried against the same operation.
func reconcileDisabledMoveAuthority(ctx context.Context, db *gorm.DB, job *model.InboundMoveJob, guid string) error {
	unstarted := job.Phase == inboundmove.Reserved && job.CoordinatorIncarnation != inboundmove.CurrentIncarnation()
	if !job.KeepDisabled || job.ActiveInboundID == nil ||
		(!unstarted && job.Phase != inboundmove.RecoveryRequired && job.Phase != inboundmove.Aborting) {
		return inboundmove.ErrInvalidPhase
	}
	var checkpoints []model.InboundMoveCheckpoint
	if err := db.WithContext(ctx).Where("operation_id = ?", job.OperationID).Find(&checkpoints).Error; err != nil {
		return err
	}
	if unstarted && (job.PendingStep != "" || job.StepDispatchUntil != 0 || len(checkpoints) != 0) {
		return inboundmove.ErrPeerRecovery
	}
	for _, checkpoint := range checkpoints {
		if checkpoint.Epoch != job.Epoch || checkpoint.EvidenceDigest != job.SnapshotDigest {
			return inboundmove.ErrIdentityMismatch
		}
	}
	source, err := reconcileDisabledMovePeer(ctx, db, *job, guid, inboundmove.Source, checkpoints)
	if err != nil {
		return err
	}
	destination, err := reconcileDisabledMovePeer(ctx, db, *job, guid, inboundmove.Destination, checkpoints)
	if err != nil {
		return err
	}
	if job.CoordinatorIncarnation == inboundmove.CurrentIncarnation() &&
		job.SourceBinding.Incarnation == source && job.DestinationBinding.Incarnation == destination {
		return nil
	}
	if err := submitTrafficWrite(func() error {
		return inboundmove.CommitCoordinatorRebind(ctx, db, job, source, destination)
	}); err != nil {
		return err
	}
	return db.WithContext(ctx).Where("operation_id = ? AND id = ?", job.OperationID, job.Epoch).Take(job).Error
}

func reconcileDisabledMovePeer(ctx context.Context, db *gorm.DB, job model.InboundMoveJob, guid, role string, checkpoints []model.InboundMoveCheckpoint) (string, error) {
	id, peerGUID, binding := job.SourceNodeID, job.SourceNodeGUID, job.SourceBinding
	if role == inboundmove.Destination {
		id, peerGUID, binding = job.DestinationNodeID, job.DestinationNodeGUID, job.DestinationBinding
	}
	if id == 0 {
		return binding.Incarnation, nil
	}
	var node model.Node
	if err := db.WithContext(ctx).Where("guid = ? AND enable = ?", peerGUID, true).Take(&node, id).Error; err != nil {
		return "", err
	}
	remote, err := runtime.GetManager().RemoteFor(&node)
	if err != nil {
		return "", err
	}
	identity, err := remote.IdentifyInboundMovePeer(ctx)
	if err != nil {
		return "", err
	}
	status, err := remote.ReadInboundMoveRecovery(ctx, runtime.InboundMovePeerRecoveryRequest{
		Peer: identity, CoordinatorGUID: guid, InboundID: job.InboundID,
	})
	if err != nil {
		return "", err
	}
	evidence := status.Evidence
	current := inboundmove.CurrentIncarnation()
	if evidence.HighWaterEpoch > job.Epoch || current == "" {
		return "", inboundmove.ErrPeerRecovery
	}
	if current == job.CoordinatorIncarnation && identity.Incarnation == binding.Incarnation &&
		evidence.CoordinatorIncarnation == current && !evidence.RecoveryRequired {
		return binding.Incarnation, nil
	}
	proof := inboundmove.RebindProof{
		PreviousCoordinator: evidence.CoordinatorIncarnation,
		PreviousParticipant: evidence.ParticipantIncarnation,
		SourceDigest:        job.SourceBinding.ConfigDigest, DestinationDigest: job.DestinationBinding.ConfigDigest,
		Aborting: job.Phase == inboundmove.Aborting, Unstarted: job.Phase == inboundmove.Reserved,
		Pending: moveRecoveryPeerStep(job, role, inboundmove.Step(job.PendingStep)),
	}
	for _, checkpoint := range checkpoints {
		switch step := moveRecoveryPeerStep(job, role, inboundmove.Step(checkpoint.Step)); step {
		case "":
		case inboundmove.ReserveSource, inboundmove.ReserveDestination:
			proof.Reserved = true
		default:
			proof.Required = append(proof.Required, step)
		}
	}
	_, err = remote.ApplyInboundMovePeer(ctx, runtime.InboundMovePeerRequest{
		Peer: identity, CoordinatorGUID: guid, CoordinatorIncarnation: current,
		OperationID: job.OperationID, Epoch: job.Epoch, InboundID: job.InboundID, Role: role,
		Resource: binding.Resource, ExpectedLocalID: binding.InboundID, SnapshotDigest: job.SnapshotDigest,
		KeepDisabled: true, Rebind: &proof,
	})
	return identity.Incarnation, err
}

func moveRecoveryPeerStep(job model.InboundMoveJob, role string, step inboundmove.Step) inboundmove.Step {
	switch step {
	case "", inboundmove.FinalizeOwnership:
		return ""
	case inboundmove.AbortSource, inboundmove.AbortDestination:
		if (step == inboundmove.AbortSource && role == inboundmove.Source) ||
			(step == inboundmove.AbortDestination && role == inboundmove.Destination) {
			return inboundmove.AbortBeforeCutover
		}
		return ""
	default:
		_, _, _, owner := moveStepHost(job, step)
		if owner == role {
			return step
		}
		return ""
	}
}

// RebindInboundMoveParticipant compares live state without changing the runtime.
// The participant mutex keeps move effects serialized across the runtime read
// and the later atomic comparison of the database ledger.
func RebindInboundMoveParticipant(ctx context.Context, p inboundmove.ParticipantRequest, proof inboundmove.RebindProof) error {
	moveParticipantRuntimeMu.Lock()
	defer moveParticipantRuntimeMu.Unlock()
	tag, ok := strings.CutPrefix(p.Resource, "tag:")
	if !ok || tag == "" {
		return inboundmove.ErrInvalidPlan
	}
	db := database.GetDB()
	// A reserve refusal can leave an unrelated inbound with the target tag.
	// Check the live listener only for a copy recorded by this operation.
	var staged bool
	if p.Role == inboundmove.Destination {
		var count int64
		if err := db.WithContext(ctx).Model(&model.InboundMoveParticipant{}).
			Where("operation_id = ? AND role = ? AND coordinator_guid = ? AND epoch = ? AND resource = ? AND local_inbound_id > 0 AND active_resource IS NOT NULL",
				p.OperationID, p.Role, p.CoordinatorGUID, p.Epoch, p.Resource).Count(&count).Error; err != nil {
			return err
		}
		staged = count != 0
	}
	if staged || slices.Contains(proof.Required, inboundmove.QuiesceSource) {
		if err := checkMoveSourceListener(ctx, tag, false); err != nil {
			return err
		}
	}
	return submitTrafficWrite(func() error {
		return inboundmove.RebindParticipant(ctx, db, p, proof, func(tx *gorm.DB, receipt model.InboundMoveParticipant, actions []model.InboundMoveParticipantAction) error {
			return checkMoveRebindState(tx, p, proof, receipt, actions)
		})
	})
}

func checkMoveRebindState(tx *gorm.DB, p inboundmove.ParticipantRequest, proof inboundmove.RebindProof, receipt model.InboundMoveParticipant, actions []model.InboundMoveParticipantAction) error {
	has := func(step inboundmove.Step) bool {
		return slices.ContainsFunc(actions, func(action model.InboundMoveParticipantAction) bool {
			return action.Step == string(step)
		})
	}
	if has(inboundmove.CleanupSource) || (p.Role == inboundmove.Destination && has(inboundmove.AbortBeforeCutover)) {
		var remaining int64
		if err := tx.Model(&model.Inbound{}).Where("id = ?", receipt.LocalInboundID).Count(&remaining).Error; err != nil {
			return err
		}
		if remaining != 0 {
			return inboundmove.ErrPeerRecovery
		}
		return nil
	}
	if p.Role == inboundmove.Destination && !has(inboundmove.StageDestination) {
		if receipt.LocalInboundID != 0 {
			return inboundmove.ErrPeerRecovery
		}
		return nil
	}
	var row model.Inbound
	if err := tx.Take(&row, receipt.LocalInboundID).Error; err != nil {
		return err
	}
	if receipt.LocalInboundID <= 0 || row.NodeID != nil || "tag:"+row.Tag != p.Resource || !moveSupportsProtocol(row.Protocol) {
		return inboundmove.ErrIdentityMismatch
	}
	if (p.Role == inboundmove.Destination || has(inboundmove.QuiesceSource)) && row.Enable {
		return inboundmove.ErrPeerRecovery
	}
	if p.Role == inboundmove.Source && has(inboundmove.CaptureSource) && !proof.Aborting {
		return verifyMoveSourceConfig(tx, &row, proof.SourceDigest)
	}
	if p.Role == inboundmove.Destination && receipt.ActiveResource != nil {
		if proof.DestinationDigest == "" {
			return inboundmove.ErrPeerRecovery
		}
		if err := verifyMoveSourceConfig(tx, &row, proof.DestinationDigest); err != nil {
			return errors.Join(inboundmove.ErrPeerRecovery, err)
		}
		if proof.Aborting {
			return nil // The copy is only deleted.
		}
		// What it brings from its own server was judged when it was staged and validated.
		return checkMoveFits(tx, &row)
	}
	return nil
}
