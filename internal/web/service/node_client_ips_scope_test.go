package service

import (
	"fmt"
	"path/filepath"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Every IP report of every node runs this, so a read per known node made one minute's work
// grow with the square of the fleet.
func TestScopingANodesClientIpsDoesNotReadPerNode(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "ips.db"))
	if _, err := (&SettingService{}).GetPanelGuid(); err != nil {
		t.Fatal(err)
	}
	trees := map[string]map[string][]model.ClientIpEntry{"guid-1": {}, "guid-2": {}}
	reads := 0
	const callback = "test:count-reads"
	if err := db.Callback().Query().Before("gorm:query").Register(callback, func(*gorm.DB) { reads++ }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(callback) })
	readsOfOneReport := func() int {
		t.Helper()
		reads = 0
		kept, err := scopeNodeClientIps(db, &model.Node{Id: 1, Guid: "guid-1"}, trees)
		if err != nil {
			t.Fatal(err)
		}
		if _, foreign := kept["guid-2"]; foreign {
			t.Fatal("a node reported IPs under the identity of another node")
		}
		return reads
	}
	add := func(from, to int) {
		t.Helper()
		for id := from; id <= to; id++ {
			seedNodeRow(t, db, &model.Node{
				Id: id, Name: fmt.Sprintf("n%d", id), Address: "127.0.0.1", Port: 2053, ApiToken: "t", Enable: true,
				Guid: fmt.Sprintf("guid-%d", id),
			})
		}
	}
	add(1, 2)
	readsOfOneReport() // fills the settings cache
	few := readsOfOneReport()
	add(3, 12)
	if many := readsOfOneReport(); few == 0 || many != few {
		t.Fatalf("%d reads for 12 nodes and %d for 2, want the same", many, few)
	}
}
