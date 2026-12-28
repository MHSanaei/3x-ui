package database

import (
	"fmt"

	"gorm.io/gorm"
)

const configSequenceName = "node_config_sequence"

// ConfigSequence counts this panel's config changes and only ever grows, so a master that
// sees it drop knows the database went back to an older backup.
func ConfigSequence(tx *gorm.DB) (int64, error) {
	column := "value"
	if tx.Name() == DialectPostgres {
		column = "last_value"
	}
	var value int64
	err := tx.Raw(fmt.Sprintf("SELECT %s FROM %s", column, configSequenceName)).Scan(&value).Error
	return value, err
}

// RestartConfigSequence takes the count back after a restore: the data can come from a file that holds
// no count of its own, or one from another panel that is ahead of what a master saw here.
func RestartConfigSequence(tx *gorm.DB) error {
	if tx.Name() == DialectPostgres {
		return tx.Exec("SELECT setval('" + configSequenceName + "', 1)").Error
	}
	return tx.Exec("UPDATE " + configSequenceName + " SET value = 1").Error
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
