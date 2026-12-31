package service

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type MoveStagePayload struct {
	Inbound model.Inbound  `json:"inbound"`
	Clients []model.Client `json:"clients"`
}

var (
	ErrMoveDestinationConflict = errors.New("inbound move conflicts with existing destination configuration")
	moveParticipantRuntimeMu   sync.Mutex
)

func ReserveInboundMoveParticipant(ctx context.Context, p inboundmove.ParticipantRequest) (receipt model.InboundMoveParticipant, err error) {
	tag, ok := strings.CutPrefix(p.Resource, "tag:")
	if !ok || tag == "" || !p.KeepDisabled {
		return receipt, inboundmove.ErrInvalidPlan
	}
	err = submitTrafficWrite(func() error {
		receipt, err = inboundmove.ReserveBoundParticipant(ctx, database.GetDB(), p, func(tx *gorm.DB) (int, error) {
			var row model.Inbound
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("tag = ?", tag).Take(&row).Error
			if p.Role == inboundmove.Destination {
				switch {
				case errors.Is(err, gorm.ErrRecordNotFound):
					return 0, nil
				case err == nil:
					return 0, ErrMoveDestinationConflict
				default:
					return 0, err
				}
			}
			if err != nil {
				return 0, err
			}
			if row.NodeID != nil || !moveSupportsProtocol(row.Protocol) {
				return 0, inboundmove.ErrInvalidPlan
			}
			return row.Id, inboundmove.CheckInboundFence(ctx, tx, row.Id)
		})
		return err
	})
	return receipt, err
}

func moveSupportsProtocol(protocol model.Protocol) bool {
	switch protocol {
	case model.VLESS, model.VMESS, model.Trojan, model.Shadowsocks, model.HTTP, model.Mixed,
		model.Tunnel, model.WireGuard, model.Hysteria, model.MASQUE, "tun":
		return true
	default:
		return false
	}
}

func ApplyInboundMoveParticipant(ctx context.Context, intent inboundmove.ParticipantIntent, payload *MoveStagePayload, recoverRuntime bool) (receipt model.InboundMoveParticipant, action model.InboundMoveParticipantAction, err error) {
	if !intent.Participant.KeepDisabled || (payload != nil) != (intent.Step == inboundmove.StageDestination) {
		return receipt, action, inboundmove.ErrInvalidPlan
	}
	if payload != nil && (payload.Inbound.Enable || payload.Inbound.NodeID != nil ||
		"tag:"+payload.Inbound.Tag != intent.Participant.Resource || !moveSupportsProtocol(payload.Inbound.Protocol)) {
		return receipt, action, inboundmove.ErrInvalidPlan
	}
	// Serialize move-only actions with abort, including a late stage request.
	moveParticipantRuntimeMu.Lock()
	defer moveParticipantRuntimeMu.Unlock()
	if intent.Step == inboundmove.AbortBeforeCutover {
		if recoverRuntime {
			return receipt, action, inboundmove.ErrInvalidPlan
		}
		return abortMoveParticipant(ctx, intent)
	}
	runtimeStep := intent.Step == inboundmove.QuiesceSource || intent.Step == inboundmove.VerifyDestination
	if recoverRuntime && !runtimeStep {
		return receipt, action, inboundmove.ErrInvalidPlan
	}
	result := intent.RequestDigest
	if runtimeStep {
		result = ""
	}
	var applied bool
	err = submitTrafficWrite(func() error {
		state := &serializedTx{}
		txCtx := context.WithValue(ctx, serializedTxContextKey{}, state)
		receipt, action, applied, err = inboundmove.ApplyParticipantStep(txCtx, database.GetDB(), intent, result,
			func(tx *gorm.DB, current *model.InboundMoveParticipant) error {
				return moveParticipantDatabaseStep(tx, current, intent, payload)
			})
		if err == nil {
			withdrawClientTombstones(state.takenClientEmails...)
		}
		return err
	})
	if recoverRuntime && errors.Is(err, inboundmove.ErrActionUncertain) {
		receipt, _, err = inboundmove.ReadPeerStepStatus(ctx, database.GetDB(), intent)
		if err != nil {
			return receipt, action, err
		}
		checked, evidence, err := confirmMoveParticipantRuntime(ctx, intent, receipt, false)
		if intent.Step == inboundmove.QuiesceSource && errors.Is(err, xray.ErrInboundStillListening) {
			return confirmMoveParticipantRuntime(ctx, intent, receipt, true)
		}
		return checked, evidence, err
	}
	if err == nil && !applied && recoverRuntime && intent.Step == inboundmove.VerifyDestination {
		// An old acknowledgement is not fresh runtime evidence. While the
		// reservation is still held, verify the same inactive destination.
		return confirmMoveParticipantRuntime(ctx, intent, receipt, false)
	}
	if err != nil || !applied {
		return receipt, action, err
	}
	InvalidateSubData()
	if runtimeStep {
		return confirmMoveParticipantRuntime(ctx, intent, receipt, intent.Step == inboundmove.QuiesceSource)
	}
	return receipt, action, nil
}

