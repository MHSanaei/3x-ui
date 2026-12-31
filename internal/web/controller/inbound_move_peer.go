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
	standardEnvelope := middleware.ConfigEnvelopeMiddleware()
	largeEnvelope := middleware.ConfigEnvelopeMiddlewareWithLimit(MaxMovePeerBodyBytes)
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

func (a *APIController) inboundMovePeerIdentity(c *gin.Context) {
	peer, err := service.LocalInboundMovePeer()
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
	serveInboundMovePeer(c, service.MovePeerReserve)
}

func (a *APIController) readInboundMovePeerStatus(c *gin.Context) {
	serveInboundMovePeer(c, service.MovePeerStatus)
}

func (a *APIController) applyInboundMovePeerStep(c *gin.Context) {
	serveInboundMovePeer(c, service.MovePeerApply)
}

func (a *APIController) checkInboundMovePeer(c *gin.Context) {
	serveInboundMovePeer(c, service.MovePeerPreflight)
}

func (a *APIController) enrollInboundMovePeer(c *gin.Context) {
	if c.GetString("api_token_scope") != model.ApiScopeNodeAdmin {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	serveInboundMovePeer(c, service.MovePeerEnroll)
}

func (a *APIController) readInboundMovePeerRecovery(c *gin.Context) {
	var req runtime.InboundMovePeerRecoveryRequest
	if err := bindMovePeerBody(c, &req); err != nil {
		writeMovePeerError(c, err)
		return
	}
	resp, err := service.ReadInboundMovePeerRecovery(c.Request.Context(), req, c.GetString(inboundMoveCredentialKey))
	if err != nil {
		writeMovePeerError(c, err)
		return
	}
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

func serveInboundMovePeer(c *gin.Context, mode string) {
	var req runtime.InboundMovePeerRequest
	if err := bindMovePeerBody(c, &req); err != nil {
		writeMovePeerError(c, inboundmove.ErrInvalidPlan)
		return
	}
	status, err := service.ServeInboundMovePeer(c.Request.Context(), mode, req, c.GetString(inboundMoveCredentialKey))
	if err != nil {
		writeMovePeerError(c, err)
		return
	}
	writeMovePeerStatus(c, status)
}

func writeMovePeerError(c *gin.Context, err error) {
	code, message := http.StatusInternalServerError, "inbound move participant error"
	switch {
	case errors.Is(err, inboundmove.ErrSourceStateChanged):
		code, message = http.StatusPreconditionFailed, "inbound move source no longer matches the preview"
	case errors.Is(err, inboundmove.ErrHostBoundSetting):
		code, message = http.StatusUnprocessableEntity, inboundmove.ErrHostBoundSetting.Error()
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
