package database

import (
	"fmt"
	"sync/atomic"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const configSequenceName = "node_config_sequence"

// ConfigDataSetting names the data of this database. Every restore gives it another name.
const ConfigDataSetting = "configDataId"

// configRun is the time since this process opened its database, and the name of the data in it.
type configRun struct {
	id, data string
	start    int64
}

var currentConfigRun atomic.Pointer[configRun]

func configSequence(tx *gorm.DB) (int64, error) {
	column := "value"
	if tx.Name() == DialectPostgres {
		column = "last_value"
	}
	var value int64
	err := tx.Raw(fmt.Sprintf("SELECT %s FROM %s", column, configSequenceName)).Scan(&value).Error
	return value, err
}

// ConfigMark is where this panel's configuration stands, for the masters that manage it.
func ConfigMark(tx *gorm.DB) (model.ConfigMark, error) {
	sequence, err := configSequence(tx)
	if err != nil {
		return model.ConfigMark{}, err
	}
	run := currentConfigRun.Load()
	if run == nil || run.data == "" {
		return model.ConfigMark{Sequence: sequence}, nil
	}
	return model.NewConfigMark(run.data, run.id, run.start, sequence), nil
}

// beginConfigRun takes the count before this process changes anything. Data without a count is older than
// anything a master saw of it.
func beginConfigRun(tx *gorm.DB) {
	query := "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?"
	if tx.Name() == DialectPostgres {
		query = "SELECT COUNT(*) WHERE to_regclass(?) IS NOT NULL"
	}
	run := &configRun{id: uuid.NewString()}
	var counted int64
	if tx.Raw(query, configSequenceName).Scan(&counted).Error == nil && counted != 0 {
		run.start, _ = configSequence(tx)
		run.data, _ = configDataName(tx)
	}
	currentConfigRun.Store(run)
}

func configDataName(tx *gorm.DB) (string, error) {
	var stored model.Setting
	err := tx.Where("key = ?", ConfigDataSetting).Limit(1).Find(&stored).Error
	return stored.Value, err
}

// nameConfigData gives data that has no name one: it is new, or from before a panel told of its mark.
func nameConfigData(tx *gorm.DB) error {
	name, err := configDataName(tx)
	if err != nil {
		return err
	}
	if name == "" {
		name = uuid.NewString()
		if err := tx.Create(&model.Setting{Key: ConfigDataSetting, Value: name}).Error; err != nil {
			return err
		}
	}
	if run := currentConfigRun.Load(); run != nil {
		currentConfigRun.Store(&configRun{id: run.id, data: name, start: run.start})
	}
	return nil
}

// RenameConfigData marks this data as restored, also for a master that asks only after the next restart.
func RenameConfigData(tx *gorm.DB) error {
	if err := tx.Where("key = ?", ConfigDataSetting).Delete(&model.Setting{}).Error; err != nil {
		return err
	}
	return nameConfigData(tx)
}

// On PostgreSQL a sequence keeps concurrent config writes from queueing on one row.
func migrateConfigSequence(tx *gorm.DB) error {
	if tx.Name() == DialectPostgres {
		return tx.Exec("CREATE SEQUENCE IF NOT EXISTS " + configSequenceName).Error
	}
	if err := tx.Exec("CREATE TABLE IF NOT EXISTS " + configSequenceName +
		" (id INTEGER NOT NULL PRIMARY KEY CHECK (id = 1), value BIGINT NOT NULL)").Error; err != nil {
		return err
	}
	return tx.Exec("INSERT INTO " + configSequenceName + " (id, value) VALUES (1, 1) ON CONFLICT (id) DO NOTHING").Error
}

// advanceConfigSequence is the trigger statement that counts one change.
func advanceConfigSequence(dialect string) string {
	if dialect == DialectPostgres {
		return "PERFORM nextval('" + configSequenceName + "')"
	}
	return "UPDATE " + configSequenceName + " SET value = value + 1"
}
