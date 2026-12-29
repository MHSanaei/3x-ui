package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

var ErrMoveDependencies = errors.New("inbound has a fallback relationship that cannot move to another host")

type InboundMovePreview struct {
	InboundID      int    `json:"inboundId" example:"42"`
	SourceNodeID   int    `json:"sourceNodeId" example:"0"`
	TargetNodeID   int    `json:"targetNodeId" example:"2"`
	SourceName     string `json:"sourceName" example:"Master"`
	TargetName     string `json:"targetName" example:"Edge"`
	SourceAddress  string `json:"sourceAddress" example:"192.0.2.1"`
	TargetAddress  string `json:"targetAddress" example:"192.0.2.2"`
	Port           int    `json:"port" example:"443"`
	ClientCount    int    `json:"clientCount" example:"80"`
	SnapshotDigest string `json:"snapshotDigest"`
	WasEnabled     bool   `json:"wasEnabled" example:"true"`
}

func (s *InboundService) previewDisabledMove(ctx context.Context, userID, inboundID, destinationID int) (InboundMovePreview, inboundmove.Plan, error) {
	var preview InboundMovePreview
	plan := inboundmove.Plan{
		InboundID: inboundID, DestinationNodeID: destinationID, KeepDisabled: true,
		CoordinatorIncarnation: inboundmove.CurrentIncarnation(),
	}
	if userID <= 0 || inboundID <= 0 || destinationID < 0 || plan.CoordinatorIncarnation == "" {
		return preview, plan, inboundmove.ErrInvalidPlan
	}
	db := database.GetDB().WithContext(ctx)
	var row model.Inbound
	var clients []model.Client
	if err := readNodeSnapshot(db, func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ?", userID).Take(&row, inboundID).Error; err != nil {
			return err
		}
		if !moveSupportsProtocol(row.Protocol) {
			return inboundmove.ErrInvalidPlan
		}
		if err := inboundmove.CheckInboundFence(ctx, tx, row.Id); err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&model.InboundFallback{}).
			Where("master_id = ? OR child_id = ?", row.Id, row.Id).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return ErrMoveDependencies
		}
		var err error
		clients, err = s.clientService.ListForInbound(tx, row.Id)
		return err
	}); err != nil {
		return preview, plan, err
	}
	if row.NodeID != nil {
		plan.SourceNodeID = *row.NodeID
	}
	if plan.SourceNodeID == destinationID {
		return preview, plan, inboundmove.ErrInvalidPlan
	}
	if destinationID != 0 {
		if err := checkNodeCanHostProtocol(db, destinationID, row.Protocol); err != nil {
			return preview, plan, err
		}
		if err := checkOldNodeTakesClients(db, destinationID, row.Id); err != nil {
			return preview, plan, err
		}
	}
	body, digest, err := encodeDisabledMoveStage(row, clients)
	if err != nil {
		return preview, plan, err
	}
	plan.SnapshotDigest = digest
	guid, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		return preview, plan, err
	}
	configDigests, err := moveSourceConfigDigests(row, clients)
	if err != nil {
		return preview, plan, err
	}
	preview = InboundMovePreview{
		InboundID: inboundID, SourceNodeID: plan.SourceNodeID, TargetNodeID: destinationID, SourceName: "Master", TargetName: "Master",
		Port: row.Port, ClientCount: len(clients), SnapshotDigest: digest, WasEnabled: row.Enable,
	}
	for _, role := range []string{inboundmove.Source, inboundmove.Destination} {
		id, binding := plan.SourceNodeID, &plan.SourceBinding
		if role == inboundmove.Destination {
			id, binding = destinationID, &plan.DestinationBinding
		}
		if id == 0 {
			if role == inboundmove.Destination {
				desired := row
				desired.NodeID = nil
				conflict, err := checkPortConflictTx(db, &desired, row.Id)
				if err != nil {
					return preview, plan, err
				}
				if conflict != nil {
					return preview, plan, ErrMoveDestinationConflict
				}
				if err := validateInboundBuildInput(&desired); err != nil {
					return preview, plan, err
				}
				if err := checkMoveSourceListener(ctx, row.Tag, false); err != nil {
					return preview, plan, err
				}
			} else if process := currentXrayProcess(); process == nil || !process.IsRunning() {
				return preview, plan, ErrXrayNotRunning
			}
			continue
		}
		var node model.Node
		if err := db.Where("enable = ?", true).Take(&node, id).Error; err != nil {
			return preview, plan, err
		}
		remote, err := runtime.GetManager().RemoteFor(&node)
		if err != nil {
			return preview, plan, err
		}
		peer, err := remote.IdentifyInboundMovePeer(ctx)
		if err != nil {
			return preview, plan, err
		}
		binding.Incarnation, binding.Resource, binding.ConfigDigest = peer.Incarnation, "tag:"+row.Tag, configDigests[0]
		request := runtime.InboundMovePeerRequest{
			Peer: peer, CoordinatorGUID: guid, CoordinatorIncarnation: plan.CoordinatorIncarnation, Role: role,
			InboundID: inboundID, SnapshotDigest: digest, KeepDisabled: true,
		}
		var refused error
		if role == inboundmove.Source {
			option, err := remote.ResolveInboundMoveSource(ctx, &row)
			if err != nil {
				return preview, plan, err
			}
			binding.InboundID, binding.Resource = option.Id, "tag:"+option.Tag
			request.Step, request.Resource, request.ExpectedLocalID = string(inboundmove.CaptureSource), binding.Resource, option.Id
			preview.SourceName, preview.SourceAddress = node.Name, node.Address
			// A node on an older build knows only the second one.
			for _, binding.ConfigDigest = range configDigests {
				request.RequestDigest = binding.ConfigDigest
				if refused = remote.CheckInboundMovePeer(ctx, request); !errors.Is(refused, inboundmove.ErrSourceStateChanged) {
					break
				}
			}
		} else {
			preview.TargetName, preview.TargetAddress = node.Name, node.Address
			request.Step, request.RequestDigest, request.Stage = string(inboundmove.StageDestination), digest, body
			request.Resource = binding.Resource
			refused = remote.CheckInboundMovePeer(ctx, request)
		}
		if refused != nil {
			return preview, plan, refused
		}
	}
	return preview, plan, nil
}

