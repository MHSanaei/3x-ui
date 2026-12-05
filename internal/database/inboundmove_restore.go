package database

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

var ErrInboundMoveRestoreHistory = errors.New("restore requires a backup that preserves the current inbound move history")

type InboundMoveRestoreHistory struct {
	jobs         []model.InboundMoveJob
	participants []model.InboundMoveParticipant
}

// ReadInboundMoveRestoreHistory runs after the caller has drained database work.
func ReadInboundMoveRestoreHistory(db *gorm.DB) (InboundMoveRestoreHistory, error) {
	var history InboundMoveRestoreHistory
	var active int64
	if err := db.Model(&model.InboundMoveJob{}).Where("keep_disabled = ? AND active_inbound_id IS NOT NULL", true).Count(&active).Error; err != nil {
		return history, err
	}
	if active != 0 {
		return history, ErrInboundMoveRestoreHistory
	}
	if err := db.Model(&model.InboundMoveParticipant{}).Where("keep_disabled = ? AND active_resource IS NOT NULL", true).Count(&active).Error; err != nil {
		return history, err
	}
	if active != 0 {
		return history, ErrInboundMoveRestoreHistory
	}
	if err := db.Select("operation_id, id, phase").Where("keep_disabled = ? AND phase IN ?", true, []string{"completed", "cancelled"}).Find(&history.jobs).Error; err != nil {
		return history, err
	}
	if err := db.Select("operation_id, role, epoch").
		Where("keep_disabled = ? AND active_resource IS NULL", true).Find(&history.participants).Error; err != nil {
		return history, err
	}
	return history, nil
}

func (h InboundMoveRestoreHistory) CheckSQLite(path string) error {
	if len(h.jobs)+len(h.participants) == 0 {
		return nil
	}
	db, err := gorm.Open(sqlite.Open("file:"+filepath.ToSlash(path)+"?mode=ro"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return errors.Join(ErrInboundMoveRestoreHistory, err)
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	for _, job := range h.jobs {
		var count int64
		err := db.Model(&model.InboundMoveJob{}).
			Where("operation_id = ? AND id = ? AND keep_disabled = ? AND phase = ?", job.OperationID, job.Epoch, true, job.Phase).
			Count(&count).Error
		if err != nil || count != 1 {
			return errors.Join(ErrInboundMoveRestoreHistory, err)
		}
	}
	for _, receipt := range h.participants {
		var count int64
		err := db.Model(&model.InboundMoveParticipant{}).
			Where("operation_id = ? AND role = ? AND epoch = ? AND keep_disabled = ? AND active_resource IS NULL", receipt.OperationID, receipt.Role, receipt.Epoch, true).
			Count(&count).Error
		if err != nil || count != 1 {
			return errors.Join(ErrInboundMoveRestoreHistory, err)
		}
	}
	return nil
}

// PostgresCommands keeps the archive and the receipt validation in the same transaction.
func (h InboundMoveRestoreHistory) PostgresCommands() (clear, verify string, err error) {
	if len(h.jobs)+len(h.participants) == 0 {
		return "", "", nil
	}
	var sql strings.Builder
	sql.WriteString("DO $$ BEGIN\n")
	for _, job := range h.jobs {
		operation, err := uuid.Parse(job.OperationID)
		if err != nil {
			return "", "", ErrInboundMoveRestoreHistory
		}
		if job.Phase != "completed" && job.Phase != "cancelled" {
			return "", "", ErrInboundMoveRestoreHistory
		}
		fmt.Fprintf(&sql, "IF NOT EXISTS (SELECT 1 FROM inbound_move_jobs WHERE operation_id = '%s' AND id = %d AND keep_disabled AND phase = '%s') THEN RAISE EXCEPTION 'backup is missing %s inbound move history'; END IF;\n",
			operation.String(), job.Epoch, job.Phase, job.Phase)
	}
	for _, receipt := range h.participants {
		operation, err := uuid.Parse(receipt.OperationID)
		if err != nil || (receipt.Role != "source" && receipt.Role != "destination") {
			return "", "", ErrInboundMoveRestoreHistory
		}
		fmt.Fprintf(&sql, "IF NOT EXISTS (SELECT 1 FROM inbound_move_participants WHERE operation_id = '%s' AND role = '%s' AND epoch = %d AND keep_disabled AND active_resource IS NULL) THEN RAISE EXCEPTION 'backup is missing inbound move participant history'; END IF;\n",
			operation.String(), receipt.Role, receipt.Epoch)
	}
	sql.WriteString("END $$;")
	// An old archive may leave newer tables untouched, which is not evidence of a compatible backup.
	return "DELETE FROM inbound_move_jobs WHERE keep_disabled; DELETE FROM inbound_move_participants WHERE keep_disabled;", sql.String(), nil
}
