package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

const (
	inboundStageBeginPath  = "panel/api/inbounds/stage/begin"
	inboundStageChunkPath  = "panel/api/inbounds/stage/chunk"
	inboundStageCommitPath = "panel/api/inbounds/stage/commit"
	inboundStageAbortPath  = "panel/api/inbounds/stage/abort"
	stageChunkMetaHeadroom = 4096
	stageAbortTimeout      = 2 * time.Second
	maxGlobalSenderStages  = wirecodec.StageMaxActiveGlobal
)

// ErrInboundStageRuntimePending indicates the node committed SQL durably while runtime convergence is pending.
var ErrInboundStageRuntimePending = errors.New("staged inbound committed durably; receiver runtime apply is pending")

// ErrInboundStageBusy indicates local sender staging capacity is currently saturated.
var ErrInboundStageBusy = errors.New("sender staging capacity is busy")

var globalSenderStageGate = make(chan struct{}, maxGlobalSenderStages)

type inboundReconcileRecheckKey struct{}

// WithInboundReconcileRecheck attaches a supersession check executed across staged RPC boundaries.
func WithInboundReconcileRecheck(ctx context.Context, fn func() error) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, inboundReconcileRecheckKey{}, fn)
}

func runInboundReconcileRecheck(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn, _ := ctx.Value(inboundReconcileRecheckKey{}).(func() error); fn != nil {
		return fn()
	}
	return nil
}

func (r *Remote) nodeSupportsStagedConfig() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.supportsProtobuf && r.supportsStagedConfig
}

func (r *Remote) hasLearnedCaps() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.nodeCaps != nil
}

func (r *Remote) acquireSenderStageSlots(ctx context.Context) (func(), error) {
	select {
	case r.stageGate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		return nil, ErrInboundStageBusy
	}
	select {
	case globalSenderStageGate <- struct{}{}:
	case <-ctx.Done():
		<-r.stageGate
		return nil, ctx.Err()
	default:
		<-r.stageGate
		return nil, ErrInboundStageBusy
	}
	return func() {
		<-globalSenderStageGate
		<-r.stageGate
	}, nil
}

func (r *Remote) remoteTargetTagForUpdate(remoteID int, oldTag string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if alias, ok := r.adoptedAliases[oldTag]; ok && alias != "" {
		return alias
	}
	stripped := stripNodeInboundTagPrefix(r.node.Id, oldTag)
	if id, ok := r.remoteIDByTag[stripped]; ok && id == remoteID {
		return stripped
	}
	if id, ok := r.remoteIDByTag[oldTag]; ok && id == remoteID {
		return oldTag
	}
	for tag, id := range r.remoteIDByTag {
		if id == remoteID {
			return tag
		}
	}
	return ""
}

