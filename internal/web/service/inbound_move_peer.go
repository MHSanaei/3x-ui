package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// The calls a move coordinator makes on this panel while it takes part in a move.
const (
	MovePeerReserve   = "reserve"
	MovePeerStatus    = "status"
	MovePeerApply     = "apply"
	MovePeerPreflight = "preflight"
	MovePeerEnroll    = "enroll"
)

func LocalInboundMovePeer() (runtime.InboundMovePeerIdentity, error) {
	guid, err := (&SettingService{}).GetPanelGuid()
	return runtime.InboundMovePeerIdentity{
		Version: runtime.InboundMovePeerVersion, GUID: guid, Incarnation: inboundmove.CurrentIncarnation(),
	}, err
}

// addressedMovePeer refuses a call meant for another panel or for an earlier database of this one.
func addressedMovePeer(addressed runtime.InboundMovePeerIdentity) (runtime.InboundMovePeerIdentity, error) {
	peer, err := LocalInboundMovePeer()
	if err == nil && addressed != peer {
		err = inboundmove.ErrPeerRecovery
	}
	return peer, err
}

// ReadInboundMovePeerRecovery answers with what this panel recorded for one inbound;
// credential is the digest the caller proved with its connection.
func ReadInboundMovePeerRecovery(ctx context.Context, req runtime.InboundMovePeerRecoveryRequest, credential string) (runtime.InboundMovePeerRecoveryStatus, error) {
	var status runtime.InboundMovePeerRecoveryStatus
	peer, err := addressedMovePeer(req.Peer)
	if err != nil {
		return status, err
	}
	evidence, err := inboundmove.ReadPeerRecoveryEvidence(ctx, database.GetDB(), req.CoordinatorGUID, credential, req.InboundID)
	if err != nil {
		return status, err
	}
	return runtime.InboundMovePeerRecoveryStatus{Peer: peer, Evidence: evidence}, nil
}

func validMovePeerCall(mode string, req runtime.InboundMovePeerRequest) bool {
	if mode == MovePeerReserve && (req.Step != "" || req.RequestDigest != "") {
		return false
	}
	if mode == MovePeerApply {
		return (!req.AllowUnreservedAbort || req.Step == string(inboundmove.AbortBeforeCutover)) &&
			(req.Rebind == nil || (req.Step == "" && req.RequestDigest == "" && len(req.Stage) == 0 && !req.RecoverRuntime))
	}
	return !req.RecoverRuntime && !req.AllowUnreservedAbort && req.Rebind == nil &&
		(mode == MovePeerPreflight || len(req.Stage) == 0)
}

