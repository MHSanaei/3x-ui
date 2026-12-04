package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

const inboundMoveCredentialKey = "inbound_move_peer_credential"

// registerInboundMovePeerRoutes is the node-to-node contract. The panel
// enables it once the complete participant runtime and its fences are wired.
func (a *APIController) registerInboundMovePeerRoutes(parent *gin.RouterGroup) {
	peer := parent.Group(runtime.InboundMovePeerPath, a.checkAPIAuth, checkInboundMovePeerAuth)
	peer.GET("/identity", a.inboundMovePeerIdentity)
	peer.POST("/reserve", a.reserveInboundMovePeer)
	peer.POST("/status", a.readInboundMovePeerStatus)
	peer.POST("/recoveryStatus", a.readInboundMovePeerRecovery)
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
	c.JSON(http.StatusOK, gin.H{"success": true, "obj": peer})
}

func (a *APIController) reserveInboundMovePeer(c *gin.Context) {
	a.serveInboundMovePeer(c, true)
}

func (a *APIController) readInboundMovePeerStatus(c *gin.Context) {
	a.serveInboundMovePeer(c, false)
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
	c.JSON(http.StatusOK, gin.H{"success": true, "obj": runtime.InboundMovePeerRecoveryStatus{Peer: peer, Evidence: evidence}})
}

func bindMovePeerBody(c *gin.Context, req any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(req); err != nil || decoder.Decode(new(any)) != io.EOF {
		return inboundmove.ErrInvalidPlan
	}
	return nil
}

func (a *APIController) serveInboundMovePeer(c *gin.Context, reserve bool) {
	var req runtime.InboundMovePeerRequest
	if err := bindMovePeerBody(c, &req); err != nil ||
		(reserve && (req.Step != "" || req.RequestDigest != "")) {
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
		Authority: model.InboundMoveAuthority{
			CoordinatorIncarnation: req.CoordinatorIncarnation, ParticipantIncarnation: peer.Incarnation,
			CredentialDigest: c.GetString(inboundMoveCredentialKey),
		},
	}
	ctx, db := c.Request.Context(), database.GetDB()
	if err := inboundmove.ObservePeer(ctx, db, req.CoordinatorGUID, p.Authority); err != nil {
		writeMovePeerError(c, err)
		return
	}
	var receipt model.InboundMoveParticipant
	var action model.InboundMoveParticipantAction
	if reserve {
		receipt, err = inboundmove.ReserveParticipant(ctx, db, p)
	} else {
		receipt, action, err = inboundmove.ReadPeerStepStatus(ctx, db, inboundmove.ParticipantIntent{
			Participant: p, Step: inboundmove.Step(req.Step), RequestDigest: req.RequestDigest,
		})
	}
	if err != nil {
		writeMovePeerError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "obj": runtime.InboundMovePeerStatus{
		Peer: peer, OperationID: receipt.OperationID, Epoch: receipt.Epoch, InboundID: receipt.InboundID,
		Role: receipt.Role, Resource: receipt.Resource, SnapshotDigest: receipt.SnapshotDigest, KeepDisabled: receipt.KeepDisabled,
		Step: action.Step, RequestDigest: action.RequestDigest, EvidenceDigest: action.ResultDigest, Active: receipt.ActiveResource != nil,
	}})
}

func writeMovePeerError(c *gin.Context, err error) {
	code, message := http.StatusInternalServerError, "inbound move participant error"
	switch {
	case errors.Is(err, inboundmove.ErrInvalidPlan):
		code, message = http.StatusBadRequest, "invalid inbound move request"
	case errors.Is(err, inboundmove.ErrIdentityMismatch):
		code, message = http.StatusForbidden, "inbound move binding rejected"
	case errors.Is(err, inboundmove.ErrPeerRecovery), errors.Is(err, inboundmove.ErrReserved), errors.Is(err, inboundmove.ErrStaleEpoch):
		code, message = http.StatusConflict, "inbound move requires reconciliation"
	case errors.Is(err, gorm.ErrRecordNotFound):
		code, message = http.StatusNotFound, "inbound move receipt not found"
	}
	c.JSON(code, gin.H{"success": false, "msg": message})
}
