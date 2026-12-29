package nodee2e

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestMoveInboundThroughAllHostsWithoutRestartingXray(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the no-restart assertion uses Linux child process IDs")
	}
	bin := panelBinary(t)
	if os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("run make node-e2e with the pinned Xray binary")
	}
	master := newPanel(t, bin, "move-master")
	first := newPanel(t, bin, "move-first")
	second := newPanel(t, bin, "move-second")
	for _, p := range []*panel{master, first, second} {
		p.start()
	}
	var loseStageReply, failBeforeStage atomic.Bool
	firstID := registerMoveTestPanel(t, master, first, &loseStageReply, nil)
	secondID := registerMoveTestPanel(t, master, second, nil, &failBeforeStage)
	const email = "inbound-move@example.test"
	port := freePort(t)
	client := vlessClient(email)
	client["subId"] = "stable-move-sub"
	raw := master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("move-this", port, nil, client))
	var original inboundView
	if err := json.Unmarshal(raw, &original); err != nil || original.Id == 0 {
		t.Fatalf("create move source: %v", err)
	}
	waitMovePort(t, port, true)
	master.call(http.MethodPost, "/panel/api/clients/updateTraffic/"+email, map[string]any{"upload": 123, "download": 456})
	t.Run("cancel-reserved-move-after-master-restart", func(t *testing.T) {
		prefix := "/panel/api/inbounds/move/" + strconv.Itoa(original.Id)
		op := reserveMoveForTest(t, master, prefix, firstID)
		restartMoveTestPanel(t, master)
		waitMovePort(t, port, true)
		if _, err := master.try(http.MethodPost, op+"/start", nil); err == nil || !strings.Contains(err.Error(), "Cancel it and create a new preview") {
			t.Fatalf("stale Start did not explain how to recover: %v", err)
		}
		master.call(http.MethodPost, op+"/cancel", nil)
		master.call(http.MethodPost, op+"/cancel", nil)
		if raw := master.call(http.MethodGet, prefix+"/status", nil); !strings.Contains(string(raw), "cancelled") {
			t.Fatalf("old reservation did not cancel: %s", raw)
		}
		waitMovePort(t, port, true)
		master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/move/enroll/%d", secondID), nil)
	})
	if t.Failed() {
		return
	}
	for _, direction := range []struct {
		name   string
		target int
		owner  *panel
	}{
		{"master-to-node", firstID, first},
		{"node-to-node", secondID, second},
		{"node-to-master", 0, master},
	} {
		t.Run(direction.name, func(t *testing.T) {
			prefix := "/panel/api/inbounds/move/" + strconv.Itoa(original.Id)
			input := map[string]any{"destinationId": direction.target}
			var preview struct {
				SnapshotDigest string `json:"snapshotDigest"`
				ClientCount    int    `json:"clientCount"`
			}
			raw := master.call(http.MethodPost, prefix+"/preview", input)
			if err := json.Unmarshal(raw, &preview); err != nil || preview.SnapshotDigest == "" || preview.ClientCount != 1 {
				t.Fatalf("preview = %+v, %v", preview, err)
			}
			input["snapshotDigest"] = preview.SnapshotDigest
			var reserved struct {
				OperationID string `json:"operationId"`
			}
			if err := json.Unmarshal(master.call(http.MethodPost, prefix+"/reserve", input), &reserved); err != nil || reserved.OperationID == "" {
				t.Fatalf("reserve: %v", err)
			}
			before := moveCorePIDs(t, master, first, second)
			if direction.target == firstID {
				loseStageReply.Store(true)
			}
			if direction.target == secondID {
				failBeforeStage.Store(true)
			}
			master.call(http.MethodPost, "/panel/api/inbounds/move/operation/"+reserved.OperationID+"/start", nil)
			if direction.target != 0 {
				eventually(t, 20*time.Second, "a failed stage dispatch pauses the move", func() (bool, string) {
					raw := master.call(http.MethodGet, prefix+"/status", nil)
					return strings.Contains(string(raw), "recovery_required") && strings.Contains(string(raw), "stage_destination"), string(raw)
				})
				waitMovePort(t, port, true)
				master.call(http.MethodPost, "/panel/api/inbounds/move/operation/"+reserved.OperationID+"/recover", nil)
			}
			eventually(t, 45*time.Second, "move completes", func() (bool, string) {
				raw := master.call(http.MethodGet, prefix+"/status", nil)
				var result struct {
					Phase string `json:"phase"`
				}
				_ = json.Unmarshal(raw, &result)
				if result.Phase == "recovery_required" {
					t.Fatalf("move entered recovery: %s", raw)
				}
				return result.Phase == "completed", string(raw)
			})
			waitMovePort(t, port, false)
			if got := moveCorePIDs(t, master, first, second); got != before {
				t.Fatalf("movement restarted Xray: PIDs before=%v after=%v", before, got)
			}
			if up, down := panelTraffic(t, master, email); up != 123 || down != 456 {
				t.Fatalf("movement changed recorded usage: %d/%d", up, down)
			}
			var found bool
			for _, row := range master.inbounds() {
				if row.Id != original.Id {
					continue
				}
				found = true
				id := 0
				if row.NodeID != nil {
					id = *row.NodeID
				}
				if id != direction.target || row.Enable || row.client(email)["subId"] != "stable-move-sub" {
					t.Fatalf("master lost the disabled ownership or subscription: host=%d enabled=%t", id, row.Enable)
				}
			}
			if !found {
				t.Fatal("master lost the original logical row")
			}
			// Require exactly one disabled destination copy, rather than only
			// checking the copies that happen to be present. A missing remote
			// destination must fail even if the master's logical row is correct.
			for _, peer := range []*panel{first, second} {
				copies := 0
				for _, row := range peer.inbounds() {
					if row.Port != port && row.Tag != original.Tag {
						continue
					}
					copies++
					if peer != direction.owner || row.Enable || row.NodeID != nil ||
						row.Port != port || row.Tag != original.Tag ||
						row.client(email)["id"] != client["id"] ||
						row.client(email)["subId"] != "stable-move-sub" {
						t.Fatalf("unexpected local copy on %s: enabled=%t", peer.name, row.Enable)
					}
				}
				want := 0
				if peer == direction.owner {
					want = 1
				}
				if copies != want {
					t.Fatalf("%s has %d copies, want %d", peer.name, copies, want)
				}
			}
			master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/setEnable/%d", original.Id), map[string]any{"enable": true})
			waitMovePort(t, port, true)
		})
		if t.Failed() {
			return
		}
	}
	t.Run("abort-after-destination-reservation-refusal", func(t *testing.T) {
		prefix := "/panel/api/inbounds/move/" + strconv.Itoa(original.Id)
		op := reserveMoveForTest(t, master, prefix, secondID)
		conflict := vlessInbound("unrelated conflicting inbound", port, nil)
		conflict["enable"] = false
		var existing inboundView
		if err := json.Unmarshal(second.call(http.MethodPost, "/panel/api/inbounds/add", conflict), &existing); err != nil || existing.Id == 0 {
			t.Fatalf("create conflicting destination: %v", err)
		}
		master.call(http.MethodPost, op+"/start", nil)
		eventually(t, 20*time.Second, "destination reservation refuses an existing inbound", func() (bool, string) {
			raw := master.call(http.MethodGet, prefix+"/status", nil)
			return strings.Contains(string(raw), "recovery_required") && strings.Contains(string(raw), "reserve_destination"), string(raw)
		})
		master.call(http.MethodPost, op+"/cancel", nil)
		if raw := master.call(http.MethodGet, prefix+"/status", nil); !strings.Contains(string(raw), "cancelled") {
			t.Fatalf("partial reservation did not cancel: %s", raw)
		}
		if row, found := second.inboundOnPort(port); !found || row.Id != existing.Id {
			t.Fatalf("partial abort removed unrelated inbound: %+v", row)
		}
		waitMovePort(t, port, true)
		second.call(http.MethodPost, "/panel/api/inbounds/del/"+strconv.Itoa(existing.Id), nil)
	})
	if t.Failed() {
		return
	}
	// Exercise the actual admin cancellation endpoint, authenticated peer
	// abort and replay after loss of a committed abort acknowledgement.
	for _, scenario := range []struct {
		name   string
		target int
		peer   *panel
		staged bool
	}{
		{"abort-staged-lost-ack-after-peer-restart", firstID, first, true},
		{"abort-before-stage", secondID, second, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			prefix := "/panel/api/inbounds/move/" + strconv.Itoa(original.Id)
			input := map[string]any{"destinationId": scenario.target}
			var preview struct {
				SnapshotDigest string `json:"snapshotDigest"`
			}
			if err := json.Unmarshal(master.call(http.MethodPost, prefix+"/preview", input), &preview); err != nil || preview.SnapshotDigest == "" {
				t.Fatalf("preview abort: %v", err)
			}
			input["snapshotDigest"] = preview.SnapshotDigest
			var reserved struct {
				OperationID string `json:"operationId"`
			}
			if err := json.Unmarshal(master.call(http.MethodPost, prefix+"/reserve", input), &reserved); err != nil || reserved.OperationID == "" {
				t.Fatalf("reserve abort: %v", err)
			}
			op := "/panel/api/inbounds/move/operation/" + reserved.OperationID
			before := moveCorePIDs(t, master, first, second)
			if scenario.staged {
				loseStageReply.Store(true)
			} else {
				failBeforeStage.Store(true)
			}
			master.call(http.MethodPost, op+"/start", nil)
			eventually(t, 20*time.Second, "stage recovery before abort", func() (bool, string) {
				raw := master.call(http.MethodGet, prefix+"/status", nil)
				return strings.Contains(string(raw), "recovery_required") && strings.Contains(string(raw), "stage_destination"), string(raw)
			})
			copies := 0
			for _, row := range scenario.peer.inbounds() {
				if row.Tag == original.Tag {
					copies++
					if row.Enable {
						t.Fatal("staged destination enabled")
					}
				}
			}
			if (copies == 1) != scenario.staged {
				t.Fatalf("wrong staged count: %d", copies)
			}
			waitMovePort(t, port, true)
			if scenario.staged {
				loseStageReply.Store(true)
				reply, err := master.try(http.MethodPost, op+"/cancel", nil)
				if err == nil && reply.Success {
					t.Fatal("lost abort response unexpectedly acknowledged")
				}
				raw := master.call(http.MethodGet, prefix+"/status", nil)
				if !strings.Contains(string(raw), "aborting") {
					t.Fatalf("abort intent not durable: %s", raw)
				}
				restartMoveTestPanel(t, scenario.peer)
				before = moveCorePIDs(t, master, first, second)
			}
			master.call(http.MethodPost, op+"/cancel", nil)
			master.call(http.MethodPost, op+"/cancel", nil)
			raw := master.call(http.MethodGet, prefix+"/status", nil)
			if !strings.Contains(string(raw), "cancelled") {
				t.Fatalf("abort did not complete: %s", raw)
			}
			for _, row := range scenario.peer.inbounds() {
				if row.Tag == original.Tag {
					t.Fatal("aborted destination remains")
				}
			}
			waitMovePort(t, port, true)
			if got := moveCorePIDs(t, master, first, second); got != before {
				t.Fatal("abort restarted Xray")
			}
			if up, down := panelTraffic(t, master, email); up != 123 || down != 456 {
				t.Fatalf("abort changed usage: %d/%d", up, down)
			}
		})
		if t.Failed() {
			return
		}
	}
	t.Run("give-up-while-the-destination-is-gone", func(t *testing.T) {
		prefix := "/panel/api/inbounds/move/" + strconv.Itoa(original.Id)
		op := reserveMoveForTest(t, master, prefix, firstID)
		loseStageReply.Store(true)
		master.call(http.MethodPost, op+"/start", nil)
		eventually(t, 20*time.Second, "the move pauses with a staged copy", func() (bool, string) {
			raw := master.call(http.MethodGet, prefix+"/status", nil)
			return strings.Contains(string(raw), "recovery_required") && strings.Contains(string(raw), "stage_destination"), string(raw)
		})
		if _, found := first.inboundOnPort(port); !found {
			t.Fatal("the destination has no staged copy to clean up")
		}
		first.stop()
		if reply, err := master.try(http.MethodPost, op+"/cancel", nil); err == nil && reply.Success {
			t.Fatal("the safe cancellation needed no answer from the lost server")
		}
		master.call(http.MethodPost, op+"/abandon", nil)
		if raw := master.call(http.MethodGet, prefix+"/status", nil); !strings.Contains(string(raw), "cancelled") {
			t.Fatalf("the move did not end: %s", raw)
		}
		waitMovePort(t, port, true)
		first.start()
		db, err := sql.Open("sqlite3", filepath.Join(first.dir, "db", "x-ui.db")+"?_busy_timeout=5000")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		eventually(t, settleTimeout, "the returning server drops its copy and lets go", func() (bool, string) {
			_, staged := first.inboundOnPort(port)
			var held int
			err := db.QueryRow("SELECT COUNT(*) FROM inbound_move_participants WHERE active_resource IS NOT NULL").Scan(&held)
			return err == nil && !staged && held == 0, fmt.Sprintf("staged=%t held=%d err=%v", staged, held, err)
		})
		if up, down := panelTraffic(t, master, email); up != 123 || down != 456 {
			t.Fatalf("giving up changed usage: %d/%d", up, down)
		}
		moveCorePIDs(t, master, first, second)
		// The node refuses a new authorization for as long as it holds a reservation.
		master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/move/enroll/%d", firstID), nil)
	})
	if t.Failed() {
		return
	}
	t.Run("local-recovery-after-coordinator-restart", func(t *testing.T) {
		prefix := "/panel/api/inbounds/move/" + strconv.Itoa(original.Id)
		input := map[string]any{"destinationId": firstID}
		var preview struct {
			SnapshotDigest string `json:"snapshotDigest"`
		}
		if err := json.Unmarshal(master.call(http.MethodPost, prefix+"/preview", input), &preview); err != nil || preview.SnapshotDigest == "" {
			t.Fatalf("preview: %v", err)
		}
		input["snapshotDigest"] = preview.SnapshotDigest
		var reserved struct {
			OperationID string `json:"operationId"`
		}
		if err := json.Unmarshal(master.call(http.MethodPost, prefix+"/reserve", input), &reserved); err != nil || reserved.OperationID == "" {
			t.Fatalf("reserve: %v", err)
		}
		db, err := sql.Open("sqlite3", filepath.Join(master.dir, "db", "x-ui.db")+"?_busy_timeout=5000")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(fmt.Sprintf("CREATE TRIGGER fail_local_move_disable BEFORE UPDATE OF enable ON inbounds WHEN OLD.id = %d AND OLD.enable = 1 AND NEW.enable = 0 BEGIN SELECT RAISE(ABORT, 'injected move disable failure'); END", original.Id)); err != nil {
			t.Fatal(err)
		}
		op := "/panel/api/inbounds/move/operation/" + reserved.OperationID
		master.call(http.MethodPost, op+"/start", nil)
		eventually(t, 20*time.Second, "local quiesce recovery", func() (bool, string) {
			raw := master.call(http.MethodGet, prefix+"/status", nil)
			return strings.Contains(string(raw), "recovery_required") && strings.Contains(string(raw), "quiesce_source"), string(raw)
		})
		waitMovePort(t, port, true)
		reply, err := master.try(http.MethodPost, op+"/cancel", nil)
		if err == nil && reply.Success {
			t.Fatal("uncertain quiesce was cancelled")
		}
		if _, err := db.Exec("DROP TRIGGER fail_local_move_disable"); err != nil {
			t.Fatal(err)
		}
		restartMoveTestPanel(t, master)
		waitMovePort(t, port, true)
		before := moveCorePIDs(t, master, first, second)
		peerDB, err := sql.Open("sqlite3", filepath.Join(first.dir, "db", "x-ui.db")+"?_busy_timeout=5000")
		if err != nil {
			t.Fatal(err)
		}
		defer peerDB.Close()
		if _, err := peerDB.Exec("UPDATE clients SET uuid = ? WHERE email = ?", uuid.NewString(), email); err != nil {
			t.Fatal(err)
		}
		reply, err = master.try(http.MethodPost, op+"/recover", nil)
		if err == nil && reply.Success {
			t.Fatal("recovery accepted a staged destination with changed credentials")
		}
		waitMovePort(t, port, true)
		if _, err := peerDB.Exec("UPDATE clients SET uuid = ? WHERE email = ?", client["id"], email); err != nil {
			t.Fatal(err)
		}
		var clientID, inboundID int
		var flow string
		if err := peerDB.QueryRow(`
DELETE FROM client_inbounds WHERE client_id = (SELECT id FROM clients WHERE email = ?)
RETURNING client_id, inbound_id, COALESCE(flow_override, '')`, email).Scan(&clientID, &inboundID, &flow); err != nil {
			t.Fatal(err)
		}
		reply, err = master.try(http.MethodPost, op+"/recover", nil)
		if err == nil && reply.Success {
			t.Fatal("recovery accepted a staged destination with a missing client association")
		}
		waitMovePort(t, port, true)
		if _, err := peerDB.Exec("INSERT INTO client_inbounds(client_id,inbound_id,flow_override) VALUES(?,?,?)", clientID, inboundID, flow); err != nil {
			t.Fatal(err)
		}
		master.call(http.MethodPost, op+"/recover", nil)
		raw := master.call(http.MethodGet, prefix+"/status", nil)
		if !strings.Contains(string(raw), "completed") {
			t.Fatalf("local recovery did not complete: %s", raw)
		}
		waitMovePort(t, port, false)
		if got := moveCorePIDs(t, master, first, second); got != before {
			t.Fatal("recovery restarted Xray")
		}
		if up, down := panelTraffic(t, master, email); up != 123 || down != 456 {
			t.Fatalf("recovery changed usage: %d/%d", up, down)
		}
		// This idle peer was not part of the move that rebound the coordinator.
		master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/move/enroll/%d", secondID), nil)
	})
	if t.Failed() {
		return
	}
	t.Run("abort-stale-remote-source-after-reservation", func(t *testing.T) {
		master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/setEnable/%d", original.Id), map[string]any{"enable": true})
		waitMovePort(t, port, true)
		prefix := "/panel/api/inbounds/move/" + strconv.Itoa(original.Id)
		input := map[string]any{"destinationId": secondID}
		var preview struct {
			SnapshotDigest string `json:"snapshotDigest"`
		}
		if err := json.Unmarshal(master.call(http.MethodPost, prefix+"/preview", input), &preview); err != nil || preview.SnapshotDigest == "" {
			t.Fatalf("preview: %v", err)
		}
		input["snapshotDigest"] = preview.SnapshotDigest
		var reserved struct {
			OperationID string `json:"operationId"`
		}
		if err := json.Unmarshal(master.call(http.MethodPost, prefix+"/reserve", input), &reserved); err != nil || reserved.OperationID == "" {
			t.Fatalf("reserve: %v", err)
		}
		db, err := sql.Open("sqlite3", filepath.Join(first.dir, "db", "x-ui.db")+"?_busy_timeout=5000")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		changed := uuid.NewString()
		if _, err := db.Exec("UPDATE clients SET uuid = ? WHERE email = ?", changed, email); err != nil {
			t.Fatal(err)
		}
		op := "/panel/api/inbounds/move/operation/" + reserved.OperationID
		master.call(http.MethodPost, op+"/start", nil)
		eventually(t, 20*time.Second, "stale capture stops before staging", func() (bool, string) {
			raw := master.call(http.MethodGet, prefix+"/status", nil)
			return strings.Contains(string(raw), "recovery_required") && strings.Contains(string(raw), "capture_source"), string(raw)
		})
		waitMovePort(t, port, true)
		master.call(http.MethodPost, op+"/cancel", nil)
		raw := master.call(http.MethodGet, prefix+"/status", nil)
		if !strings.Contains(string(raw), "cancelled") {
			t.Fatalf("remote-source abort: %s", raw)
		}
		for _, row := range second.inbounds() {
			if row.Tag == original.Tag {
				t.Fatal("stale source staged")
			}
		}
		var uuidAfter string
		if err := db.QueryRow("SELECT uuid FROM clients WHERE email = ?", email).Scan(&uuidAfter); err != nil || uuidAfter != changed {
			t.Fatalf("abort overwrote authoritative source: %v", err)
		}
		waitMovePort(t, port, true)
		if _, err := db.Exec("UPDATE clients SET uuid = ? WHERE email = ?", client["id"], email); err != nil {
			t.Fatal(err)
		}
		eventually(t, 20*time.Second, "fresh preview after cancellation", func() (bool, string) {
			reply, err := master.try(http.MethodPost, prefix+"/preview", input)
			if err != nil {
				return false, err.Error()
			}
			return reply.Success, reply.Msg
		})
	})
	if t.Failed() {
		return
	}
	t.Run("source edit after preview refuses the stale move", func(t *testing.T) {
		const editedEmail = "unsynced-move@example.test"
		inbound := vlessInbound("unsynced source", freePort(t), &firstID, vlessClient(editedEmail))
		var source inboundView
		if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", inbound), &source); err != nil || source.Id == 0 {
			t.Fatalf("create remote source: %v", err)
		}
		prefix := fmt.Sprintf("/panel/api/inbounds/move/%d", source.Id)
		input := map[string]any{"destinationId": secondID}
		var preview struct {
			SnapshotDigest string `json:"snapshotDigest"`
		}
		eventually(t, 20*time.Second, "the newly assigned remote inbound can be previewed", func() (bool, string) {
			reply, err := master.try(http.MethodPost, prefix+"/preview", input)
			if err != nil {
				return false, err.Error()
			}
			if !reply.Success {
				return false, reply.Msg
			}
			err = json.Unmarshal(reply.Obj, &preview)
			return err == nil && preview.SnapshotDigest != "", "waiting for a verified preview"
		})
		db, err := sql.Open("sqlite3", filepath.Join(first.dir, "db", "x-ui.db")+"?_busy_timeout=5000")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		changed, err := db.Exec("UPDATE clients SET uuid = ? WHERE email = ?", uuid.NewString(), editedEmail)
		if err != nil {
			t.Fatal(err)
		}
		if count, err := changed.RowsAffected(); err != nil || count != 1 {
			t.Fatalf("actual node membership did not change: rows=%d err=%v", count, err)
		}
		input["snapshotDigest"] = preview.SnapshotDigest
		if _, err := master.try(http.MethodPost, prefix+"/reserve", input); err == nil ||
			!strings.Contains(err.Error(), "HTTP 409") || !strings.Contains(err.Error(), "The inbound changed") {
			t.Fatalf("expected an explicit stale-source rejection, got %v", err)
		}
		waitMovePort(t, source.Port, true)
		for _, row := range second.inbounds() {
			if row.Port == source.Port {
				t.Fatal("destination staged the stale source")
			}
		}
	})
}

