package nodee2e

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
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
	payloadTarget := newPayloadTarget(t)
	node.allowFixturePayload(payloadTarget.Listener.Addr().(*net.TCPAddr).Port)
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
	const independentClient = "independent-remark"
	independentPort, unselectedPort := freePort(t), freePort(t)
	var independent inboundView
	if err := json.Unmarshal(node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("before-repair", independentPort, nil, vlessClient(independentClient))), &independent); err != nil {
		t.Fatal(err)
	}
	node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("outside-selection", unselectedPort, nil))
	target, err := url.Parse(node.url())
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var repairs atomic.Int32
	guardedPath := "/panel/api/inbounds/" + strconv.Itoa(independent.Id) + "/guardedRemark"
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == guardedPath && repairs.Add(1) == 1 {
			http.Error(w, "fixture: first independent remark update failed", http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(front.Close)
	address := front.Listener.Addr().(*net.TCPAddr)
	master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": "legacy-peer", "scheme": "http", "address": "127.0.0.1", "port": address.Port,
		"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
		"inboundSyncMode": "selected", "inboundTags": []string{source.Tag, independent.Tag},
	})
	var adopted, adoptedIndependent inboundView
	eventually(t, settleTimeout, "old master adopts the receiver's persisted membership", func() (bool, string) {
		var ok, independentOK bool
		adopted, ok = master.inboundOnPort(port)
		adoptedIndependent, independentOK = master.inboundOnPort(independentPort)
		return ok && independentOK && hasAll(adopted.emails(), present, absent, recreated, unrelated), fmt.Sprint(adopted.emails())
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
	if err := db.Model(&model.Inbound{}).Where("id = ?", adoptedIndependent.Id).Update("remark", "repaired-with-pending-delete").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", adopted.Id).Update("remark", "protected-change-must-wait").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Node{}).Where("id = ?", peer.Id).Update("config_dirty", true).Error; err != nil {
		t.Fatal(err)
	}
	closeDB()

	node.upgrade(current)
	master.upgrade(current)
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
	eventually(t, settleTimeout, "failed independent remark is retried without replacing the protected inbound", func() (bool, string) {
		ib, ok := node.inboundOnPort(independentPort)
		return ok && ib.Remark == "repaired-with-pending-delete" && repairs.Load() >= 2, fmt.Sprintf("remark=%q attempts=%d", ib.Remark, repairs.Load())
	})
	master.stop()
	restartedDB, closeRestarted := master.openDB(false)
	err = restartedDB.Model(&model.Inbound{}).Where("id = ?", adoptedIndependent.Id).Update("remark", "repaired-after-reconnect").Error
	closeRestarted()
	if err != nil {
		t.Fatal(err)
	}
	master.start()
	probeVLESSPayload(t, independentPort, newUUID(independentClient), payloadTarget)
	eventually(t, settleTimeout, "reconnected master repairs the independent remark and merges its real traffic", func() (bool, string) {
		var traffic struct{ Down int64 }
		if err := json.Unmarshal(master.call(http.MethodGet, "/panel/api/clients/traffic/"+independentClient, nil), &traffic); err != nil {
			t.Fatal(err)
		}
		ib, ok := node.inboundOnPort(independentPort)
		return ok && ib.Remark == "repaired-after-reconnect" && traffic.Down >= proxyPayloadSize, fmt.Sprintf("remark=%q down=%d", ib.Remark, traffic.Down)
	})
	protected, _ := node.inboundOnPort(port)
	outside, _ := node.inboundOnPort(unselectedPort)
	if protected.Remark != "migration" || protected.client(recreated) == nil || outside.Remark != "outside-selection" {
		t.Fatal("guarded repair modified the protected or unselected inbound")
	}
	verifyDB, verifyClose := master.openDB(true)
	defer verifyClose()
	var queued model.NodePendingClientDelete
	if err := verifyDB.Where("node_id = ? AND email = ?", peer.Id, recreated).Take(&queued).Error; err != nil || queued.Generation != "old-delete-"+recreated {
		t.Fatalf("independent repair lost the protected generation: %v", err)
	}
	if err := verifyDB.First(&peer, peer.Id).Error; err != nil || !peer.ConfigDirty {
		t.Fatalf("independent repair cleared the pending node's dirty state: %v", err)
	}
}