func (r *Remote) pushInboundStaged(ctx context.Context, op nodepb.InboundStageOperation, remoteID int, oldTag string, ib *model.Inbound, pbReq *nodepb.InboundConfigPushRequest) error {
	if err := runInboundReconcileRecheck(ctx); err != nil {
		return err
	}
	encodedSize := proto.Size(pbReq)
	if encodedSize <= 0 || encodedSize > wirecodec.StageMaxTotalBytes {
		return &InboundConfigTooLargeError{
			EncodedBytes: encodedSize,
			LimitBytes:   wirecodec.StageMaxTotalBytes,
			Origin:       inboundConfigLimitPreflight,
		}
	}
	memberships, err := wirecodec.CountInboundSettingsMemberships(pbReq.Settings, wirecodec.StageMaxMemberships)
	if err != nil {
		if errors.Is(err, wirecodec.ErrStageMembershipLimit) {
			return &InboundConfigTooLargeError{
				EncodedBytes: encodedSize,
				LimitBytes:   wirecodec.StageMaxTotalBytes,
				Origin:       inboundConfigLimitPreflight,
			}
		}
		return wirecodec.InboundValidationFailed
	}

	targetTag := pbReq.Tag
	if op == nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE {
		targetTag = r.remoteTargetTagForUpdate(remoteID, oldTag)
	} else if strings.TrimSpace(targetTag) == "" {
		return wirecodec.InboundValidationFailed
	}

	releaseSlots, err := r.acquireSenderStageSlots(ctx)
	if err != nil {
		return err
	}
	defer releaseSlots()

	raw, err := proto.Marshal(pbReq)
	if err != nil {
		return fmt.Errorf("marshal staged inbound config: %w", err)
	}
	totalBytes := int64(len(raw))
	payloadSHA256 := wirecodec.Sha256Hex(raw)
	fp := wireFingerprint(wireInbound(ib, r.node.Id))

	chunkSize := r.stagedChunkSize()
	if chunkSize <= 0 {
		return &InboundConfigTooLargeError{
			EncodedBytes: len(raw),
			LimitBytes:   r.inboundConfigLimit(),
			Origin:       inboundConfigLimitPreflight,
		}
	}
	chunkCount := int((totalBytes + int64(chunkSize) - 1) / int64(chunkSize))
	if chunkCount <= 0 || chunkCount > wirecodec.StageMaxChunks {
		return &InboundConfigTooLargeError{
			EncodedBytes: len(raw),
			LimitBytes:   chunkSize * wirecodec.StageMaxChunks,
			Origin:       inboundConfigLimitPreflight,
		}
	}

	timeout := inboundPushTimeout(ctx)
	beginReq := &nodepb.InboundStageBeginRequest{
		Operation:           op,
		TargetId:            int64(remoteID),
		TargetTag:           targetTag,
		RevisionFingerprint: fp,
		CodecVersion:        wirecodec.StageCodecVersion,
		TotalBytes:          totalBytes,
		ChunkSize:           int32(chunkSize),
		ChunkCount:          int32(chunkCount),
		PayloadSha256:       payloadSHA256,
		MembershipCount:     int32(memberships),
	}
	beginEnv, err := r.doWithTimeout(ctx, http.MethodPost, inboundStageBeginPath, beginReq, timeout)
	if err != nil {
		return err
	}
	beginResp := beginEnv.pb.GetInboundStageBegin()
	if beginResp == nil {
		return errors.New("staged inbound begin returned unexpected response")
	}
	if beginResp.AlreadyApplied {
		return r.finalizeStagedOutcome(ctx, op, oldTag, ib, int(beginResp.AppliedInboundId), beginResp.AppliedTag, beginResp.RuntimeOutcome)
	}
	if beginResp.Handle == "" {
		return errors.New("staged inbound begin returned empty handle")
	}
	handle := beginResp.Handle
	committed := false
	defer func() {
		if !committed {
			abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stageAbortTimeout)
			defer cancel()
			_, _ = r.doWithTimeout(abortCtx, http.MethodPost, inboundStageAbortPath, &nodepb.InboundStageAbortRequest{Handle: handle}, stageAbortTimeout)
		}
	}()

	// Respect smaller negotiated receiver bounds if advertised on Begin.
	if beginResp.MaxTotalBytes > 0 && totalBytes > beginResp.MaxTotalBytes {
		return &InboundConfigTooLargeError{EncodedBytes: len(raw), LimitBytes: int(beginResp.MaxTotalBytes), Origin: inboundConfigLimitReceiver}
	}
	if beginResp.MaxChunkBytes > 0 && chunkSize > int(beginResp.MaxChunkBytes) {
		return &InboundConfigTooLargeError{EncodedBytes: len(raw), LimitBytes: int(beginResp.MaxChunkBytes), Origin: inboundConfigLimitReceiver}
	}
	if beginResp.MaxChunks > 0 && chunkCount > int(beginResp.MaxChunks) {
		return &InboundConfigTooLargeError{EncodedBytes: len(raw), LimitBytes: int(beginResp.MaxTotalBytes), Origin: inboundConfigLimitReceiver}
	}
	if beginResp.MaxMemberships > 0 && memberships > int(beginResp.MaxMemberships) {
		return &InboundConfigTooLargeError{EncodedBytes: len(raw), LimitBytes: int(beginResp.MaxTotalBytes), Origin: inboundConfigLimitReceiver}
	}

	startIdx := int(beginResp.NextChunkIndex)
	if startIdx < 0 || startIdx > chunkCount {
		return errors.New("staged inbound begin returned invalid chunk index")
	}
	for idx := startIdx; idx < chunkCount; idx++ {
		if err := runInboundReconcileRecheck(ctx); err != nil {
			return err
		}
		offset := int64(idx) * int64(chunkSize)
		end := min(offset+int64(chunkSize), totalBytes)
		chunkData := raw[offset:end]
		chunkReq := &nodepb.InboundStageChunkRequest{
			Handle:      handle,
			Index:       int32(idx),
			Offset:      offset,
			ChunkSha256: wirecodec.Sha256Hex(chunkData),
			Data:        chunkData,
		}
		chunkEnv, err := r.doWithTimeout(ctx, http.MethodPost, inboundStageChunkPath, chunkReq, timeout)
		if err != nil {
			return err
		}
		chunkResp := chunkEnv.pb.GetInboundStageChunk()
		if chunkResp == nil || chunkResp.Handle != handle || int(chunkResp.NextChunkIndex) != idx+1 || chunkResp.ReceivedBytes != end {
			return errors.New("staged inbound chunk returned inconsistent acknowledgment")
		}
	}

	if err := runInboundReconcileRecheck(ctx); err != nil {
		return err
	}
	commitEnv, err := r.doWithTimeout(ctx, http.MethodPost, inboundStageCommitPath, &nodepb.InboundStageCommitRequest{
		Handle:        handle,
		PayloadSha256: payloadSHA256,
		TotalBytes:    totalBytes,
	}, timeout)
	if err != nil {
		return err
	}
	commitResp := commitEnv.pb.GetInboundStageCommit()
	if commitResp == nil || !commitResp.Committed || commitResp.PayloadSha256 != payloadSHA256 || commitResp.InboundId <= 0 || commitResp.Tag == "" {
		return errors.New("staged inbound commit returned incomplete acknowledgment")
	}
	committed = true
	return r.finalizeStagedOutcome(ctx, op, oldTag, ib, int(commitResp.InboundId), commitResp.Tag, commitResp.RuntimeOutcome)
}

func (r *Remote) finalizeStagedOutcome(ctx context.Context, op nodepb.InboundStageOperation, oldTag string, ib *model.Inbound, remoteID int, remoteTag string, outcome nodepb.InboundStageRuntimeOutcome) error {
	if op == nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE && oldTag != "" && oldTag != ib.Tag {
		r.cacheDel(oldTag)
	}
	if remoteID > 0 {
		if remoteTag != "" {
			r.cacheSet(remoteTag, remoteID)
		}
		if ib.Tag != "" && ib.Tag != remoteTag {
			r.cacheSet(ib.Tag, remoteID)
		}
	}
	if outcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		return ErrInboundStageRuntimePending
	}
	if err := runInboundReconcileRecheck(ctx); err != nil {
		return err
	}
	r.recordPushedInbound(ib)
	return nil
}

func (r *Remote) stagedChunkSize() int {
	limit := r.inboundConfigLimit()
	if limit <= stageChunkMetaHeadroom {
		return 0
	}
	return min(wirecodec.StageMaxChunkBytes, limit-stageChunkMetaHeadroom)
}
