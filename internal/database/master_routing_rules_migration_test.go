package database

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestMasterRoutingRulesColumnBackfillsLegacyNULLs(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "x-ui.db")
	legacy, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{
		"CREATE TABLE nodes (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE, address TEXT, port INTEGER, api_token TEXT, status TEXT, master_routing_rules TEXT)",
		"INSERT INTO nodes (name, address, port, api_token, status, master_routing_rules) VALUES ('legacy', '127.0.0.1', 2053, 'token', 'online', NULL)",
	} {
		if _, err := legacy.Exec(ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("XUI_DB_FOLDER", filepath.Dir(dbPath))
	t.Setenv("XUI_DB_TYPE", "sqlite")
	if err := InitDB(dbPath); err != nil {
		t.Fatalf("InitDB legacy schema: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB() })

	var nulls int64
	if err := GetDB().Model(&model.Node{}).Where("master_routing_rules IS NULL").Count(&nulls).Error; err != nil {
		t.Fatal(err)
	}
	if nulls != 0 {
		t.Fatalf("nodes with NULL master_routing_rules = %d, want 0", nulls)
	}
	var node model.Node
	if err := GetDB().First(&node, 1).Error; err != nil {
		t.Fatalf("scan legacy node: %v", err)
	}
	if node.MasterRoutingRules != "" {
		t.Fatalf("legacy node policy = %q, want empty string", node.MasterRoutingRules)
	}
}