func confirmMoveParticipantRuntime(ctx context.Context, intent inboundmove.ParticipantIntent, receipt model.InboundMoveParticipant, detach bool) (model.InboundMoveParticipant, model.InboundMoveParticipantAction, error) {
	db := database.GetDB()
	row, err := readMoveParticipantInbound(db.WithContext(ctx), &receipt)
	if err != nil {
		return receipt, model.InboundMoveParticipantAction{}, err
	}
	if row.Enable {
		return receipt, model.InboundMoveParticipantAction{}, inboundmove.ErrIdentityMismatch
	}
	if err := checkMoveSourceListener(ctx, row.Tag, detach); err != nil {
		return receipt, model.InboundMoveParticipantAction{}, err
	}
	if err := inboundmove.ConfirmParticipantAction(ctx, db, intent, intent.RequestDigest); err != nil {
		return receipt, model.InboundMoveParticipantAction{}, err
	}
	return inboundmove.ReadPeerStepStatus(ctx, db, intent)
}

func moveParticipantDatabaseStep(tx *gorm.DB, receipt *model.InboundMoveParticipant, intent inboundmove.ParticipantIntent, payload *MoveStagePayload) error {
	step := intent.Step
	if step == inboundmove.StageDestination {
		return stageMoveParticipantInbound(tx, receipt, payload)
	}
	if step == inboundmove.ReleaseSource {
		return nil // The preceding cleanup and its receipt committed together.
	}
	row, err := readMoveParticipantInbound(tx, receipt)
	if err != nil {
		return err
	}
	if step == inboundmove.QuiesceSource || step == inboundmove.CleanupSource {
		var capture model.InboundMoveParticipantAction
		if err := tx.Where("operation_id = ? AND role = ? AND step = ? AND epoch = ?", receipt.OperationID, receipt.Role, inboundmove.CaptureSource, receipt.Epoch).
			Take(&capture).Error; err != nil {
			return err
		}
		if err := verifyMoveSourceConfig(tx, &row, capture.ResultDigest); err != nil {
			return err
		}
	}
	switch step {
	case inboundmove.CaptureSource:
		return verifyMoveSourceConfig(tx, &row, intent.RequestDigest)
	case inboundmove.QuiesceSource:
		return tx.Model(&row).Update("enable", false).Error
	case inboundmove.CleanupSource:
		if row.Enable {
			return inboundmove.ErrInvalidPhase
		}
		_, err := (&InboundService{}).deleteInboundRow(tx, row.Id)
		return err
	case inboundmove.ValidateDestination, inboundmove.VerifyDestination, inboundmove.ReleaseDestination:
		if row.Enable {
			return inboundmove.ErrInvalidPhase
		}
		if step == inboundmove.ValidateDestination {
			return checkMovedToNode(tx, &row)
		}
		return nil
	default:
		return inboundmove.ErrInvalidPhase
	}
}

func readMoveParticipantInbound(tx *gorm.DB, receipt *model.InboundMoveParticipant) (row model.Inbound, err error) {
	if receipt.LocalInboundID <= 0 || receipt.ActiveResource == nil {
		return row, inboundmove.ErrInvalidPhase
	}
	if err := tx.Take(&row, receipt.LocalInboundID).Error; err != nil {
		return row, err
	}
	if row.NodeID != nil || "tag:"+row.Tag != receipt.Resource || !moveSupportsProtocol(row.Protocol) {
		return row, inboundmove.ErrIdentityMismatch
	}
	return row, nil
}

