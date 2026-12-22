package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

const (
	inboundStageRouteBase     = "/panel/api/inbounds/stage"
	inboundStageBearerKey     = "inbound_stage_bearer_credential"
	inboundStageCredentialKey = "inbound_stage_credential"
	maxStageControlBodyBytes  = 64 << 10
	maxStageChunkBodyBytes    = wirecodec.StageMaxChunkBytes + (64 << 10)
)

func stageBearerFingerprint(token string) string {
	digest := sha256.Sum256([]byte("inbound-stage-bearer\x00" + token))
	return hex.EncodeToString(digest[:])
}

func (a *APIController) stageManager() *service.InboundStageManager {
	return service.DefaultInboundStageManager()
}

// registerInboundStageRoutes applies auth, scope, and admission before envelope decompression.
func (a *APIController) registerInboundStageRoutes(parent *gin.RouterGroup) {
	stage := parent.Group(
		inboundStageRouteBase,
		a.checkAPIAuth,
		a.enforceTokenScope,
		a.checkInboundStageAuth,
	)
	envelope := middleware.ConfigEnvelopeMiddleware(a.nodeCaps)
	enabled := stage.Group("", a.requireInboundStageEnabled, a.admitInboundStageRequest, envelope)
	enabled.POST("/begin", a.inboundStageBegin)
	enabled.POST("/chunk", a.inboundStageChunk)
	enabled.POST("/commit", a.inboundStageCommit)
	stage.POST("/abort", a.admitInboundStageRequest, envelope, a.inboundStageAbort)
}