func registerMoveTestPanel(t *testing.T, master, peer *panel, loseReply, failBefore *atomic.Bool) int {
	t.Helper()
	local, err := url.Parse("http://127.0.0.1:" + strconv.Itoa(peer.port))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(local)
	proxy.ModifyResponse = func(response *http.Response) error {
		if response.Request.URL.Path == "/panel/api/inboundMovePeer/apply" && response.StatusCode == http.StatusOK &&
			loseReply != nil && loseReply.CompareAndSwap(true, false) {
			_ = response.Body.Close()
			response.Body = io.NopCloser(strings.NewReader(""))
			response.StatusCode = http.StatusBadGateway
			response.Status = "502 Bad Gateway"
			response.ContentLength = 0
			response.Header.Del("Content-Length")
		}
		return nil
	}
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/panel/api/inboundMovePeer/apply" && failBefore != nil && failBefore.CompareAndSwap(true, false) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(tls.Close)
	address := tls.Listener.Addr().(*net.TCPAddr)
	pin := sha256.Sum256(tls.Certificate().Raw)
	raw := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": peer.name, "scheme": "https", "address": address.IP.String(), "port": address.Port, "basePath": "/",
		"apiToken": peer.mintToken("move-upstream", "node-admin"), "enable": true, "allowPrivateAddress": true,
		"tlsVerifyMode": "pin", "pinnedCertSha256": hex.EncodeToString(pin[:]),
	})
	var node struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(raw, &node); err != nil || node.ID <= 0 {
		t.Fatalf("register %s: %v", peer.name, err)
	}
	eventually(t, settleTimeout, "node handshake records its GUID", func() (bool, string) {
		var remote struct {
			GUID string `json:"guid"`
		}
		raw = master.call(http.MethodGet, fmt.Sprintf("/panel/api/nodes/get/%d", node.ID), nil)
		err := json.Unmarshal(raw, &remote)
		return err == nil && remote.GUID != "", "waiting for the node identity heartbeat"
	})
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/move/enroll/%d", node.ID), nil)
	return node.ID
}