func stageMoveParticipantInbound(tx *gorm.DB, receipt *model.InboundMoveParticipant, payload *MoveStagePayload) error {
	if receipt.LocalInboundID != 0 || payload == nil {
		return inboundmove.ErrInvalidPhase
	}
	row := payload.Inbound
	row.Id = 0
	if err := checkMovedToNode(tx, &row); err != nil {
		return err
	}
	if err := guardMoveClientIdentities(tx, receipt.CoordinatorGUID, payload.Clients); err != nil {
		return err
	}
	row.Id, row.Up, row.Down = 0, 0, 0
	row.ClientStats, row.OriginNodeGuid = nil, ""
	if err := tx.Model(&model.User{}).Order("id").Select("id").Limit(1).Scan(&row.UserId).Error; err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(row.Settings), &fields); err != nil || fields == nil {
		return inboundmove.ErrInvalidPlan
	}
	for i := range payload.Clients {
		payload.Clients[i] = payload.Clients[i].ForOtherPanel()
	}
	if len(payload.Clients) > 0 {
		clients, err := json.Marshal(payload.Clients)
		if err != nil {
			return err
		}
		fields["clients"] = clients
	}
	settings, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	row.Settings = string(settings)
	if err := tx.Omit("ClientStats").Create(&row).Error; err != nil {
		return err
	}
	moveClientSvc := &ClientService{
		FromNodeSync: strings.TrimSpace(receipt.CoordinatorGUID) != "",
		MasterGuid:   strings.TrimSpace(receipt.CoordinatorGUID),
		WriteOrigin:  ClientWriteOriginInternal,
	}
	if err := moveClientSvc.SyncInbound(tx, row.Id, payload.Clients); err != nil {
		return err
	}
	if err := createMoveClientStats(tx, row.Id, payload.Clients); err != nil {
		return err
	}
	return tx.Model(receipt).Update("local_inbound_id", row.Id).Error
}

// checkMovedToNode takes from another panel's move only what a push of it could bring.
func checkMovedToNode(tx *gorm.DB, row *model.Inbound) error {
	if !nodeEligibleProtocols[row.Protocol] {
		return inboundmove.ErrInvalidPlan
	}
	return checkMoveStageDestination(tx, row)
}

func checkMoveStageDestination(tx *gorm.DB, row *model.Inbound) error {
	// It was set up for another server: a path, socket or address of its own is another one here.
	if err := validateInboundEnvRefs(row); err != nil {
		return errors.Join(inboundmove.ErrHostBoundSetting, err)
	}
	err := validateHostReaches(tx, row, nil)
	if _, refused := errors.AsType[wirecodec.InboundConfigRejection](err); refused {
		return errors.Join(inboundmove.ErrHostBoundSetting, err)
	}
	if err != nil {
		return err
	}
	return checkMoveFits(tx, row)
}

// checkMoveFits reports whether this panel can run row, and has its port free.
func checkMoveFits(tx *gorm.DB, row *model.Inbound) error {
	conflict, err := checkPortConflictTx(tx, row, row.Id)
	if err != nil {
		return err
	}
	if conflict != nil {
		return ErrMoveDestinationConflict
	}
	// KeepDisabled stages a draft. The hosting panel checks credentials on activation.
	for _, validate := range []func(string) error{validateFinalMaskRealityCombo, validateFinalMaskXmc, validateFinalMaskSalamander, validateXDriveStorage} {
		if err := validate(row.StreamSettings); err != nil {
			return err
		}
	}
	return validateInboundBuildInput(row)
}

func CheckInboundMoveParticipant(ctx context.Context, p inboundmove.ParticipantRequest, payload *MoveStagePayload, sourceDigest string) error {
	tag, ok := strings.CutPrefix(p.Resource, "tag:")
	if !ok || tag == "" || !p.KeepDisabled {
		return inboundmove.ErrInvalidPlan
	}
	db := database.GetDB().WithContext(ctx)
	switch p.Role {
	case inboundmove.Source:
		if payload != nil || p.ExpectedLocalID <= 0 {
			return inboundmove.ErrInvalidPlan
		}
		process := currentXrayProcess()
		if process == nil || !process.IsRunning() {
			return ErrXrayNotRunning
		}
		return readNodeSnapshot(db, func(tx *gorm.DB) error {
			var source model.Inbound
			if err := tx.Take(&source, p.ExpectedLocalID).Error; err != nil {
				return err
			}
			if source.Tag != tag || source.NodeID != nil || !moveSupportsProtocol(source.Protocol) {
				return inboundmove.ErrIdentityMismatch
			}
			return verifyMoveSourceConfig(tx, &source, sourceDigest)
		})
	case inboundmove.Destination:
		if payload == nil || payload.Inbound.Tag != tag || payload.Inbound.Enable || payload.Inbound.NodeID != nil ||
			!moveSupportsProtocol(payload.Inbound.Protocol) {
			return inboundmove.ErrInvalidPlan
		}
		var found int64
		if err := db.Model(&model.Inbound{}).Where("tag = ?", tag).Count(&found).Error; err != nil {
			return err
		}
		if found != 0 {
			return ErrMoveDestinationConflict
		}
		if err := checkMovedToNode(db, &payload.Inbound); err != nil {
			return err
		}
		if err := guardMoveClientIdentities(db, p.CoordinatorGUID, payload.Clients); err != nil {
			return err
		}
		return checkMoveSourceListener(ctx, tag, false)
	default:
		return inboundmove.ErrInvalidPlan
	}
}

