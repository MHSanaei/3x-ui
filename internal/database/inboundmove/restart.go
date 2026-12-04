package inboundmove

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	RestartStarted   = "started"
	RestartSucceeded = "succeeded"
	RestartFailed    = "failed"
)

var (
	ErrRestartUncertain = errors.New("a post-move restart was already started and its outcome is uncertain")
	ErrRestartRecorded  = errors.New("a post-move restart result was already recorded")
)

// BeginPostMoveRestart records the restart attempt before the caller touches the local core.
func BeginPostMoveRestart(ctx context.Context, db *gorm.DB, operationID string, epoch int64) (job model.InboundMoveJob, err error) {
	err = write(ctx, db, func(tx *gorm.DB) error {
		if err := lockLocalRestartAdmission(tx); err != nil {
			return err
		}
		if err := lockMoveJob(tx, operationID, epoch, &job); err != nil {
			return err
		}
		if job.KeepDisabled || job.Phase != Completed || job.ActiveInboundID != nil ||
			(job.SourceNodeID != 0 && job.DestinationNodeID != 0) {
			return ErrInvalidPhase
		}
		switch job.PostRestartState {
		case RestartStarted:
			return ErrRestartUncertain
		case RestartSucceeded, RestartFailed:
			return ErrRestartRecorded
		case "":
		default:
			return ErrInvalidPhase
		}
		if err := checkLocalRestartIdle(tx); err != nil {
			return err
		}
		if err := checkDestinationOwnership(tx, &job); err != nil {
			return err
		}
		var blocking int
		q := tx.Model(&model.InboundMoveJob{}).Select("1").
			Where("(active_inbound_id IS NOT NULL AND (source_node_id = 0 OR destination_node_id = 0)) OR (inbound_id = ? AND id > ? AND phase = ?)",
				job.InboundID, job.Epoch, Completed).Limit(1)
		if result := q.Scan(&blocking); result.Error != nil {
			return result.Error
		} else if result.RowsAffected != 0 {
			return ErrReserved
		}
		return tx.Model(&job).Update("post_restart_state", RestartStarted).Error
	})
	if err != nil {
		return model.InboundMoveJob{}, err
	}
	return job, nil
}

func FinishPostMoveRestart(ctx context.Context, db *gorm.DB, operationID string, epoch int64, succeeded bool) error {
	return write(ctx, db, func(tx *gorm.DB) error {
		if err := lockLocalRestartAdmission(tx); err != nil {
			return err
		}
		var job model.InboundMoveJob
		if err := lockMoveJob(tx, operationID, epoch, &job); err != nil {
			return err
		}
		if job.Phase != Completed {
			return ErrInvalidPhase
		}
		result := RestartFailed
		if succeeded {
			result = RestartSucceeded
		}
		switch job.PostRestartState {
		case result:
			return nil
		case RestartStarted:
			return tx.Model(&job).Update("post_restart_state", result).Error
		default:
			return ErrInvalidPhase
		}
	})
}

func lockLocalRestartAdmission(tx *gorm.DB) error {
	if tx.Name() != database.DialectPostgres {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(?)", int64(0x584d4f5652455354)).Error
}

func checkLocalRestartIdle(tx *gorm.DB) error {
	var started int
	result := tx.Model(&model.InboundMoveJob{}).Select("1").
		Where("post_restart_state = ?", RestartStarted).Limit(1).Scan(&started)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 0 {
		return ErrRestartUncertain
	}
	return nil
}
