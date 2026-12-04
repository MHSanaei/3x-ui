package nodee2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestPersistedMasterDeleteQueueAcrossUpgrade(t *testing.T) {
	current := panelBinary(t)
	legacy := os.Getenv("XUI_NODE_E2E_PRE_UPGRADE_BINARY")
	if legacy == "" || os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("requires XUI_NODE_E2E_PRE_UPGRADE_BINARY and XUI_NODE_E2E_XRAY_BINARY")
	}
	const present, absent, recreated, replicated, unrelated = "old-present", "old-absent", "old-recreated", "old-replicated", "unrelated"
	client := func(email, subID string) map[string]any {
		c := vlessClient(email)
		c["subId"] = subID
		return c
	}
	node := newPanel(t, legacy, "legacy-receiver")
	master := newPanel(t, legacy, "legacy-master")
	token := node.mintToken("master-upgrade", "node-sync")
	node.start()
	master.start()
	port := freePort(t)
	var source inboundView
	// Old adoption can synthesize a different timestamp for clients without a portable creation stamp.
	// Give the present case the original stamp and preserve that exact evidence through the upgrade.
	presentClient := client(present, "legacy-present")
	presentClient["created_at"] = int64(1_700_000_000_000)
	if err := json.Unmarshal(node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("migration", port, nil,
		presentClient, client(absent, "legacy-absent"), client(recreated, "legacy-original"), client(unrelated, "legacy-unrelated"))), &source); err != nil {
		t.Fatal(err)
	}
	master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": "legacy-peer", "scheme": "http", "address": "127.0.0.1", "port": node.port,
		"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
	})
	var adopted inboundView
	eventually(t, settleTimeout, "old master adopts the receiver's persisted membership", func() (bool, string) {
		var ok bool
		adopted, ok = master.inboundOnPort(port)
		return ok && hasAll(adopted.emails(), present, absent, recreated, unrelated), fmt.Sprint(adopted.emails())
	})
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": client(replicated, "legacy-replicated"), "inboundIds": []int{adopted.Id},
	})
	eventually(t, settleTimeout, "old master replicates a client to the receiver", func() (bool, string) {
		inbound, ok := node.inboundOnPort(port)
		return ok && inbound.client(replicated) != nil, fmt.Sprint(ok)
	})
	master.stop()
	node.call(http.MethodPost, "/panel/api/clients/del/"+absent, nil)
	node.call(http.MethodPost, "/panel/api/clients/del/"+recreated, nil)
	node.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": client(recreated, "legacy-replacement"), "inboundIds": []int{source.Id},
	})
	node.stop()

	db, closeDB := master.openDB(false)
	defer closeDB()
	if db.Migrator().HasColumn(&model.NodePendingClientDelete{}, "identity") {
		t.Fatal("fixture must persist the backlog with the old schema before upgrading")
	}
	var peer model.Node
	if err := db.Where("name = ?", "legacy-peer").Take(&peer).Error; err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{present, absent, recreated, replicated} {
		var original model.ClientRecord
		if err := db.Where("email = ?", email).Take(&original).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("DELETE FROM client_inbounds WHERE client_id = ?", original.Id).Error; err != nil {
			t.Fatal(err)
		}
		if email == absent {
			if err := db.Delete(&original).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Exec(`INSERT INTO node_pending_client_deletes (node_id, email, client_id, generation, last_attempt_at) VALUES (?, ?, ?, ?, 0)`,
			peer.Id, email, original.Id, "old-delete-"+email).Error; err != nil {
			t.Fatal(err)
		}
	}
	settings, err := json.Marshal(map[string]any{"decryption": "none", "clients": []any{client(unrelated, "legacy-unrelated")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", adopted.Id).Update("settings", string(settings)).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Node{}).Where("id = ?", peer.Id).Update("config_dirty", true).Error; err != nil {
		t.Fatal(err)
	}
	closeDB()

	node.bin, master.bin = current, current
	node.start()
	master.start()
	eventually(t, 3*settleTimeout, "upgraded master settles safe generations and preserves the replacement", func() (bool, string) {
		db, closeDB := master.openDB(true)
		defer closeDB()
		var pending []model.NodePendingClientDelete
		if err := db.Where("node_id = ?", peer.Id).Find(&pending).Error; err != nil {
			return false, err.Error()
		}
		inbound, ok := node.inboundOnPort(port)
		return len(pending) == 1 && pending[0].Generation == "old-delete-"+recreated && pending[0].RecoveryState == "receiver_identity_mismatch" &&
				ok && hasAll(inbound.emails(), unrelated, recreated) && len(inbound.emails()) == 2,
			fmt.Sprintf("pending=%+v emails=%v", pending, inbound.emails())
	})
}