// ServeInboundMovePeer runs one coordinator call on this panel; credential is the digest
// the caller proved with its connection.
func ServeInboundMovePeer(ctx context.Context, mode string, req runtime.InboundMovePeerRequest, credential string) (runtime.InboundMovePeerStatus, error) {
	var none runtime.InboundMovePeerStatus
	if !validMovePeerCall(mode, req) {
		return none, inboundmove.ErrInvalidPlan
	}
	peer, err := addressedMovePeer(req.Peer)
	if err != nil {
		return none, err
	}
	p := inboundmove.ParticipantRequest{
		OperationID: req.OperationID, CoordinatorGUID: req.CoordinatorGUID, Epoch: req.Epoch,
		InboundID: req.InboundID, Role: req.Role, Resource: req.Resource, SnapshotDigest: req.SnapshotDigest, KeepDisabled: req.KeepDisabled,
		ExpectedLocalID: req.ExpectedLocalID,
		Authority: model.InboundMoveAuthority{
			CoordinatorIncarnation: req.CoordinatorIncarnation, ParticipantIncarnation: peer.Incarnation,
			CredentialDigest: credential,
		},
	}
	// What a call without its own receipt answers with.
	echo := runtime.InboundMovePeerStatus{
		Peer: peer, OperationID: p.OperationID, Epoch: p.Epoch, InboundID: p.InboundID, Role: p.Role,
		Resource: p.Resource, SnapshotDigest: p.SnapshotDigest, KeepDisabled: p.KeepDisabled,
	}
	if req.Rebind != nil {
		return echo, RebindInboundMoveParticipant(ctx, p, *req.Rebind)
	}
	if mode == MovePeerApply && req.Step == string(inboundmove.AbandonMove) {
		receipt, err := releaseAbandonedMoveParticipant(ctx, p)
		echo.Step, echo.RequestDigest, echo.EvidenceDigest = req.Step, req.RequestDigest, req.RequestDigest
		echo.LocalInboundID = receipt.LocalInboundID
		return echo, err
	}
	db := database.GetDB()
	if mode == MovePeerEnroll {
		err := inboundmove.EnrollPeer(ctx, db, req.CoordinatorGUID, p.Authority)
		if errors.Is(err, inboundmove.ErrIdentityMismatch) {
			err = inboundmove.RefreshIdlePeerEnrollment(ctx, db, req.CoordinatorGUID, p.Authority)
		}
		return runtime.InboundMovePeerStatus{Peer: peer}, err
	}
	if err := inboundmove.ObservePeer(ctx, db, req.CoordinatorGUID, p.Authority); err != nil {
		return none, err
	}
	var payload *MoveStagePayload
	// A status call names the staged step without sending the payload again.
	if mode == MovePeerPreflight || mode == MovePeerApply {
		if payload, err = parseMoveStepPayload(req); err != nil {
			return none, err
		}
	}
	var receipt model.InboundMoveParticipant
	var action model.InboundMoveParticipantAction
	intent := inboundmove.ParticipantIntent{
		Participant: p, Step: inboundmove.Step(req.Step), RequestDigest: req.RequestDigest, AllowUnreservedAbort: req.AllowUnreservedAbort,
	}
	switch mode {
	case MovePeerPreflight:
		echo.Step, echo.RequestDigest = req.Step, req.RequestDigest
		return echo, CheckInboundMoveParticipant(ctx, p, payload, req.RequestDigest)
	case MovePeerReserve:
		if req.KeepDisabled {
			receipt, err = ReserveInboundMoveParticipant(ctx, p)
		} else {
			receipt, err = inboundmove.ReserveParticipant(ctx, db, p)
		}
	case MovePeerApply:
		receipt, action, err = ApplyInboundMoveParticipant(ctx, intent, payload, req.RecoverRuntime)
	case MovePeerStatus:
		receipt, action, err = inboundmove.ReadPeerStepStatus(ctx, db, intent)
	default:
		err = inboundmove.ErrInvalidPlan
	}
	if err != nil {
		return none, err
	}
	return runtime.InboundMovePeerStatus{
		Peer: peer, OperationID: receipt.OperationID, Epoch: receipt.Epoch, InboundID: receipt.InboundID,
		Role: receipt.Role, Resource: receipt.Resource, SnapshotDigest: receipt.SnapshotDigest, KeepDisabled: receipt.KeepDisabled,
		Step: action.Step, RequestDigest: action.RequestDigest, EvidenceDigest: action.ResultDigest, Active: receipt.ActiveResource != nil,
		LocalInboundID: receipt.LocalInboundID,
	}, nil
}

func parseMoveStepPayload(req runtime.InboundMovePeerRequest) (*MoveStagePayload, error) {
	if req.Step != string(inboundmove.StageDestination) {
		if len(req.Stage) != 0 {
			return nil, inboundmove.ErrInvalidPlan
		}
		return nil, nil
	}
	digest := sha256.Sum256(req.Stage)
	if hex.EncodeToString(digest[:]) != req.RequestDigest {
		return nil, inboundmove.ErrIdentityMismatch
	}
	var stage MoveStagePayload
	if err := json.Unmarshal(req.Stage, &stage); err != nil {
		return nil, inboundmove.ErrInvalidPlan
	}
	return &stage, nil
}