// guardMoveClientIdentities refuses clients that are others here. The coordinator may change what it put here
// itself; of the rest a client keeps its subscription, and the credentials it is served with.
func guardMoveClientIdentities(tx *gorm.DB, coordinator string, clients []model.Client) error {
	byEmail := make(map[string]model.Client, len(clients))
	emails := make([]string, 0, len(clients))
	for _, client := range clients {
		if client.Email == "" || strings.TrimSpace(client.Email) != client.Email {
			return inboundmove.ErrInvalidPlan
		}
		if _, exists := byEmail[client.Email]; exists {
			return inboundmove.ErrInvalidPlan
		}
		byEmail[client.Email] = client
		emails = append(emails, client.Email)
	}
	identities, err := loadExistingClientIdentities(tx, clients)
	if err != nil {
		return err
	}
	for _, held := range identities {
		if _, same := byEmail[held.Email]; !same || held.Ambiguous {
			return ErrMoveDestinationConflict
		}
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var records []model.ClientRecord
		if err := tx.Where("email IN ?", batch).Find(&records).Error; err != nil {
			return err
		}
		var clashing []int
		for i := range records {
			record, incoming := &records[i], byEmail[records[i].Email]
			if coordinator != "" && record.ReplicaOwnerGuid == coordinator {
				continue
			}
			if record.SubID != incoming.SubID {
				return ErrMoveDestinationConflict
			}
			if credentialsClash(record, incoming.ToRecord()) {
				clashing = append(clashing, record.Id)
			}
		}
		var served int64
		if err := tx.Model(&model.ClientInbound{}).Where("client_id IN ?", clashing).Count(&served).Error; err != nil {
			return err
		}
		if served > 0 {
			return ErrMoveDestinationConflict
		}
	}
	return nil
}

// credentialsClash reports that both records name a credential, and not the same one. Each inbound has its
// own password for a client, so two of those do not clash.
func credentialsClash(a, b *model.ClientRecord) bool {
	for _, pair := range [][2]string{
		{a.UUID, b.UUID},
		{a.Auth, b.Auth},
		{a.Secret, b.Secret},
		{a.PublicKey, b.PublicKey},
		{a.PreSharedKey, b.PreSharedKey},
		{a.AllowedIPs, b.AllowedIPs},
	} {
		if pair[0] != "" && pair[1] != "" && pair[0] != pair[1] {
			return true
		}
	}
	return len(a.WireguardDevices) > 0 && len(b.WireguardDevices) > 0 && !reflect.DeepEqual(a.WireguardDevices, b.WireguardDevices)
}

func createMoveClientStats(tx *gorm.DB, inboundID int, clients []model.Client) error {
	stats := make([]xray.ClientTraffic, 0, len(clients))
	for _, client := range clients {
		stats = append(stats, xray.ClientTraffic{
			InboundId: inboundID, Email: client.Email, Enable: client.Enable, Total: client.TotalGB,
			ExpiryTime: client.ExpiryTime, Reset: client.Reset, ResetDay: client.ResetDay,
			ResetWeekday: client.ResetWeekday, ResetMax: client.ResetMax,
		})
	}
	if len(stats) == 0 {
		return nil
	}
	// The move can still be given up, so usage stays with the inbound that has it unless that is gone.
	home := gorm.Expr("CASE WHEN EXISTS (SELECT 1 FROM inbounds WHERE inbounds.id = client_traffics.inbound_id) " +
		"THEN client_traffics.inbound_id ELSE excluded.inbound_id END")
	return tx.Clauses(clientStatLimits(home)).CreateInBatches(&stats, 100).Error
}
