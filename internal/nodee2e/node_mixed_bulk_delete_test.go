package nodee2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestNodeMixedBulkDeleteRecreationAccounting(t *testing.T) {
	bin := panelBinary(t)
	old := os.Getenv("XUI_NODE_E2E_OLD_BINARY")
	if old == "" {
		t.Skip("requires a baseline panel")
	}
	master := newPanel(t, bin, "bulk-delete-master")
	peer := newPanel(t, old, "bulk-delete-legacy")
	master.start()
	peer.start()

	const email = "bulk-recreated"
	port := freePort(t)
	peer.call(http.MethodPost, "/panel/api/inbounds/add",
		vlessInbound("bulk-delete-inbound", port, nil, vlessClient("bulk-keeper"), vlessClient(email)))
	writeUsage := func(up, down int64) {
		peer.call(http.MethodPost, "/panel/api/clients/updateTraffic/"+email, map[string]any{"upload": up, "download": down})
	}
	writeUsage(700, 800)
	enrollTrafficNode(t, master, peer)
	var inboundID int
	db, closeDB := master.openDB(true)
	defer closeDB()
	baseline := func() (model.NodeClientTraffic, int64) {
		var rows []model.NodeClientTraffic
		if err := db.Where("email = ?", email).Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 {
			return rows[0], 1
		}
		return model.NodeClientTraffic{}, int64(len(rows))
	}
	eventually(t, settleTimeout, "master receives original baseline", func() (bool, string) {
		inbound, exists := master.inboundOnPort(port)
		if exists {
			inboundID = inbound.Id
		}
		row, count := baseline()
		return exists && count == 1 && row.Up == 700 && row.Down == 800, fmt.Sprintf("inbound=%t baseline=%+v", exists, row)
	})
	master.call(http.MethodPost, "/panel/api/inbounds/pushClientTraffics", map[string]any{
		"masterGuid": "old-upstream", "traffics": []map[string]any{{"email": email, "up": 900}},
	})
	peer.stop()
	var result struct{ Deleted, SkippedCount int }
	data := master.call(http.MethodPost, "/panel/api/clients/bulkDel", map[string]any{"emails": []string{email}})
	if err := json.Unmarshal(data, &result); err != nil || result.Deleted != 1 || result.SkippedCount != 0 {
		t.Fatalf("bulk delete = %s, err=%v", data, err)
	}
	countGlobal := func() int64 {
		var count int64
		if err := db.Model(&model.ClientGlobalTraffic{}).Where("email = ?", email).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}
	var pending int64
	if err := db.Model(&model.NodePendingClientDelete{}).Where("email = ?", email).Count(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if _, count := baseline(); count != 0 || countGlobal() != 0 || pending != 1 {
		t.Fatalf("offline delete retained an old counter or lost its pending delete. Baselines=%d pending=%d", count, pending)
	}

	peer.start()
	eventually(t, settleTimeout, "legacy peer applies pending delete after reconnect", func() (bool, string) {
		ib, ok := peer.inboundOnPort(port)
		if err := db.Model(&model.NodePendingClientDelete{}).Where("email = ?", email).Count(&pending).Error; err != nil {
			t.Fatal(err)
		}
		return ok && ib.client(email) == nil && ib.client("bulk-keeper") != nil && pending == 0, fmt.Sprint(pending)
	})
	replacement := vlessClient(email)
	replacement["id"] = newUUID("new-bulk-identity")
	replacement["subId"] = "bulk-recreated-new"
	replacement["totalGB"] = 400
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": replacement, "inboundIds": []int{inboundID},
	})
	eventually(t, settleTimeout, "replacement establishes an empty baseline", func() (bool, string) {
		ib, ok := peer.inboundOnPort(port)
		row, count := baseline()
		return ok && ib.client(email) != nil && count == 1 && row.Up == 0 && row.Down == 0, fmt.Sprintf("baseline=%+v", row)
	})
	if up, down := panelTraffic(t, master, email); up != 0 || down != 0 || countGlobal() != 0 {
		t.Fatalf("replacement inherited usage %d/%d", up, down)
	}
	for _, usage := range [][2]int64{{17, 23}, {30, 47}} {
		writeUsage(usage[0], usage[1])
		eventually(t, settleTimeout, "master counts replacement usage", func() (bool, string) {
			up, down := panelTraffic(t, master, email)
			return up == usage[0] && down == usage[1], fmt.Sprintf("usage=%d/%d want=%v", up, down, usage)
		})
	}
}
