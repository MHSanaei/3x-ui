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
	var pushes atomic.Int32
	independentPush := "/panel/api/inbounds/update/" + strconv.Itoa(independent.Id)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == independentPush && pushes.Add(1) == 1 {
			http.Error(w, "fixture: first push of the independent inbound failed", http.StatusServiceUnavailable)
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
	if err := db.Model(&model.Inbound{}).Where("id = ?", adoptedIndependent.Id).Update("remark", "pushed-with-a-pending-delete").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", adopted.Id).Update("remark", "pushed-past-the-set-aside-delete").Error; err != nil {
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
	// The replacement is another client: its record is not the master's to delete, but the
	// master's inbound no longer lists the email, so the push stops serving it there.
	eventually(t, 3*settleTimeout, "upgraded master settles safe generations and sets the replacement aside", func() (bool, string) {
		db, closeDB := master.openDB(true)
		defer closeDB()
		var pending []model.NodePendingClientDelete
		if err := db.Where("node_id = ?", peer.Id).Find(&pending).Error; err != nil {
			return false, err.Error()
		}
		inbound, ok := node.inboundOnPort(port)
		return len(pending) == 1 && pending[0].Generation == "old-delete-"+recreated && pending[0].RecoveryState == "receiver_identity_mismatch" &&
				ok && hasAll(inbound.emails(), unrelated) && len(inbound.emails()) == 1 && inbound.Remark == "pushed-past-the-set-aside-delete",
			fmt.Sprintf("pending=%+v emails=%v remark=%q", pending, inbound.emails(), inbound.Remark)
	})
	var kept struct {
		Client struct {
			SubID string `json:"subId"`
		} `json:"client"`
	}
	if err := json.Unmarshal(node.call(http.MethodGet, "/panel/api/clients/get/"+recreated, nil), &kept); err != nil || kept.Client.SubID != "legacy-replacement" {
		t.Fatalf("the replacement's record on the node = %+v (%v), want it kept", kept, err)
	}
	eventually(t, settleTimeout, "a failed push of the independent inbound is retried", func() (bool, string) {
		ib, ok := node.inboundOnPort(independentPort)
		return ok && ib.Remark == "pushed-with-a-pending-delete" && pushes.Load() >= 2, fmt.Sprintf("remark=%q attempts=%d", ib.Remark, pushes.Load())
	})
	master.stop()
	restartedDB, closeRestarted := master.openDB(false)
	err = restartedDB.Model(&model.Inbound{}).Where("id = ?", adoptedIndependent.Id).Update("remark", "pushed-after-reconnect").Error
	if err == nil {
		err = restartedDB.Model(&model.Node{}).Where("id = ?", peer.Id).Update("config_dirty", true).Error
	}
	closeRestarted()
	if err != nil {
		t.Fatal(err)
	}
	master.start()
	probeVLESSPayload(t, independentPort, newUUID(independentClient), payloadTarget)
	eventually(t, settleTimeout, "reconnected master pushes the independent remark, merges its real traffic and leaves pending", func() (bool, string) {
		var traffic struct{ Down int64 }
		if err := json.Unmarshal(master.call(http.MethodGet, "/panel/api/clients/traffic/"+independentClient, nil), &traffic); err != nil {
			t.Fatal(err)
		}
		var current struct {
			ConfigDirty bool `json:"configDirty"`
		}
		if err := json.Unmarshal(master.call(http.MethodGet, "/panel/api/nodes/get/"+strconv.Itoa(peer.Id), nil), &current); err != nil {
			t.Fatal(err)
		}
		ib, ok := node.inboundOnPort(independentPort)
		return ok && ib.Remark == "pushed-after-reconnect" && traffic.Down >= proxyPayloadSize && !current.ConfigDirty,
			fmt.Sprintf("remark=%q down=%d pending=%t", ib.Remark, traffic.Down, current.ConfigDirty)
	})
	if outside, _ := node.inboundOnPort(unselectedPort); outside.Remark != "outside-selection" {
		t.Fatal("the sync modified an inbound outside the selection")
	}
	verifyDB, verifyClose := master.openDB(true)
	defer verifyClose()
	var queued model.NodePendingClientDelete
	if err := verifyDB.Where("node_id = ? AND email = ?", peer.Id, recreated).Take(&queued).Error; err != nil || queued.Generation != "old-delete-"+recreated {
		t.Fatalf("the sync lost the set-aside generation: %v", err)
	}
}
