package database

import "gorm.io/gorm"

// SQLite can rebuild either table during AutoMigrate. Remove the cross-table
// triggers before DDL and recreate them against the final tables.
func dropSQLiteClientInboundOwnerGuard() error {
	if db.Name() != DialectSQLite {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("DROP TRIGGER IF EXISTS client_inbounds_owner_insert").Error; err != nil {
			return err
		}
		return tx.Exec("DROP TRIGGER IF EXISTS client_inbounds_owner_update").Error
	})
}

// Protect new memberships, including direct SQL inserts. On PostgreSQL the
// parent key lock conflicts with the lock held by explicit orphan cleanup.
// This guards inserts and re-keys only. It leaves existing dangling client
// links and client-row deletes to the separate repair and deletion paths.
func ensureClientInboundOwnerGuard() error {
	return db.Transaction(func(tx *gorm.DB) error {
		var statements []string
		if tx.Name() == DialectPostgres {
			statements = []string{
				`CREATE OR REPLACE FUNCTION check_client_inbound_owner() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					PERFORM 1 FROM clients WHERE id = NEW.client_id FOR KEY SHARE;
					IF NOT FOUND THEN
						RAISE EXCEPTION USING ERRCODE = '23503', MESSAGE = 'client membership has no owner';
					END IF;
					RETURN NEW;
				END $$`,
				"DROP TRIGGER IF EXISTS client_inbounds_owner ON client_inbounds",
				`CREATE TRIGGER client_inbounds_owner BEFORE INSERT OR UPDATE OF client_id ON client_inbounds
					FOR EACH ROW EXECUTE FUNCTION check_client_inbound_owner()`,
			}
		} else {
			statements = []string{
				`CREATE TRIGGER IF NOT EXISTS client_inbounds_owner_insert BEFORE INSERT ON client_inbounds
					WHEN NOT EXISTS (SELECT 1 FROM clients WHERE id = NEW.client_id)
					BEGIN SELECT RAISE(ABORT, 'client membership has no owner'); END`,
				`CREATE TRIGGER IF NOT EXISTS client_inbounds_owner_update BEFORE UPDATE OF client_id ON client_inbounds
					WHEN NOT EXISTS (SELECT 1 FROM clients WHERE id = NEW.client_id)
					BEGIN SELECT RAISE(ABORT, 'client membership has no owner'); END`,
			}
		}
		for _, sql := range statements {
			if err := tx.Exec(sql).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