func (a *APIController) checkInboundStageAuth(c *gin.Context) {
	if !c.GetBool("api_authed") || !isMasterPush(c) || session.GetLoginUser(c) == nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	var mtlsDigest string
	if tls := c.Request.TLS; tls != nil && len(tls.VerifiedChains) > 0 && len(tls.VerifiedChains[0]) > 0 {
		if leaf := tls.VerifiedChains[0][0]; leaf != nil && len(leaf.RawSubjectPublicKeyInfo) != 0 {
			key := append([]byte("inbound-stage-mtls\x00"), leaf.RawSubjectPublicKeyInfo...)
			sum := sha256.Sum256(key)
			mtlsDigest = hex.EncodeToString(sum[:])
		}
	}
	bearerDigest := c.GetString(inboundStageBearerKey)
	if mtlsDigest == "" && bearerDigest == "" {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	combined := sha256.Sum256([]byte("inbound-stage-cred\x00" + mtlsDigest + "\x00" + bearerDigest))
	c.Set(inboundStageCredentialKey, hex.EncodeToString(combined[:]))

	if !wirecodec.IsProtobufMediaType(c.GetHeader("Content-Type")) {
		writeInboundStageError(c, service.ErrInboundStageInvalid)
		return
	}
	c.Next()
}

// Check before admission and decompression, even when the sender has stale caps.
// Authenticated abort remains available to release an already opened stage.
func (a *APIController) requireInboundStageEnabled(c *gin.Context) {
	if !a.settingService.StagedInboundEnabled() {
		c.Header(wirecodec.CapsHeader, wirecodec.NodeCaps)
		writeStageHTTPFailure(c, http.StatusConflict, wirecodec.StageDisabledCode, "")
		return
	}
	c.Next()
}

func (a *APIController) admitInboundStageRequest(c *gin.Context) {
	release, ok := a.stageManager().TryAcquireRequestSlot()
	if !ok {
		writeInboundStageError(c, service.ErrInboundStageBusy)
		return
	}
	defer release()
	c.Next()
}

func inboundStageCaller(c *gin.Context) service.InboundStageCaller {
	user := session.GetLoginUser(c)
	userID := 0
	if user != nil {
		userID = user.Id
	}
	return service.InboundStageCaller{
		CredentialHash: c.GetString(inboundStageCredentialKey),
		UserID:         userID,
		MasterGuid:     masterPushGuid(c),
	}
}

func readStageProtoBody(c *gin.Context, limit int64, dst proto.Message) error {
	err := readProtoBody(c, limit, dst, nil)
	if errors.Is(err, errProtoBodyTooLarge) {
		return service.ErrInboundStageTooLarge
	}
	if err != nil || len(dst.ProtoReflect().GetUnknown()) > 0 {
		return service.ErrInboundStageInvalid
	}
	return nil
}

func (a *APIController) inboundStageBegin(c *gin.Context) {
	var req nodepb.InboundStageBeginRequest
	if err := readStageProtoBody(c, maxStageControlBodyBytes, &req); err != nil {
		writeInboundStageError(c, err)
		return
	}
	resp, err := a.stageManager().Begin(c.Request.Context(), inboundStageCaller(c), &req)
	if err != nil {
		writeInboundStageError(c, err)
		return
	}
	writeProtoEnvelope(c, http.StatusOK, &nodepb.Envelope{
		Success: true,
		Obj: &nodepb.Envelope_InboundStageBegin{
			InboundStageBegin: resp,
		},
	})
}

func (a *APIController) inboundStageChunk(c *gin.Context) {
	var req nodepb.InboundStageChunkRequest
	if err := readStageProtoBody(c, maxStageChunkBodyBytes, &req); err != nil {
		writeInboundStageError(c, err)
		return
	}
	resp, err := a.stageManager().Chunk(c.Request.Context(), inboundStageCaller(c), &req)
	if err != nil {
		writeInboundStageError(c, err)
		return
	}
	writeProtoEnvelope(c, http.StatusOK, &nodepb.Envelope{
		Success: true,
		Obj: &nodepb.Envelope_InboundStageChunk{
			InboundStageChunk: resp,
		},
	})
}

func (a *APIController) inboundStageCommit(c *gin.Context) {
	var req nodepb.InboundStageCommitRequest
	if err := readStageProtoBody(c, maxStageControlBodyBytes, &req); err != nil {
		writeInboundStageError(c, err)
		return
	}
	user := session.GetLoginUser(c)
	caller := inboundStageCaller(c)
	resp, err := a.stageManager().Commit(c.Request.Context(), caller, &req, func(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, service.InboundApplyOutcome, error) {
		if err := middleware.ValidateStruct(inbound); err != nil {
			return nil, service.InboundApplyOutcome{}, wirecodec.InboundValidationFailed
		}
		svc := a.inboundController.inboundServiceFor(c)
		svc.FromNodeSync = true
		svc.MasterGuid = caller.MasterGuid
		svc.ArmRestart = a.inboundController.xrayService.SetToNeedRestart
		svc.StagePrecondition = precond
		outcome := service.InboundApplyOutcome{}
		svc.StageOutcome = &outcome

		var (
			applied     *model.Inbound
			needRestart bool
			applyErr    error
		)
		switch op {
		case nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD:
			applied, needRestart, applyErr = svc.AddInboundContext(ctx, inbound)
		case nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE:
			applied, needRestart, applyErr = svc.UpdateInboundContext(ctx, inbound)
		default:
			return nil, outcome, service.ErrInboundStageInvalid
		}
		if applyErr != nil {
			return nil, outcome, applyErr
		}
		if needRestart && svc.ArmRestart == nil {
			a.inboundController.xrayService.SetToNeedRestart()
		}
		return applied, outcome, nil
	})
	if err != nil {
		writeInboundStageError(c, err)
		return
	}
	writeProtoEnvelope(c, http.StatusOK, &nodepb.Envelope{
		Success: true,
		Obj: &nodepb.Envelope_InboundStageCommit{
			InboundStageCommit: resp,
		},
	})
	if user != nil {
		a.inboundController.broadcastInboundsUpdate(user.Id)
	}
	notifyClientsChanged()
}

func (a *APIController) inboundStageAbort(c *gin.Context) {
	var req nodepb.InboundStageAbortRequest
	if err := readStageProtoBody(c, maxStageControlBodyBytes, &req); err != nil {
		writeInboundStageError(c, err)
		return
	}
	if err := a.stageManager().Abort(inboundStageCaller(c), req.Handle); err != nil {
		writeInboundStageError(c, err)
		return
	}
	writeProtoEnvelope(c, http.StatusOK, &nodepb.Envelope{Success: true})
}

func writeInboundStageError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrInboundStageForbidden):
		writeStageHTTPFailure(c, http.StatusForbidden, "", "staged inbound request forbidden")
	case errors.Is(err, service.ErrInboundStageTooLarge):
		writeStageHTTPFailure(c, http.StatusRequestEntityTooLarge, wirecodec.StageTooLargeCode, "")
	case errors.Is(err, service.ErrInboundStageBusy):
		writeStageHTTPFailure(c, http.StatusTooManyRequests, wirecodec.StageBusyCode, "")
	case errors.Is(err, service.ErrInboundStageStale):
		writeStageHTTPFailure(c, http.StatusConflict, wirecodec.StageStaleCode, "")
	case errors.Is(err, service.ErrInboundStageIntegrity):
		writeStageHTTPFailure(c, http.StatusBadRequest, wirecodec.StageIntegrityFailedCode, "")
	case errors.Is(err, service.ErrInboundStageInvalid):
		writeStageHTTPFailure(c, http.StatusBadRequest, wirecodec.StageInvalidRequestCode, "")
	default:
		writeInboundConfigFailure(c, true, err)
	}
}

func writeStageHTTPFailure(c *gin.Context, status int, code, fallbackMsg string) {
	msg := fallbackMsg
	if code != "" {
		if known, ok := wirecodec.LookupConfigError(code, status); ok {
			msg = known.Message
		}
	}
	if wantsProtobufResponse(c) {
		writeProtoEnvelope(c, status, &nodepb.Envelope{
			Success: false,
			Code:    code,
			Msg:     msg,
		})
		c.Abort()
		return
	}
	c.AbortWithStatusJSON(status, gin.H{"success": false, "code": code, "msg": msg})
}
