package database

import (
	"fmt"
	"log"

	"gorm.io/gorm"
)

const (
	sqliteMembershipIdentity   = "lower(hex(randomblob(16)))"
	postgresMembershipIdentity = "md5(random()::text || random()::text || random()::text || clock_timestamp()::text)"
)

// Set up identity assignment and repair surviving legacy rows before the
// initialized pool is published. DDL and repair share one write transaction.
func initializeClientInboundIncarnations(db *gorm.DB) error {
	return db.Transaction(installAndBackfillClientInboundIncarnations)
}

func installAndBackfillClientInboundIncarnations(tx *gorm.DB) error {
	expression := sqliteMembershipIdentity
	var statements []string
	if tx.Name() == DialectPostgres {
		expression = postgresMembershipIdentity
		statements = []string{
			`CREATE OR REPLACE FUNCTION set_client_inbound_incarnation() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF TG_OP = 'UPDATE' THEN
					IF (NEW.client_id, NEW.inbound_id) IS NOT DISTINCT FROM (OLD.client_id, OLD.inbound_id) THEN
						RETURN NEW;
					END IF;
				END IF;
				NEW.incarnation := ` + expression + `;
				RETURN NEW;
			END $$`,
			"DROP TRIGGER IF EXISTS client_inbounds_incarnation_insert ON client_inbounds",
			`CREATE TRIGGER client_inbounds_incarnation_insert
				BEFORE INSERT OR UPDATE OF client_id, inbound_id ON client_inbounds
				FOR EACH ROW EXECUTE FUNCTION set_client_inbound_incarnation()`,
		}
	} else {
		update := " UPDATE client_inbounds SET incarnation = " + expression +
			" WHERE client_id = NEW.client_id AND inbound_id = NEW.inbound_id; END"
		statements = []string{
			`CREATE TRIGGER IF NOT EXISTS client_inbounds_incarnation_insert
				AFTER INSERT ON client_inbounds BEGIN` + update,
			`CREATE TRIGGER IF NOT EXISTS client_inbounds_incarnation_rekey
				AFTER UPDATE OF client_id, inbound_id ON client_inbounds
				WHEN OLD.client_id IS NOT NEW.client_id OR OLD.inbound_id IS NOT NEW.inbound_id
				BEGIN` + update,
		}
	}
	for _, statement := range statements {
		if err := tx.Exec(statement).Error; err != nil {
			return fmt.Errorf("install client membership incarnation trigger: %w", err)
		}
	}

	// Change the identity column alone, leaving historical ownership and
	// accounting intact. A re-key or reinsert gets a new identity separately.
	backfill := tx.Exec("UPDATE client_inbounds SET incarnation = " + expression + " WHERE incarnation = ''")
	if backfill.Error != nil {
		return fmt.Errorf("backfill client membership incarnations: %w", backfill.Error)
	}
	var counts struct{ Total, Unresolved int64 }
	if err := tx.Raw(`SELECT COUNT(*) AS total, COUNT(CASE WHEN incarnation = '' THEN 1 END) AS unresolved
		FROM client_inbounds`).Scan(&counts).Error; err != nil {
		return fmt.Errorf("verify client membership incarnations: %w", err)
	}
	if counts.Unresolved != 0 {
		return fmt.Errorf("client membership incarnation repair incomplete: initialized=%d retained=%d unresolved=%d",
			backfill.RowsAffected, counts.Total-backfill.RowsAffected-counts.Unresolved, counts.Unresolved)
	}
	if backfill.RowsAffected > 0 {
		log.Printf("client membership incarnation repair: initialized=%d retained=%d unresolved=0",
			backfill.RowsAffected, counts.Total-backfill.RowsAffected)
	}
	return nil
}