func (s *InboundService) PreviewDisabledInboundMove(ctx context.Context, userID, inboundID, destinationID int) (InboundMovePreview, error) {
	end, ok := BeginDatabaseWork()
	if !ok {
		return InboundMovePreview{}, ErrDatabaseRestoring
	}
	defer end()
	preview, _, err := s.previewDisabledMove(ctx, userID, inboundID, destinationID)
	return preview, err
}

func (s *InboundService) ReserveDisabledInboundMove(ctx context.Context, userID, inboundID, destinationID int, digest string) (model.InboundMoveJob, error) {
	end, ok := BeginDatabaseWork()
	if !ok {
		return model.InboundMoveJob{}, ErrDatabaseRestoring
	}
	defer end()
	_, plan, err := s.previewDisabledMove(ctx, userID, inboundID, destinationID)
	if err != nil {
		return model.InboundMoveJob{}, err
	}
	if digest != plan.SnapshotDigest {
		return model.InboundMoveJob{}, inboundmove.ErrIdentityMismatch
	}
	plan.OperationID = uuid.NewString()
	return s.ReserveInboundMove(ctx, plan)
}

type disabledInboundMoveDriver struct {
	db              *gorm.DB
	coordinatorGUID string
	retry           bool
}

func (d disabledInboundMoveDriver) ExecuteMoveStep(ctx context.Context, job model.InboundMoveJob, step inboundmove.Step, snapshot *inboundMoveSnapshot) (inboundmove.CheckpointAck, error) {
	return d.moveStep(ctx, job, step, snapshot, false)
}

func (d disabledInboundMoveDriver) LookupMoveStep(ctx context.Context, job model.InboundMoveJob, step inboundmove.Step) (inboundmove.CheckpointAck, error) {
	return d.moveStep(ctx, job, step, nil, true)
}

