package inboundmove

import (
	"context"
	"errors"
	"slices"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

var ErrActionUncertain = errors.New("inbound move participant already recorded the action and requires status verification")

var (
	sourceSteps              = [...]Step{CaptureSource, QuiesceSource, AccountSource, CleanupSource, ReleaseSource}
	destinationSteps         = [...]Step{StageDestination, ValidateDestination, ActivateDestination, VerifyDestination, ReleaseDestination}
	disabledSourceSteps      = [...]Step{CaptureSource, QuiesceSource, CleanupSource, ReleaseSource}
	disabledDestinationSteps = [...]Step{StageDestination, ValidateDestination, VerifyDestination, ReleaseDestination}
)

type ParticipantIntent struct {
	Participant          ParticipantRequest
	Step                 Step
	RequestDigest        string
	AllowUnreservedAbort bool
}

// BeginParticipantAction records an intent before a runtime side effect may be attempted.
// The execute result is true only for the first claimant of that exact intent.
func BeginParticipantAction(ctx context.Context, db *gorm.DB, intent ParticipantIntent) (action model.InboundMoveParticipantAction, execute bool, err error) {
	_, action, execute, err = ApplyParticipantStep(ctx, db, intent, "", nil)
	return action, execute, err
}

// ApplyParticipantStep records a step and its SQL effects atomically. An empty result leaves the runtime action pending.
func ApplyParticipantStep(ctx context.Context, db *gorm.DB, intent ParticipantIntent, result string, apply func(*gorm.DB, *model.InboundMoveParticipant) error) (receipt model.InboundMoveParticipant, action model.InboundMoveParticipantAction, execute bool, err error) {
	p := intent.Participant
	steps := participantSteps(p)
	index := slices.Index(steps, intent.Step)
	if index < 0 || !validAuthority(p.Authority) || !validBinding(p.OperationID, intent.RequestDigest) ||
		(result != "" && (!validDigest(result) || intent.Step == AccountSource)) {
		return receipt, action, false, ErrInvalidPlan
	}
	err = write(ctx, db, func(tx *gorm.DB) error {
		var err error
		receipt, err = lockAuthorizedParticipant(tx, p)
		if err != nil {
			return err
		}
		action, err = readParticipantAction(tx, p, intent.Step)
		if err == nil {
			if action.RequestDigest != intent.RequestDigest {
				return ErrIdentityMismatch
			}
			if action.ResultDigest == "" {
				return ErrActionUncertain
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if receipt.ActiveResource == nil {
			return ErrInvalidPhase
		}
		if index > 0 {
			if err := requireAcknowledgedParticipantStep(tx, p, steps[index-1]); err != nil {
				return err
			}
		}
		action = model.InboundMoveParticipantAction{
			OperationID: p.OperationID, Role: p.Role, Epoch: p.Epoch,
			Step: string(intent.Step), RequestDigest: intent.RequestDigest, ResultDigest: result,
		}
		if err := tx.Create(&action).Error; err != nil {
			return err
		}
		if apply != nil {
			if err := apply(tx, &receipt); err != nil {
				return err
			}
		}
		if result != "" && (intent.Step == ReleaseSource || intent.Step == ReleaseDestination) {
			if err := tx.Model(&receipt).Update("active_resource", nil).Error; err != nil {
				return err
			}
		}
		execute = true
		return nil
	})
	if err != nil {
		return model.InboundMoveParticipant{}, model.InboundMoveParticipantAction{}, false, err
	}
	return receipt, action, execute, nil
}

// ConfirmParticipantAction records evidence verified by the runtime driver for this exact intent.
func ConfirmParticipantAction(ctx context.Context, db *gorm.DB, intent ParticipantIntent, resultDigest string) error {
	p := intent.Participant
	if !slices.Contains(participantSteps(p), intent.Step) || !validAuthority(p.Authority) ||
		!validBinding(p.OperationID, intent.RequestDigest) || !validDigest(resultDigest) {
		return ErrInvalidPlan
	}
	return write(ctx, db, func(tx *gorm.DB) error {
		receipt, err := lockAuthorizedParticipant(tx, p)
		if err != nil {
			return err
		}
		action, err := readParticipantAction(tx, p, intent.Step)
		if err != nil {
			return err
		}
		if action.RequestDigest != intent.RequestDigest {
			return ErrIdentityMismatch
		}
		if action.ResultDigest != "" {
			if action.ResultDigest != resultDigest {
				return ErrIdentityMismatch
			}
			return nil
		}
		if receipt.ActiveResource == nil || (intent.Step == AccountSource && receipt.SourceBatchID == "") {
			return ErrInvalidPhase
		}
		if intent.Step == ReleaseSource || intent.Step == ReleaseDestination {
			if err := tx.Model(&receipt).Update("active_resource", nil).Error; err != nil {
				return err
			}
		}
		return tx.Model(&action).Update("result_digest", resultDigest).Error
	})
}

// ReadParticipantAction returns historical evidence rather than execution authorization.
func ReadParticipantAction(ctx context.Context, db *gorm.DB, intent ParticipantIntent) (model.InboundMoveParticipantAction, error) {
	p := intent.Participant
	db = db.WithContext(ctx)
	if _, err := ReadParticipant(ctx, db, p); err != nil {
		return model.InboundMoveParticipantAction{}, err
	}
	result, err := readParticipantAction(db, p, intent.Step)
	if err == nil && result.RequestDigest != intent.RequestDigest {
		return model.InboundMoveParticipantAction{}, ErrIdentityMismatch
	}
	return result, err
}

// ReadPeerStepStatus checks the current enrollment and reads participant and
// step evidence together. A reader never creates or advances either receipt.
func ReadPeerStepStatus(ctx context.Context, db *gorm.DB, intent ParticipantIntent) (receipt model.InboundMoveParticipant, action model.InboundMoveParticipantAction, err error) {
	p := intent.Participant
	allowedStep := slices.Contains(participantSteps(p), intent.Step) || (p.KeepDisabled && intent.Step == AbortBeforeCutover)
	if !validAuthority(p.Authority) || !validBinding(p.OperationID, p.SnapshotDigest) ||
		(intent.Step == "" && intent.RequestDigest != "") ||
		(intent.Step != "" && (!allowedStep || !validDigest(intent.RequestDigest))) {
		return receipt, action, ErrInvalidPlan
	}
	err = write(ctx, db, func(tx *gorm.DB) error {
		receipt, err = lockAuthorizedParticipant(tx, p)
		if err != nil || intent.Step == "" {
			return err
		}
		action, err = readParticipantAction(tx, p, intent.Step)
		if err == nil && action.RequestDigest != intent.RequestDigest {
			return ErrIdentityMismatch
		}
		return err
	})
	if err != nil {
		return model.InboundMoveParticipant{}, model.InboundMoveParticipantAction{}, err
	}
	return receipt, action, nil
}

func lockAuthorizedParticipant(tx *gorm.DB, p ParticipantRequest) (model.InboundMoveParticipant, error) {
	var receipt model.InboundMoveParticipant
	if err := authorizePeerAction(tx, p); err != nil {
		return receipt, err
	}
	found, err := findParticipant(locked(tx), p, &receipt)
	if err == nil && !found {
		err = gorm.ErrRecordNotFound
	}
	return receipt, err
}

func readParticipantAction(db *gorm.DB, p ParticipantRequest, step Step) (action model.InboundMoveParticipantAction, err error) {
	err = db.Where("operation_id = ? AND role = ? AND step = ?", p.OperationID, p.Role, step).Take(&action).Error
	if err == nil && action.Epoch != p.Epoch {
		err = ErrIdentityMismatch
	}
	return action, err
}

func requireAcknowledgedParticipantStep(db *gorm.DB, p ParticipantRequest, step Step) error {
	prior, err := readParticipantAction(db, p, step)
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && prior.ResultDigest == "") {
		return ErrInvalidPhase
	}
	return err
}

func participantSteps(p ParticipantRequest) []Step {
	switch p.Role {
	case Source:
		if p.KeepDisabled {
			return disabledSourceSteps[:]
		}
		return sourceSteps[:]
	case Destination:
		if p.KeepDisabled {
			return disabledDestinationSteps[:]
		}
		return destinationSteps[:]
	default:
		return nil
	}
}
