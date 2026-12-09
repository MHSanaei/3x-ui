package database

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

type preIncarnationMembership struct {
	ClientId     int    `gorm:"primaryKey;column:client_id;index"`
	InboundId    int    `gorm:"primaryKey;column:inbound_id;index"`
	FlowOverride string `gorm:"column:flow_override"`
	CreatedAt    int64  `gorm:"column:created_at;autoCreateTime:milli"`
}

func (preIncarnationMembership) TableName() string { return "client_inbounds" }

func legacyMembershipFixture(t *testing.T, columnExists bool) (string, *gorm.DB) {
	t.Helper()
	release, err := testpg.IsolatePackage("membership_incarnation")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	path := filepath.Join(dir, "x-ui.db")
	var dialect gorm.Dialector = sqlite.Open(path)
	if config.GetDBKind() == DialectPostgres {
		dialect = postgres.Open(config.GetDBDSN())
	}
	legacy, err := gorm.Open(dialect, &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true, Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := legacy.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	t.Cleanup(func() { _ = CloseDB() })
	if err := legacy.AutoMigrate(&model.ClientRecord{}, &model.Inbound{}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Create(&[]model.Inbound{
		{Id: 21, Tag: "legacy-membership", Port: 18001}, {Id: 22, Tag: "legacy-membership-sibling", Port: 18002},
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := legacy.Create(&model.ClientRecord{Id: 41, Email: "legacy@fixture"}).Error; err != nil {
		t.Fatal(err)
	}
	if columnExists {
		err = legacy.AutoMigrate(&model.ClientInbound{})
	} else {
		err = legacy.AutoMigrate(&preIncarnationMembership{})
	}
	if err != nil {
		t.Fatal(err)
	}
	statements := []string{
		`INSERT INTO client_inbounds (client_id, inbound_id, flow_override, created_at)
			VALUES (41, 21, 'legacy-flow', 123), (41, 22, 'retain-flow', 456),
			       (42, 21, 'missing-owner', 789), (41, 99, 'missing-inbound', 999)`,
	}
	if columnExists {
		statements = append(statements, "UPDATE client_inbounds SET incarnation = 'previous-valid-token' WHERE inbound_id = 22")
	}
	for _, sql := range statements {
		if err := legacy.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	return path, legacy
}

func readMemberships(t *testing.T, db *gorm.DB) []model.ClientInbound {
	t.Helper()
	var rows []model.ClientInbound
	if err := db.Order("client_id, inbound_id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestClientInboundIncarnationUpgrade(t *testing.T) {
	for _, mode := range []string{"pre-column", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			mixed := mode == "mixed"
			path, _ := legacyMembershipFixture(t, mixed)
			if err := InitDB(path); err != nil {
				t.Fatal(err)
			}
			links := readMemberships(t, GetDB())
			want := []model.ClientInbound{
				{ClientId: 41, InboundId: 21, FlowOverride: "legacy-flow", CreatedAt: 123},
				{ClientId: 41, InboundId: 22, FlowOverride: "retain-flow", CreatedAt: 456},
				{ClientId: 42, InboundId: 21, FlowOverride: "missing-owner", CreatedAt: 789},
			}
			if len(links) != len(want) {
				t.Fatalf("legacy links after normal pruning = %d, want %d", len(links), len(want))
			}
			seen := make(map[string]bool)
			for i, link := range links {
				if link.Incarnation == "" || seen[link.Incarnation] {
					t.Fatal("legacy links need distinct nonempty identities")
				}
				seen[link.Incarnation] = true
				want[i].Incarnation = link.Incarnation
				if link != want[i] {
					t.Fatalf("membership %d changed outside its identity", i)
				}
			}
			if mixed && links[1].Incarnation != "previous-valid-token" {
				t.Fatal("migration rotated an existing identity")
			}
			for range 2 {
				if err := InitDB(path); err != nil {
					t.Fatal(err)
				}
				if got := readMemberships(t, GetDB()); !reflect.DeepEqual(got, links) {
					t.Fatal("reopening rotated membership identities")
				}
			}
			db := GetDB()
			var owners int64
			if err := db.Model(&model.ClientRecord{}).Where("id = ?", 42).Count(&owners).Error; err != nil || owners != 0 {
				t.Fatalf("legacy missing owner became a client: %d %v", owners, err)
			}
			if err := db.Create(&model.ClientInbound{ClientId: 42, InboundId: 22}).Error; err == nil {
				t.Fatal("direct insert bypassed the owner guard")
			}
			// A key change means a new membership even if it returns to its
			// original key. Flow-only and no-op key edits retain its identity.
			const predicate = "client_id = 41 AND inbound_id = 21"
			if err := db.Exec("UPDATE client_inbounds SET inbound_id = 21, flow_override = 'edited' WHERE " + predicate).Error; err != nil {
				t.Fatal(err)
			}
			if readMemberships(t, db)[0].Incarnation != links[0].Incarnation {
				t.Fatal("flow edit rotated the identity")
			}
			if err := db.Create(&model.ClientRecord{Id: 43, Email: "new-owner@fixture"}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("UPDATE client_inbounds SET client_id = 43 WHERE " + predicate).Error; err != nil {
				t.Fatal(err)
			}
			var moved model.ClientInbound
			if err := db.Where("client_id = 43 AND inbound_id = 21").Take(&moved).Error; err != nil {
				t.Fatal(err)
			}
			if moved.Incarnation == "" || seen[moved.Incarnation] {
				t.Fatal("rekey reused an existing membership identity")
			}
			if err := db.Exec("UPDATE client_inbounds SET client_id = 41 WHERE client_id = 43 AND inbound_id = 21").Error; err != nil {
				t.Fatal(err)
			}
			again := readMemberships(t, db)[0].Incarnation
			if again == "" || seen[again] || again == moved.Incarnation {
				t.Fatal("return to original key restored an obsolete identity")
			}
		})
	}
}

func TestClientInboundIncarnationFailureBlocksPublication(t *testing.T) {
	path, legacy := legacyMembershipFixture(t, true)
	block := []string{`CREATE TRIGGER fixture_block_incarnation BEFORE UPDATE OF incarnation ON client_inbounds
		WHEN OLD.client_id = 42 BEGIN SELECT RAISE(IGNORE); END`}
	remove := "DROP TRIGGER fixture_block_incarnation"
	if legacy.Name() == DialectPostgres {
		block = []string{
			`CREATE FUNCTION fixture_skip_incarnation() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN IF OLD.client_id = 42 THEN RETURN NULL; END IF; RETURN NEW; END $$`,
			`CREATE TRIGGER fixture_block_incarnation BEFORE UPDATE OF incarnation ON client_inbounds
			 FOR EACH ROW EXECUTE FUNCTION fixture_skip_incarnation()`,
		}
		remove += " ON client_inbounds"
	}
	for _, sql := range block {
		if err := legacy.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	generation := ConnectionGeneration()
	previousPool := GetDB()
	finished := false
	err := InitDBBeforePublish(path, func(*gorm.DB) error { finished = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "unresolved=1") || finished ||
		publishedDB.Load() != previousPool || ConnectionGeneration() != generation {
		t.Fatalf("partial repair reached admission: finished=%t error=%v", finished, err)
	}
	var empty int64
	if err := legacy.Model(&model.ClientInbound{}).Where("incarnation = ''").Count(&empty).Error; err != nil || empty != 2 {
		t.Fatalf("partial repair was not rolled back: blank=%d error=%v", empty, err)
	}
	if err := legacy.Exec(remove).Error; err != nil {
		t.Fatal(err)
	}
	if err := InitDB(path); err != nil {
		t.Fatal(err)
	}
	if err := GetDB().Model(&model.ClientInbound{}).Where("incarnation = ''").Count(&empty).Error; err != nil || empty != 0 {
		t.Fatalf("retry left blank=%d, error=%v", empty, err)
	}
}

func TestClientInboundIncarnationSQLiteBackupRestore(t *testing.T) {
	t.Setenv("XUI_DB_TYPE", "sqlite")
	source, _ := legacyMembershipFixture(t, false)
	dump := filepath.Join(t.TempDir(), "legacy.sql")
	if err := DumpSQLite(source, dump); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "restored.db")
	if err := RestoreSQLite(dump, restored); err != nil {
		t.Fatal(err)
	}
	if err := InitDB(restored); err != nil {
		t.Fatal(err)
	}
	links := readMemberships(t, GetDB())
	if len(links) != 3 || links[0].FlowOverride != "legacy-flow" || links[0].CreatedAt != 123 {
		t.Fatalf("restored memberships changed outside their identity: %d rows", len(links))
	}
	for _, row := range links {
		if row.Incarnation == "" {
			t.Fatal("an old backup left an empty membership identity")
		}
	}
}
