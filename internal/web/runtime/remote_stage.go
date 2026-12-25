package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

const (
	inboundStageBeginPath        = "panel/api/inbounds/stage/begin"
	inboundStageChunkPath        = "panel/api/inbounds/stage/chunk"
	inboundStageCommitPath       = "panel/api/inbounds/stage/commit"
	inboundStageAbortPath        = "panel/api/inbounds/stage/abort"
	stageChunkMetaHeadroom       = 4096
	stageAbortTimeout            = 2 * time.Second
	maxStageControlResponseBytes = 64 << 10
	maxGlobalSenderStages        = wirecodec.StageMaxActiveGlobal
)

// ErrInboundStageRuntimePending indicates the node committed SQL durably while runtime convergence is pending.
var ErrInboundStageRuntimePending = errors.New("staged inbound committed durably; receiver runtime apply is pending")

// ErrInboundStageBusy indicates local sender staging capacity is currently saturated.
var ErrInboundStageBusy = errors.New("sender staging capacity is busy")

// ErrInboundStageDisabled is actionable and deliberately contains no credentials
// or peer-supplied text. Both operators must opt in on supported panels.
var ErrInboundStageDisabled = errors.New("large VLESS inbound sync is disabled or unavailable; enable Large inbound synchronization in Settings > General on both Master and Node if both panels support it and have sufficient RAM, or split the inbound")

var globalSenderStageGate = make(chan struct{}, maxGlobalSenderStages)

type (
	inboundReconcileRecheckKey struct{}
	inboundReconcileTargetKey  struct{}
)

// WithInboundReconcileRecheck attaches a supersession check executed across staged RPC boundaries.
func WithInboundReconcileRecheck(ctx context.Context, fn func() error) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, inboundReconcileRecheckKey{}, fn)
}

// WithInboundReconcileTarget attaches the resolved remote catalog entry for scheduled UPDATE staging proof.
func WithInboundReconcileTarget(ctx context.Context, target RemoteInboundOption) context.Context {
	return context.WithValue(ctx, inboundReconcileTargetKey{}, target)
}