func (d disabledInboundMoveDriver) moveStep(ctx context.Context, job model.InboundMoveJob, step inboundmove.Step, snapshot *inboundMoveSnapshot, lookup bool) (inboundmove.CheckpointAck, error) {
	if !job.KeepDisabled {
		return inboundmove.CheckpointAck{}, inboundmove.ErrInvalidPlan
	}
	ack := inboundmove.CheckpointAck{OperationID: job.OperationID, Epoch: job.Epoch, Step: step, EvidenceDigest: job.SnapshotDigest}
	if step == inboundmove.CaptureSource && !lookup {
		_, digest, err := encodeDisabledMoveSnapshot(snapshot)
		if err != nil {
			return ack, err
		}
		if digest != job.SnapshotDigest {
			return ack, inboundmove.ErrIdentityMismatch
		}
	}
	id, guid, binding, role := moveStepHost(job, step)
	if id == 0 {
		return ack, d.checkLocal(ctx, job, step, snapshot, lookup)
	}
	var node model.Node
	if err := d.db.WithContext(ctx).Where("guid = ? AND enable = ?", guid, true).Take(&node, id).Error; err != nil {
		return ack, err
	}
	remote, err := runtime.GetManager().RemoteFor(&node)
	if err != nil {
		return ack, err
	}
	request := runtime.InboundMovePeerRequest{
		Peer:            runtime.InboundMovePeerIdentity{Version: runtime.InboundMovePeerVersion, GUID: guid, Incarnation: binding.Incarnation},
		CoordinatorGUID: d.coordinatorGUID, CoordinatorIncarnation: job.CoordinatorIncarnation,
		OperationID: job.OperationID, Epoch: job.Epoch, InboundID: job.InboundID, Role: role,
		Resource: binding.Resource, ExpectedLocalID: binding.InboundID, KeepDisabled: true, SnapshotDigest: job.SnapshotDigest,
	}
	reserving := step == inboundmove.ReserveSource || step == inboundmove.ReserveDestination
	if !reserving {
		request.Step = string(step)
		request.RequestDigest = job.SnapshotDigest
	}
	if step == inboundmove.CaptureSource {
		request.RequestDigest = binding.ConfigDigest
	}
	if step == inboundmove.StageDestination && !lookup {
		raw, digest, err := encodeDisabledMoveSnapshot(snapshot)
		if err != nil {
			return ack, err
		}
		if digest != job.SnapshotDigest {
			return ack, inboundmove.ErrIdentityMismatch
		}
		request.Stage = raw
	}
	var status runtime.InboundMovePeerStatus
	switch {
	case lookup:
		status, err = remote.LookupInboundMovePeer(ctx, request)
		if d.retry && errors.Is(err, runtime.ErrInboundMovePeerNoReceipt) {
			return d.retryMissingReceipt(ctx, job, step)
		}
		if d.retry && err == nil && status.Active &&
			(step == inboundmove.VerifyDestination || (step == inboundmove.QuiesceSource && status.EvidenceDigest == "")) {
			request.RecoverRuntime = true
			status, err = remote.ApplyInboundMovePeer(ctx, request)
		}
	case reserving:
		status, err = remote.ReserveInboundMovePeer(ctx, request)
	default:
		status, err = remote.ApplyInboundMovePeer(ctx, request)
	}
	if err != nil {
		return ack, err
	}
	releasing := step == inboundmove.ReleaseSource || step == inboundmove.ReleaseDestination
	if status.Active == releasing || (!reserving && status.EvidenceDigest != request.RequestDigest) ||
		(role == inboundmove.Source && status.LocalInboundID != binding.InboundID) {
		return ack, inboundmove.ErrIdentityMismatch
	}
	return ack, nil
}

// Explicit recovery verifies the same disabled destination before retrying
// the missing local source effect. Background recovery remains read-only.
func (d disabledInboundMoveDriver) RecoverLocalQuiescence(ctx context.Context, job model.InboundMoveJob) error {
	if !d.retry {
		return nil
	}
	return recoverLocalQuiescence(ctx, d.db, job, func() error {
		_, err := d.LookupMoveStep(ctx, job, inboundmove.VerifyDestination)
		return err
	})
}

