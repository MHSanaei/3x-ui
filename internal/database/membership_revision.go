package database

import (
	"fmt"

	"gorm.io/gorm"
)

const membershipRevisionTable = "inbound_membership_revisions"

type membershipTrigger struct {
	table, event, reference, changed string
}

func postgresMembershipTriggers() []membershipTrigger {
	const columns = "client_id, inbound_id, flow_override, password, created_at"
	update := fmt.Sprintf(`SELECT inbound_id FROM (
		(SELECT %s FROM old_links EXCEPT SELECT %s FROM new_links)
		UNION
		(SELECT %s FROM new_links EXCEPT SELECT %s FROM old_links)
	) AS changes GROUP BY inbound_id`, columns, columns, columns, columns)
	return []membershipTrigger{
		{"client_inbounds", "insert", "REFERENCING NEW TABLE AS new_links", "SELECT DISTINCT inbound_id FROM new_links"},
		{"client_inbounds", "delete", "REFERENCING OLD TABLE AS old_links", "SELECT DISTINCT inbound_id FROM old_links"},
		{"client_inbounds", "update", "REFERENCING OLD TABLE AS old_links NEW TABLE AS new_links", update},
		{"client_inbounds", "truncate", "", "SELECT id AS inbound_id FROM inbounds"},
		{"inbounds", "insert", "REFERENCING NEW TABLE AS new_inbounds", "SELECT id AS inbound_id FROM new_inbounds"},
		{"inbounds", "delete", "REFERENCING OLD TABLE AS old_inbounds", ""},
		{"inbounds", "truncate", "", ""},
	}
}

func membershipTriggerName(table, event string) string {
	return "membership_revision_" + table + "_" + event
}

func dropMembershipRevisionTriggers(tx *gorm.DB) error {
	for _, trigger := range postgresMembershipTriggers() {
		name := membershipTriggerName(trigger.table, trigger.event)
		statement := "DROP TRIGGER IF EXISTS " + name
		if tx.Name() == DialectPostgres {
			if !tx.Migrator().HasTable(trigger.table) {
				continue
			}
			statement += " ON " + trigger.table
		}
		if err := tx.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}

// Tokens live outside the inbound rows so membership changes do not acquire
// extra locks on the hot inbound traffic counters.
func migrateMembershipRevisions(tx *gorm.DB) error {
	if !tx.Migrator().HasTable("inbounds") || !tx.Migrator().HasTable("client_inbounds") {
		return nil
	}
	if err := dropMembershipRevisionTriggers(tx); err != nil {
		return err
	}
	if err := tx.Exec("CREATE TABLE IF NOT EXISTS " + membershipRevisionTable +
		" (inbound_id BIGINT NOT NULL PRIMARY KEY, revision TEXT NOT NULL)").Error; err != nil {
		return err
	}
	if err := tx.Exec("DELETE FROM " + membershipRevisionTable + " WHERE inbound_id NOT IN (SELECT id FROM inbounds)").Error; err != nil {
		return err
	}
	revision := "lower(hex(randomblob(16)))"
	if tx.Name() == DialectPostgres {
		revision = "md5(random()::text || clock_timestamp()::text)"
		if err := installPostgresMembershipTriggers(tx, revision); err != nil {
			return err
		}
	} else if err := installSQLiteMembershipTriggers(tx, revision); err != nil {
		return err
	}
	// Regenerate tokens after model DDL and imports, even when the rows survived.
	return tx.Exec(writeMembershipRevisions("SELECT id AS inbound_id FROM inbounds", revision)).Error
}

func writeMembershipRevisions(ids, revision string) string {
	return "INSERT INTO " + membershipRevisionTable + " (inbound_id, revision) " +
		"SELECT i.id, " + revision + " FROM inbounds i JOIN (" + ids + ") affected ON affected.inbound_id = i.id " +
		"ORDER BY i.id ON CONFLICT (inbound_id) DO UPDATE SET revision = excluded.revision"
}

func installPostgresMembershipTriggers(tx *gorm.DB, revision string) error {
	for _, trigger := range postgresMembershipTriggers() {
		name := membershipTriggerName(trigger.table, trigger.event)
		var body string
		switch {
		case trigger.changed != "":
			body = writeMembershipRevisions(trigger.changed, revision)
		case trigger.event == "delete":
			body = "DELETE FROM " + membershipRevisionTable + " WHERE inbound_id IN (SELECT id FROM old_inbounds)"
		default:
			body = "DELETE FROM " + membershipRevisionTable
		}
		body += "; " + advanceConfigSequence(tx.Name())
		if err := tx.Exec(fmt.Sprintf("CREATE OR REPLACE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN %s; RETURN NULL; END; $$", name, body)).Error; err != nil {
			return err
		}
		statement := fmt.Sprintf("CREATE TRIGGER %s AFTER %s ON %s %s FOR EACH STATEMENT EXECUTE FUNCTION %s()",
			name, trigger.event, trigger.table, trigger.reference, name)
		if err := tx.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}

func installSQLiteMembershipTriggers(tx *gorm.DB, revision string) error {
	update := writeMembershipRevisions("SELECT OLD.inbound_id AS inbound_id UNION SELECT NEW.inbound_id", revision)
	for _, trigger := range []struct{ table, event, when, body string }{
		{"client_inbounds", "insert", "", writeMembershipRevisions("SELECT NEW.inbound_id AS inbound_id", revision)},
		{"client_inbounds", "delete", "", writeMembershipRevisions("SELECT OLD.inbound_id AS inbound_id", revision)},
		{"client_inbounds", "update", "WHEN NEW.client_id IS NOT OLD.client_id OR NEW.inbound_id IS NOT OLD.inbound_id OR NEW.flow_override IS NOT OLD.flow_override OR NEW.password IS NOT OLD.password OR NEW.created_at IS NOT OLD.created_at", update},
		{"inbounds", "insert", "", writeMembershipRevisions("SELECT NEW.id AS inbound_id", revision)},
		{"inbounds", "delete", "", "DELETE FROM " + membershipRevisionTable + " WHERE inbound_id = OLD.id"},
	} {
		name := membershipTriggerName(trigger.table, trigger.event)
		statement := fmt.Sprintf("CREATE TRIGGER %s AFTER %s ON %s %s BEGIN %s; %s; END",
			name, trigger.event, trigger.table, trigger.when, trigger.body, advanceConfigSequence(tx.Name()))
		if err := tx.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}