func inboundReconcileTarget(ctx context.Context) (RemoteInboundOption, bool) {
	if ctx == nil {
		return RemoteInboundOption{}, false
	}
	target, ok := ctx.Value(inboundReconcileTargetKey{}).(RemoteInboundOption)
	return target, ok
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

func validStageRuntimeOutcome(outcome nodepb.InboundStageRuntimeOutcome) bool {
	switch outcome {
	case nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED,
		nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING:
		return true
	default:
		return false
	}
}

func validStageIncarnation(incarnation string) bool {
	bootID, dbGen, ok := strings.Cut(incarnation, ":")
	if !ok || bootID == "" || dbGen == "" || strings.Contains(dbGen, ":") || len(incarnation) > 128 {
		return false
	}
	for i := 0; i < len(incarnation); i++ {
		if incarnation[i] <= ' ' || incarnation[i] > '~' {
			return false
		}
	}
	_, err := strconv.ParseUint(dbGen, 10, 64)
	return err == nil
}

func validateStageBeginAck(resp *nodepb.InboundStageBeginResponse) error {
	if !validStageIncarnation(resp.ReceiverIncarnation) {
		return errors.New("staged inbound begin returned invalid receiver incarnation")
	}
	if !isLowerHexDigest(resp.BaselineDigest) {
		return errors.New("staged inbound begin returned invalid baseline digest")
	}
	return nil
}

func validateStagedOutcomeAck(op nodepb.InboundStageOperation, targetID int, expectedTag string, ackID int, ackTag string, outcome nodepb.InboundStageRuntimeOutcome) error {
	if !validStageRuntimeOutcome(outcome) {
		return errors.New("staged inbound acknowledgment returned invalid runtime outcome")
	}
	if strings.TrimSpace(expectedTag) == "" || ackTag != expectedTag {
		return errors.New("staged inbound acknowledgment tag does not match")
	}
	switch op {
	case nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD:
		if targetID != 0 || ackID <= 0 {
			return errors.New("staged inbound acknowledgment id does not match add")
		}
	case nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE:
		if targetID <= 0 || ackID != targetID {
			return errors.New("staged inbound acknowledgment id does not match update target")
		}
	default:
		return errors.New("staged inbound acknowledgment returned invalid operation")
	}
	return nil
}

func (r *Remote) localStagedConfigEnabled() bool {
	return r.stagedConfigEnabled != nil && r.stagedConfigEnabled()
}

func (r *Remote) nodeSupportsStagedConfig() bool {
	if !r.localStagedConfigEnabled() {
		return false
	}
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

func (r *Remote) doStageRequest(ctx context.Context, path string, body any, timeout time.Duration) (*envelope, error) {
	return r.doWithTimeoutAndLimit(ctx, http.MethodPost, path, body, timeout, maxStageControlResponseBytes)
}

func (r *Remote) pushInboundStaged(ctx context.Context, op nodepb.InboundStageOperation, remoteID int, oldTag string, ib *model.Inbound, pbReq *nodepb.InboundConfigPushRequest) error {
	dbGen := database.ConnectionGeneration()
	r.mu.RLock()
	identityEpoch := r.snapshotEpochs.identity
	r.mu.RUnlock()
	checkTransferEpoch := func() error {
		if !r.localStagedConfigEnabled() {
			return ErrInboundStageDisabled
		}
		if err := runInboundReconcileRecheck(ctx); err != nil {
			return err
		}
		if database.ConnectionGeneration() != dbGen {
			return context.Canceled
		}
		r.mu.RLock()
		same := r.snapshotEpochs.identity == identityEpoch
		r.mu.RUnlock()
		if !same {
			return context.Canceled
		}
		return nil
	}
	if err := checkTransferEpoch(); err != nil {
		return err
	}
	encodedSize := proto.Size(pbReq)
	if !wirecodec.IsStagedInboundProtocol(pbReq.GetProtocol()) || (ib != nil && !wirecodec.IsStagedInboundProtocol(string(ib.Protocol))) {
		return &InboundConfigTooLargeError{
			EncodedBytes: encodedSize,
			LimitBytes:   r.inboundConfigLimit(),
			Origin:       inboundConfigLimitPreflight,
		}
	}
	if encodedSize <= 0 || encodedSize > wirecodec.StageMaxTotalBytes {
		return &InboundConfigTooLargeError{
			EncodedBytes: encodedSize,
			LimitBytes:   wirecodec.StageMaxTotalBytes,
			Origin:       inboundConfigLimitPreflight,
		}
	}
	releaseSlots, err := r.acquireSenderStageSlots(ctx)
	if err != nil {
		return err
	}
	defer releaseSlots()

	memberships, err := wirecodec.ValidateStagedVLESSPayload(
		pbReq.Settings,
		pbReq.StreamSettings,
		pbReq.Sniffing,
		wirecodec.StageMaxMemberships,
		wirecodec.StageMaxMetadataBytes,
		wirecodec.StageMaxNonRosterTokens,
		wirecodec.StageMaxClientTokens,
	)
	if err != nil {
		if errors.Is(err, wirecodec.ErrStageMembershipLimit) || errors.Is(err, wirecodec.ErrStageMetadataLimit) {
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
		if target, ok := inboundReconcileTarget(ctx); ok && target.Id == remoteID && strings.TrimSpace(target.Tag) != "" {
			targetTag = target.Tag
		} else {
			targetTag = r.remoteTargetTagForUpdate(remoteID, oldTag)
		}
	} else if strings.TrimSpace(targetTag) == "" {
		return wirecodec.InboundValidationFailed
	}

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

	if err := checkTransferEpoch(); err != nil {
		return err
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
	beginEnv, err := r.doStageRequest(ctx, inboundStageBeginPath, beginReq, timeout)
	if err != nil {
		return err
	}
	beginResp := beginEnv.pb.GetInboundStageBegin()
	if beginResp == nil {
		return errors.New("staged inbound begin returned unexpected response")
	}
	if err := validateStageBeginAck(beginResp); err != nil {
		return err
	}
	if beginResp.AlreadyApplied {
		if beginResp.Handle != "" {
			return errors.New("staged inbound begin returned inconsistent already-applied acknowledgment")
		}
		return r.finalizeStagedOutcome(ctx, dbGen, identityEpoch, op, oldTag, ib, remoteID, pbReq.Tag, int(beginResp.AppliedInboundId), beginResp.AppliedTag, beginResp.RuntimeOutcome)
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
			_, _ = r.doStageRequest(abortCtx, inboundStageAbortPath, &nodepb.InboundStageAbortRequest{Handle: handle}, stageAbortTimeout)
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
		if err := checkTransferEpoch(); err != nil {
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
		chunkEnv, err := r.doStageRequest(ctx, inboundStageChunkPath, chunkReq, timeout)
		if err != nil {
			return err
		}
		chunkResp := chunkEnv.pb.GetInboundStageChunk()
		if chunkResp == nil || chunkResp.Handle != handle || chunkResp.AcceptedIndex != int32(idx) || int(chunkResp.NextChunkIndex) != idx+1 || chunkResp.ReceivedBytes != end {
			return errors.New("staged inbound chunk returned inconsistent acknowledgment")
		}
	}

	if err := checkTransferEpoch(); err != nil {
		return err
	}
	commitEnv, err := r.doStageRequest(ctx, inboundStageCommitPath, &nodepb.InboundStageCommitRequest{
		Handle:        handle,
		PayloadSha256: payloadSHA256,
		TotalBytes:    totalBytes,
	}, timeout)
	if err != nil {
		return err
	}
	commitResp := commitEnv.pb.GetInboundStageCommit()
	if commitResp == nil || !commitResp.Committed || commitResp.PayloadSha256 != payloadSHA256 || commitResp.InboundId <= 0 || commitResp.Tag == "" || !validStageRuntimeOutcome(commitResp.RuntimeOutcome) {
		return errors.New("staged inbound commit returned incomplete acknowledgment")
	}
	committed = true
	return r.finalizeStagedOutcome(ctx, dbGen, identityEpoch, op, oldTag, ib, remoteID, pbReq.Tag, int(commitResp.InboundId), commitResp.Tag, commitResp.RuntimeOutcome)
}

func (r *Remote) finalizeStagedOutcome(ctx context.Context, dbGen, identityEpoch uint64, op nodepb.InboundStageOperation, oldTag string, ib *model.Inbound, targetID int, expectedTag string, remoteID int, remoteTag string, outcome nodepb.InboundStageRuntimeOutcome) error {
	if err := runInboundReconcileRecheck(ctx); err != nil {
		return err
	}
	if err := validateStagedOutcomeAck(op, targetID, expectedTag, remoteID, remoteTag, outcome); err != nil {
		return err
	}
	var pushedState pushedInboundState
	if outcome == nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		pushedState = stampPushedInbound(ib, r.node.Id)
	}
	// Atomically gate cache and pushedFP publication on Remote identity and DB generation.
	r.mu.Lock()
	if database.ConnectionGeneration() != dbGen || r.snapshotEpochs.identity != identityEpoch {
		r.mu.Unlock()
		return context.Canceled
	}
	if op == nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE && oldTag != "" && oldTag != ib.Tag {
		delete(r.remoteIDByTag, oldTag)
		delete(r.adoptedAliases, oldTag)
		delete(r.pushedFP, oldTag)
		delete(r.inboundRetries, oldTag)
		r.catalogVersion++
	}
	if op == nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE && remoteTag != "" {
		if alias, ok := r.adoptedAliases[ib.Tag]; ok && alias != remoteTag {
			delete(r.adoptedAliases, ib.Tag)
			if id, has := r.remoteIDByTag[alias]; has && id == remoteID {
				delete(r.remoteIDByTag, alias)
			}
		}
	}
	if remoteID > 0 {
		setCached := func(tag string) {
			previous, known := r.cachedTagID(tag)
			r.remoteIDByTag[tag] = remoteID
			if !known || previous != remoteID {
				r.catalogVersion++
			}
		}
		if remoteTag != "" {
			setCached(remoteTag)
		}
		if ib.Tag != "" && ib.Tag != remoteTag {
			setCached(ib.Tag)
		}
	}
	if outcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		r.mu.Unlock()
		return ErrInboundStageRuntimePending
	}
	r.pushedFP[ib.Tag] = pushedState
	delete(r.inboundRetries, ib.Tag)
	r.mu.Unlock()
	return nil
}

func (r *Remote) stagedChunkSize() int {
	limit := r.inboundConfigLimit()
	if limit <= stageChunkMetaHeadroom {
		return 0
	}
	return min(wirecodec.StageMaxChunkBytes, limit-stageChunkMetaHeadroom)
}
