package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

const (
	inboundMoveCredentialKey = "inbound_move_peer_credential"
	// MaxMovePeerBodyBytes matches bindMovePeerBody's staging cap for apply and preflight.
	MaxMovePeerBodyBytes = wirecodec.MaxMovePeerDecodedBytes
)

// registerInboundMovePeerRoutes authorizes only enrolled node credentials for mutations.
func (a *APIController) registerInboundMovePeerRoutes(parent *gin.RouterGroup) {
	peer := parent.Group(runtime.InboundMovePeerPath, a.checkAPIAuth, checkInboundMovePeerAuth)
	standardEnvelope := middleware.ConfigEnvelopeMiddleware(a.nodeCaps)
	largeEnvelope := middleware.ConfigEnvelopeMiddlewareWithLimit(MaxMovePeerBodyBytes, a.nodeCaps)
	peer.GET("/identity", standardEnvelope, a.inboundMovePeerIdentity)
	peer.POST("/reserve", standardEnvelope, a.reserveInboundMovePeer)
	peer.POST("/status", standardEnvelope, a.readInboundMovePeerStatus)
	peer.POST("/apply", largeEnvelope, a.applyInboundMovePeerStep)
	peer.POST("/preflight", largeEnvelope, a.checkInboundMovePeer)
	peer.POST("/enroll", standardEnvelope, a.enrollInboundMovePeer)
	peer.POST("/recoveryStatus", standardEnvelope, a.readInboundMovePeerRecovery)
}

func moveBearerFingerprint(token string) string {
	digest := sha256.Sum256([]byte("inbound-move-bearer\x00" + token))
	return hex.EncodeToString(digest[:])
}

func isMovePeerScope(scope string) bool {
	return scope == model.ApiScopeNodeSync || scope == model.ApiScopeNodeAdmin
}

