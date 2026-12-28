package service

import (
	"reflect"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

func TestSlimInboundListReusesOnlyTheMatchingSettingsRevision(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("slim_settings")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	setupBulkDB(t)
	db := database.GetDB()
	fixtures := []string{
		"{\"clients\":[{\"email\":\"Shared@test\",\"enable\":true,\"comment\":\"keep\",\"id\":\"discard\"}],\"decryption\":\"none\"}",
		"{\"clients\":[null,7,{\"email\":\"Shared@test\",\"enable\":false,\"comment\":\"\"}],\"method\":\"custom\"}",
		"{broken",
		"{\"clients\":[]}",
	}
	for i, settings := range fixtures {
		if err := db.Create(&model.Inbound{UserId: 1, Port: 30000 + i, Tag: "slim-" + string(rune('a'+i)), Protocol: model.VLESS, Settings: settings, Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
	}
	var queries []string
	if err := db.Callback().Query().After("gorm:query").Register("test:slim_settings", func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" {
			queries = append(queries, tx.Statement.SQL.String())
		}
	}); err != nil {
		t.Fatal(err)
	}
	svc := new(InboundService)
	check := func() []*model.Inbound {
		t.Helper()
		rows, err := svc.GetInboundsSlim(1)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(rows))
		want := make([]string, 0, len(fixtures))
		for _, row := range rows {
			got = append(got, row.Settings)
		}
		for _, raw := range fixtures {
			want = append(want, slimSettingsClients(raw))
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("slim settings = %q, want %q", got, want)
		}
		return rows
	}
	first := check()
	queries = nil
	check()
	if len(queries) != 1 || strings.Contains(queries[0], "SELECT *") || strings.Contains(queries[0], "\"settings\"") || strings.Contains(queries[0], string(rune(96))+"settings"+string(rune(96))) {
		t.Fatalf("warm slim list still reads the full settings: %v", queries)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", first[0].Id).Update("up", 19).Error; err != nil {
		t.Fatal(err)
	}
	queries = nil
	if got := check()[0].Up; got != 19 || len(queries) != 1 {
		t.Fatalf("counter change should be visible without reloading settings: up=%d, queries=%v", got, queries)
	}
	fixtures[0] = "{\"clients\":[{\"email\":\"changed@test\",\"enable\":true}]}"
	if err := db.Exec("UPDATE inbounds SET settings = ? WHERE id = ?", fixtures[0], first[0].Id).Error; err != nil {
		t.Fatal(err)
	}
	queries = nil
	check()
	if len(queries) != 2 {
		t.Fatalf("one changed inbound should add a single batched read, got %v", queries)
	}
	full, err := svc.GetInbound(first[0].Id)
	if err != nil || full.Settings != fixtures[0] {
		t.Fatalf("full inbound lost its settings: %v", err)
	}
}
