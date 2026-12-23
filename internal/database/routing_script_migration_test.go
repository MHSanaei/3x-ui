package database

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// v3.10.0 could store a routing script. Every save of the Xray template is refused while one is there,
// and the form no longer has the field that cleared it.
func TestSeedersRemoveStoredRoutingScript(t *testing.T) {
	if err := InitDB(filepath.Join(t.TempDir(), "x-ui.db")); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	seedDNSOutboundTemplate(t, `{"routing":{"domainStrategy":"AsIs","script":"route.lua","rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},"dns":{"script":"dns.lua"}}`)
	if err := db.Where("seeder_name = ?", "RoutingScriptRemoved").Delete(&model.HistoryOfSeeders{}).Error; err != nil {
		t.Fatalf("clear seeder history: %v", err)
	}

	if err := runSeeders(false); err != nil {
		t.Fatalf("runSeeders: %v", err)
	}

	var got, want map[string]any
	if err := json.Unmarshal([]byte(storedDNSOutboundTemplate(t)), &got); err != nil {
		t.Fatalf("stored template: %v", err)
	}
	if err := json.Unmarshal([]byte(`{"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},"dns":{"script":"dns.lua"}}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stored template = %v, want %v", got, want)
	}
}