func checkInboundMovePeerAuth(c *gin.Context) {
	if !c.GetBool("api_authed") || !isMovePeerScope(c.GetString("api_token_scope")) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	if tls := c.Request.TLS; tls != nil && len(tls.VerifiedChains) > 0 && len(tls.VerifiedChains[0]) > 0 {
		leaf := tls.VerifiedChains[0][0]
		if leaf != nil && len(leaf.RawSubjectPublicKeyInfo) != 0 {
			key := append([]byte("inbound-move-mtls\x00"), leaf.RawSubjectPublicKeyInfo...)
			digest := sha256.Sum256(key)
			c.Set(inboundMoveCredentialKey, hex.EncodeToString(digest[:]))
		}
	}
	if c.GetString(inboundMoveCredentialKey) == "" {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	end, ok := service.BeginDatabaseWork()
	if !ok {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	defer end()
	c.Next()
}

func (a *APIController) localMovePeer() (runtime.InboundMovePeerIdentity, error) {
	guid, err := a.settingService.GetPanelGuid()
	return runtime.InboundMovePeerIdentity{
		Version: runtime.InboundMovePeerVersion, GUID: guid, Incarnation: inboundmove.CurrentIncarnation(),
	}, err
}

func (a *APIController) inboundMovePeerIdentity(c *gin.Context) {
	peer, err := a.localMovePeer()
	if err != nil {
		writeMovePeerError(c, err)
		return
	}
	if wantsProtobufResponse(c) {
		writeProtoEnvelope(c, http.StatusOK, &nodepb.Envelope{
			Success: true,
			Obj: &nodepb.Envelope_MovePeerIdentity{
				MovePeerIdentity: runtime.MovePeerIdentityToProto(peer),
			},
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "obj": peer})
}

func (a *APIController) reserveInboundMovePeer(c *gin.Context) {
	a.serveInboundMovePeer(c, "reserve")
}

func (a *APIController) readInboundMovePeerStatus(c *gin.Context) {
	a.serveInboundMovePeer(c, "status")
}

func (a *APIController) applyInboundMovePeerStep(c *gin.Context) {
	a.serveInboundMovePeer(c, "apply")
}

func (a *APIController) checkInboundMovePeer(c *gin.Context) {
	a.serveInboundMovePeer(c, "preflight")
}

func (a *APIController) enrollInboundMovePeer(c *gin.Context) {
	if c.GetString("api_token_scope") != model.ApiScopeNodeAdmin {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	a.serveInboundMovePeer(c, "enroll")
}

func (a *APIController) readInboundMovePeerRecovery(c *gin.Context) {
	var req runtime.InboundMovePeerRecoveryRequest
	if err := bindMovePeerBody(c, &req); err != nil {
		writeMovePeerError(c, err)
		return
	}
	peer, err := a.localMovePeer()
	if err != nil {
		writeMovePeerError(c, err)
		return
	}
	if req.Peer != peer {
		writeMovePeerError(c, inboundmove.ErrPeerRecovery)
		return
	}
	evidence, err := inboundmove.ReadPeerRecoveryEvidence(
		c.Request.Context(), database.GetDB(), req.CoordinatorGUID, c.GetString(inboundMoveCredentialKey), req.InboundID,
	)
	if err != nil {
		writeMovePeerError(c, err)
		return
	}
	resp := runtime.InboundMovePeerRecoveryStatus{Peer: peer, Evidence: evidence}
	if wantsProtobufResponse(c) {
		writeProtoEnvelope(c, http.StatusOK, &nodepb.Envelope{
			Success: true,
			Obj: &nodepb.Envelope_MovePeerRecovery{
				MovePeerRecovery: runtime.MovePeerRecoveryStatusToProto(resp),
			},
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "obj": resp})
}

func bindMovePeerBody(c *gin.Context, req any) error {
	limit := int64(4096)
	if strings.HasSuffix(c.FullPath(), runtime.InboundMovePeerPath+"/apply") ||
		strings.HasSuffix(c.FullPath(), runtime.InboundMovePeerPath+"/preflight") {
		limit = MaxMovePeerBodyBytes
	}
	if isProtobufRequest(c) {
		switch dst := req.(type) {
		case *runtime.InboundMovePeerRequest:
			var pb nodepb.InboundMovePeerRequest
			if err := readProtoBody(c, limit, &pb, func(raw []byte) error {
				// The recovery proof names steps from the fixed move workflow.
				const maxRebindSteps = 64
				return nodepb.ValidateMoveRebindBounds(raw, maxRebindSteps)
			}); err != nil || len(pb.ProtoReflect().GetUnknown()) > 0 {
				return inboundmove.ErrInvalidPlan
			}
			*dst = runtime.MovePeerRequestFromProto(&pb)
			return nil
		case *runtime.InboundMovePeerRecoveryRequest:
			var pb nodepb.InboundMovePeerRecoveryRequest
			if err := readProtoBody(c, limit, &pb, nil); err != nil || len(pb.ProtoReflect().GetUnknown()) > 0 {
				return inboundmove.ErrInvalidPlan
			}
			*dst = runtime.MovePeerRecoveryRequestFromProto(&pb)
			return nil
		default:
			return inboundmove.ErrInvalidPlan
		}
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(req); err != nil || decoder.Decode(new(any)) != io.EOF {
		return inboundmove.ErrInvalidPlan
	}
	return nil
}

func writeMovePeerStatus(c *gin.Context, status runtime.InboundMovePeerStatus) {
	if wantsProtobufResponse(c) {
		writeProtoEnvelope(c, http.StatusOK, &nodepb.Envelope{
			Success: true,
			Obj: &nodepb.Envelope_MovePeerStatus{
				MovePeerStatus: runtime.MovePeerStatusToProto(status),
			},
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "obj": status})
}

func (a *APIController) serveInboundMovePeer(c *gin.Context, mode string) {
	var req runtime.InboundMovePeerRequest
	if err := bindMovePeerBody(c, &req); err != nil ||
		(mode == "reserve" && (req.Step != "" || req.RequestDigest != "")) ||
		(mode != "apply" && mode != "preflight" && len(req.Stage) > 0) ||
		(mode != "apply" && req.RecoverRuntime) ||
		(req.AllowUnreservedAbort && (mode != "apply" || req.Step != string(inboundmove.AbortBeforeCutover))) ||
		(req.Rebind != nil && (mode != "apply" || req.Step != "" || req.RequestDigest != "" || len(req.Stage) != 0 || req.RecoverRuntime)) {
		writeMovePeerError(c, inboundmove.ErrInvalidPlan)
		return
	}
	peer, err := a.localMovePeer()
	if err != nil {
		writeMovePeerError(c, err)
		return
	}
	if req.Peer != peer {
		writeMovePeerError(c, inboundmove.ErrPeerRecovery)
		return
	}
	p := inboundmove.ParticipantRequest{
		OperationID: req.OperationID, CoordinatorGUID: req.CoordinatorGUID, Epoch: req.Epoch,
		InboundID: req.InboundID, Role: req.Role, Resource: req.Resource, SnapshotDigest: req.SnapshotDigest, KeepDisabled: req.KeepDisabled,
		ExpectedLocalID: req.ExpectedLocalID,
		Authority: model.InboundMoveAuthority{
			CoordinatorIncarnation: req.CoordinatorIncarnation, ParticipantIncarnation: peer.Incarnation,
			CredentialDigest: c.GetString(inboundMoveCredentialKey),
		},
	}
	ctx, db := c.Request.Context(), database.GetDB()
	if req.Rebind != nil {
		if err := service.RebindInboundMoveParticipant(ctx, p, *req.Rebind); err != nil {
			writeMovePeerError(c, err)
			return
		}
		writeMovePeerStatus(c, runtime.InboundMovePeerStatus{
			Peer: peer, OperationID: p.OperationID, Epoch: p.Epoch, InboundID: p.InboundID, Role: p.Role,
			Resource: p.Resource, SnapshotDigest: p.SnapshotDigest, KeepDisabled: p.KeepDisabled,
		})
		return
	}
	if mode == "enroll" {
		err := inboundmove.EnrollPeer(ctx, db, req.CoordinatorGUID, p.Authority)
		if errors.Is(err, inboundmove.ErrIdentityMismatch) {
			err = inboundmove.RefreshIdlePeerEnrollment(ctx, db, req.CoordinatorGUID, p.Authority)
		}
		if err != nil {
			writeMovePeerError(c, err)
			return
		}
		writeMovePeerStatus(c, runtime.InboundMovePeerStatus{Peer: peer})
		return
	}
	if err := inboundmove.ObservePeer(ctx, db, req.CoordinatorGUID, p.Authority); err != nil {
		writeMovePeerError(c, err)
		return
	}
	var receipt model.InboundMoveParticipant
	var action model.InboundMoveParticipantAction
	intent := inboundmove.ParticipantIntent{
		Participant: p, Step: inboundmove.Step(req.Step), RequestDigest: req.RequestDigest, AllowUnreservedAbort: req.AllowUnreservedAbort,
	}
	switch mode {
	case "preflight":
		payload, parseErr := parseMoveStepPayload(req)
		if parseErr != nil {
			writeMovePeerError(c, parseErr)
			return
		}
		if err := service.CheckInboundMoveParticipant(ctx, p, payload, req.RequestDigest); err != nil {
			writeMovePeerError(c, err)
			return
		}
		writeMovePeerStatus(c, runtime.InboundMovePeerStatus{
			Peer: peer, OperationID: req.OperationID, InboundID: req.InboundID, Epoch: req.Epoch, Role: req.Role,
			Resource: req.Resource, SnapshotDigest: req.SnapshotDigest, KeepDisabled: req.KeepDisabled,
			Step: req.Step, RequestDigest: req.RequestDigest,
		})
		return
	case "reserve":
		if req.KeepDisabled {
			receipt, err = service.ReserveInboundMoveParticipant(ctx, p)
		} else {
			receipt, err = inboundmove.ReserveParticipant(ctx, db, p)
		}
	case "apply":
		payload, parseErr := parseMoveStepPayload(req)
		if parseErr != nil {
			writeMovePeerError(c, parseErr)
			return
		}
		receipt, action, err = service.ApplyInboundMoveParticipant(ctx, intent, payload, req.RecoverRuntime)
	case "status":
		receipt, action, err = inboundmove.ReadPeerStepStatus(ctx, db, intent)
	}
	if err != nil {
		writeMovePeerError(c, err)
		return
	}
	writeMovePeerStatus(c, runtime.InboundMovePeerStatus{
		Peer: peer, OperationID: receipt.OperationID, Epoch: receipt.Epoch, InboundID: receipt.InboundID,
		Role: receipt.Role, Resource: receipt.Resource, SnapshotDigest: receipt.SnapshotDigest, KeepDisabled: receipt.KeepDisabled,
		Step: action.Step, RequestDigest: action.RequestDigest, EvidenceDigest: action.ResultDigest, Active: receipt.ActiveResource != nil,
		LocalInboundID: receipt.LocalInboundID,
	})
}

func parseMoveStepPayload(req runtime.InboundMovePeerRequest) (*service.MoveStagePayload, error) {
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
	var stage service.MoveStagePayload
	if err := json.Unmarshal(req.Stage, &stage); err != nil {
		return nil, inboundmove.ErrInvalidPlan
	}
	return &stage, nil
}

func writeMovePeerError(c *gin.Context, err error) {
	code, message := http.StatusInternalServerError, "inbound move participant error"
	switch {
	case errors.Is(err, inboundmove.ErrSourceStateChanged):
		code, message = http.StatusPreconditionFailed, "inbound move source no longer matches the preview"
	case errors.Is(err, inboundmove.ErrInvalidPlan):
		code, message = http.StatusBadRequest, "invalid inbound move request"
	case errors.Is(err, inboundmove.ErrIdentityMismatch):
		code, message = http.StatusForbidden, "inbound move binding rejected"
	case errors.Is(err, inboundmove.ErrPeerRecovery), errors.Is(err, inboundmove.ErrReserved), errors.Is(err, inboundmove.ErrStaleEpoch),
		errors.Is(err, inboundmove.ErrInvalidPhase), errors.Is(err, inboundmove.ErrActionUncertain), errors.Is(err, service.ErrMoveDestinationConflict):
		code, message = http.StatusConflict, "inbound move requires reconciliation"
	case errors.Is(err, gorm.ErrRecordNotFound):
		code, message = http.StatusNotFound, "inbound move receipt not found"
	}
	if wantsProtobufResponse(c) {
		writeProtoEnvelope(c, code, &nodepb.Envelope{Success: false, Msg: message})
		return
	}
	c.JSON(code, gin.H{"success": false, "msg": message})
}