func recoverLocalQuiescence(ctx context.Context, db *gorm.DB, job model.InboundMoveJob, verifyDestination func() error) error {
	if err := verifyDestination(); err != nil {
		return err
	}
	if err := submitTrafficWrite(func() error {
		return inboundmove.RecoverLocalSourceForMove(ctx, db, job.OperationID, job.Epoch, func(tx *gorm.DB, current *model.InboundMoveJob) error {
			var row model.Inbound
			if err := tx.Take(&row, current.InboundID).Error; err != nil {
				return err
			}
			if row.NodeID != nil || row.Tag != current.InboundTag || !moveSupportsProtocol(row.Protocol) {
				return inboundmove.ErrIdentityMismatch
			}
			var dependencies int64
			if err := tx.Model(&model.InboundFallback{}).Where("master_id = ? OR child_id = ?", row.Id, row.Id).Count(&dependencies).Error; err != nil {
				return err
			}
			if dependencies != 0 {
				return ErrMoveDependencies
			}
			clients, err := (&ClientService{}).ListForInbound(tx, row.Id)
			if err != nil {
				return err
			}
			_, digest, err := encodeDisabledMoveStage(row, clients)
			if err != nil {
				return err
			}
			if digest != current.SnapshotDigest {
				return inboundmove.ErrSourceStateChanged
			}
			return nil
		})
	}); err != nil {
		return err
	}
	InvalidateSubData()
	return (&XrayService{}).recoverLocalInboundMoveSource(ctx, job.OperationID, job.Epoch)
}

func (d disabledInboundMoveDriver) retryMissingReceipt(ctx context.Context, job model.InboundMoveJob, step inboundmove.Step) (inboundmove.CheckpointAck, error) {
	var snapshot *inboundMoveSnapshot
	if step == inboundmove.CaptureSource || step == inboundmove.StageDestination {
		state, err := readInboundMoveSnapshot(ctx, d.db, job.OperationID, job.Epoch, step)
		if err != nil {
			return inboundmove.CheckpointAck{}, err
		}
		snapshot = &state
	}
	return d.moveStep(ctx, job, step, snapshot, false)
}

func moveStepHost(job model.InboundMoveJob, step inboundmove.Step) (int, string, model.InboundMoveHostBinding, string) {
	switch step {
	case inboundmove.ReserveSource, inboundmove.CaptureSource, inboundmove.QuiesceSource, inboundmove.CleanupSource, inboundmove.ReleaseSource:
		return job.SourceNodeID, job.SourceNodeGUID, job.SourceBinding, inboundmove.Source
	default:
		return job.DestinationNodeID, job.DestinationNodeGUID, job.DestinationBinding, inboundmove.Destination
	}
}

func (d disabledInboundMoveDriver) checkLocal(ctx context.Context, job model.InboundMoveJob, step inboundmove.Step, snapshot *inboundMoveSnapshot, lookup bool) error {
	switch step {
	case inboundmove.CaptureSource, inboundmove.StageDestination:
		if lookup {
			state, err := readInboundMoveSnapshot(ctx, d.db, job.OperationID, job.Epoch, step)
			if err != nil {
				return err
			}
			snapshot = &state
		}
		_, digest, err := encodeDisabledMoveSnapshot(snapshot)
		if err != nil {
			return err
		}
		if digest != job.SnapshotDigest {
			return inboundmove.ErrIdentityMismatch
		}
	case inboundmove.ValidateDestination:
		var dest model.Inbound
		if err := d.db.WithContext(ctx).Take(&dest, job.InboundID).Error; err != nil {
			return err
		}
		if dest.Tag != job.InboundTag || dest.NodeID == nil || *dest.NodeID != job.SourceNodeID {
			return inboundmove.ErrIdentityMismatch
		}
		dest.NodeID, dest.Enable = nil, false
		if err := checkMoveStageDestination(d.db.WithContext(ctx), &dest); err != nil {
			return err
		}
		return checkMoveSourceListener(ctx, job.InboundTag, false)
	case inboundmove.ReserveDestination, inboundmove.VerifyDestination:
		return checkMoveSourceListener(ctx, job.InboundTag, false)
	case inboundmove.ReserveSource, inboundmove.CleanupSource, inboundmove.ReleaseSource, inboundmove.ReleaseDestination:
		return nil // The original coordinator row also serves as the local participant's row.
	default:
		return inboundmove.ErrInvalidPhase
	}
	return nil
}