func reserveMoveForTest(t *testing.T, p *panel, prefix string, target int) string {
	t.Helper()
	input := map[string]any{"destinationId": target}
	var preview struct {
		SnapshotDigest string `json:"snapshotDigest"`
	}
	if err := json.Unmarshal(p.call(http.MethodPost, prefix+"/preview", input), &preview); err != nil || preview.SnapshotDigest == "" {
		t.Fatalf("preview: %v", err)
	}
	input["snapshotDigest"] = preview.SnapshotDigest
	var reservation struct {
		OperationID string `json:"operationId"`
	}
	if err := json.Unmarshal(p.call(http.MethodPost, prefix+"/reserve", input), &reservation); err != nil || reservation.OperationID == "" {
		t.Fatalf("reserve: %v", err)
	}
	return "/panel/api/inbounds/move/operation/" + reservation.OperationID
}

// Send SIGTERM so the old panel also stops its Xray child and closes the DB.
func restartMoveTestPanel(t *testing.T, p *panel) {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(settleTimeout):
		_ = p.cmd.Process.Kill()
		<-done
		t.Fatalf("%s did not exit on SIGTERM", p.name)
	}
	p.stop()
	p.start()
}

func moveCorePIDs(t *testing.T, master, first, second *panel) [3]int {
	t.Helper()
	var pids [3]int
	for i, p := range []*panel{master, first, second} {
		path := filepath.Join(p.dir, "bin", xray.GetBinaryName())
		eventually(t, 8*time.Second, "find the running Xray child of "+p.name, func() (bool, string) {
			tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", p.cmd.Process.Pid))
			for _, task := range tasks {
				children, err := os.ReadFile(task)
				if err != nil {
					continue
				}
				for _, candidate := range strings.Fields(string(children)) {
					binary, err := os.Readlink(filepath.Join("/proc", candidate, "exe"))
					if err == nil && (binary == path || binary == path+".real") {
						pids[i], _ = strconv.Atoi(candidate)
						return pids[i] > 0, candidate
					}
				}
			}
			return false, "Xray child is not running"
		})
	}
	return pids
}

func waitMovePort(t *testing.T, port int, wantOpen bool) {
	t.Helper()
	eventually(t, 10*time.Second, "inbound listener changes state", func() (bool, string) {
		conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 150*time.Millisecond)
		if conn != nil {
			_ = conn.Close()
		}
		return (err == nil) == wantOpen, fmt.Sprintf("open=%t, want %t", err == nil, wantOpen)
	})
}