func encodeDisabledMoveSnapshot(snapshot *inboundMoveSnapshot) (json.RawMessage, string, error) {
	if snapshot == nil || len(snapshot.Fallbacks) > 0 {
		return nil, "", ErrMoveDependencies
	}
	memberships := make(map[int]model.ClientInbound, len(snapshot.Memberships))
	for _, membership := range snapshot.Memberships {
		memberships[membership.ClientId] = membership
	}
	clients := make([]model.Client, 0, len(snapshot.Clients))
	for _, record := range snapshot.Clients {
		client := record.ToClient()
		client.Flow = memberships[record.Id].FlowOverride
		client.Password = cmp.Or(memberships[record.Id].Password, client.Password)
		clients = append(clients, *client)
	}
	return encodeDisabledMoveStage(snapshot.Inbound, clients)
}

func encodeDisabledMoveStage(row model.Inbound, clients []model.Client) (json.RawMessage, string, error) {
	// The zone may change while the inbound moves; a node that lacks it is sent it as soon as the inbound is adopted there.
	row.TrafficResetZone = ""
	row.Id, row.UserId, row.Up, row.Down = 0, 0, 0, 0
	row.Enable, row.NodeID, row.ClientStats, row.OriginNodeGuid = false, nil, nil, ""
	body, err := json.Marshal(MoveStagePayload{Inbound: row, Clients: clients})
	digest := sha256.Sum256(body)
	return body, hex.EncodeToString(digest[:]), err
}

func ExecuteDisabledInboundMove(ctx context.Context, operationID string) error {
	return executeDisabledInboundMove(ctx, operationID, false)
}

// One local driver per operation; incarnation fencing prevents a different
// process generation from taking over the same in-flight operation.
var disabledMoveDrivers sync.Map

func acquireDisabledMoveDriver(operationID string) (func(), error) {
	if _, loaded := disabledMoveDrivers.LoadOrStore(operationID, struct{}{}); loaded {
		return nil, inboundmove.ErrDispatchInProgress
	}
	return func() { disabledMoveDrivers.Delete(operationID) }, nil
}

func executeDisabledInboundMove(ctx context.Context, operationID string, retry bool) error {
	release, err := acquireDisabledMoveDriver(operationID)
	if err != nil {
		return err
	}
	defer release()
	end, ok := BeginDatabaseWork()
	if !ok {
		return ErrDatabaseRestoring
	}
	defer end()
	db := database.GetDB()
	var job model.InboundMoveJob
	if err := db.WithContext(ctx).Where("operation_id = ?", operationID).Take(&job).Error; err != nil {
		return err
	}
	guid, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		return err
	}
	if retry {
		if err := reconcileDisabledMoveAuthority(ctx, db, &job, guid); err != nil {
			return err
		}
	} else if job.CoordinatorIncarnation != inboundmove.CurrentIncarnation() {
		return inboundmove.ErrPeerRecovery
	}
	driver := disabledInboundMoveDriver{db: db, coordinatorGUID: guid, retry: retry}
	for range 11 {
		job, err = advanceInboundMove(ctx, db, driver, operationID, job.Epoch)
		if err != nil {
			return err
		}
		if job.PendingStep == "" {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", inboundmove.ErrInvalidPhase, job.PendingStep)
}

type InboundMoveStatus struct {
	OperationID  string `json:"operationId"`
	InboundID    int    `json:"inboundId"`
	SourceNodeID int    `json:"sourceNodeId"`
	TargetNodeID int    `json:"targetNodeId"`
	Phase        string `json:"phase"`
	Step         string `json:"step"`
}

func ReadDisabledInboundMove(ctx context.Context, userID, inboundID int) (InboundMoveStatus, error) {
	db := database.GetDB().WithContext(ctx)
	owned := db.Model(&model.Inbound{}).Select("id").Where("user_id = ? AND id = ?", userID, inboundID)
	var status InboundMoveStatus
	err := db.Model(&model.InboundMoveJob{}).
		Select("operation_id, inbound_id, source_node_id, destination_node_id AS target_node_id, phase, pending_step AS step").
		Where("inbound_id IN (?) AND keep_disabled = ?", owned, true).Order("id DESC").Take(&status).Error
	return status, err
}

func ChangeDisabledInboundMove(ctx context.Context, userID int, operationID, action string) error {
	end, ok := BeginDatabaseWork()
	if !ok {
		return ErrDatabaseRestoring
	}
	defer end()
	db := database.GetDB().WithContext(ctx)
	owned := db.Model(&model.Inbound{}).Select("id").Where("user_id = ?", userID)
	var job model.InboundMoveJob
	err := db.Where("operation_id = ? AND inbound_id IN (?) AND keep_disabled = ?", operationID, owned, true).Take(&job).Error
	if errors.Is(err, gorm.ErrRecordNotFound) && action == "abandon" {
		return releaseInboundHeldElsewhere(ctx, db, userID, operationID)
	}
	if err != nil {
		return err
	}
	switch action {
	case "start":
		err := inboundmove.BeginExecution(ctx, db, operationID, job.Epoch)
		if job.Phase == inboundmove.Reserved && errors.Is(err, inboundmove.ErrPeerRecovery) {
			return ErrMoveReservationExpired
		}
		return err
	case "cancel":
		if job.Phase == inboundmove.Cancelled {
			return nil
		}
		if job.Phase == inboundmove.Reserved && job.CoordinatorIncarnation == inboundmove.CurrentIncarnation() {
			return inboundmove.CancelBeforeExecution(ctx, db, operationID, job.Epoch)
		}
		return abortDisabledInboundMove(ctx, db, operationID, job.Epoch)
	case "recover":
		if job.Phase != inboundmove.RecoveryRequired {
			return inboundmove.ErrInvalidPhase
		}
		return executeDisabledInboundMove(ctx, operationID, true)
	case "abandon":
		return abandonInboundMove(ctx, db, operationID, job.Epoch)
	default:
		return inboundmove.ErrInvalidPlan
	}
}

func RunOneDisabledInboundMove(ctx context.Context) error {
	end, ok := BeginDatabaseWork()
	if !ok {
		return ErrDatabaseRestoring
	}
	defer end()
	db := database.GetDB().WithContext(ctx)
	current := inboundmove.CurrentIncarnation()
	var job model.InboundMoveJob
	err := db.Select("id", "operation_id", "coordinator_incarnation", "phase").
		Where("keep_disabled = ? AND phase IN ?", true, []string{inboundmove.Executing, inboundmove.CleanupPending}).
		Order("id").Take(&job).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.CoordinatorIncarnation != current {
		return submitTrafficWrite(func() error {
			return db.Model(&job).Where("phase = ? AND coordinator_incarnation = ?", job.Phase, job.CoordinatorIncarnation).
				Update("phase", inboundmove.RecoveryRequired).Error
		})
	}
	return ExecuteDisabledInboundMove(ctx, job.OperationID)
}

func EnrollInboundMoveNode(ctx context.Context, id int) error {
	end, ok := BeginDatabaseWork()
	if !ok {
		return ErrDatabaseRestoring
	}
	defer end()
	var node model.Node
	if err := database.GetDB().WithContext(ctx).Where("enable = ?", true).Take(&node, id).Error; err != nil {
		return err
	}
	remote, err := runtime.GetManager().RemoteFor(&node)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	peer, err := remote.IdentifyInboundMovePeer(ctx)
	if err != nil {
		return err
	}
	guid, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		return err
	}
	return remote.EnrollInboundMovePeer(ctx, runtime.InboundMovePeerRequest{
		Peer: peer, CoordinatorGUID: guid, CoordinatorIncarnation: inboundmove.CurrentIncarnation(),
	})
}
