package nodee2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// copyDatabase copies the panel's stopped SQLite database between its folder and a backup.
func copyDatabase(t *testing.T, from, to string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		target := filepath.Join(to, "x-ui.db"+suffix)
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		source, err := os.Open(filepath.Join(from, "x-ui.db"+suffix))
		if os.IsNotExist(err) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out, err := os.Create(target)
		if err == nil {
			_, err = io.Copy(out, source)
			_ = out.Close()
		}
		_ = source.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// A node put back on yesterday's backup reports yesterday's inbounds and clients. The master took that
// for the node's own edits and deleted everything made since.
func TestRestoredNodeGetsTheMastersConfigBack(t *testing.T) {
	bin := panelBinary(t)
	if os.Getenv("XUI_NODE_E2E_POSTGRES_DSN") != "" {
		t.Skip("the backup in this test is a copy of the SQLite file")
	}
	master, node := newPanel(t, bin, "master"), newPanel(t, bin, "node")
	token := node.mintToken("master-link", "node-sync")
	master.start()
	node.start()
	var added struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": "restored", "scheme": "http", "address": "127.0.0.1", "port": node.port, "basePath": "/",
		"apiToken": token, "enable": true, "allowPrivateAddress": true,
	}), &added); err != nil {
		t.Fatal(err)
	}
	nodeID := added.ID

	firstPort, secondPort := freePort(t), freePort(t)
	var first inboundView
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add",
		vlessInbound("before", firstPort, &nodeID, vlessClient("stays"), vlessClient("deleted-later"))), &first); err != nil {
		t.Fatal(err)
	}
	emails := func(p *panel, port int) string {
		ib, _ := p.inboundOnPort(port)
		return strings.Join(slices.Sorted(slices.Values(ib.emails())), ",")
	}
	state := func(p *panel) string { return fmt.Sprintf("%s | %s", emails(p, firstPort), emails(p, secondPort)) }
	reaches := func(what string, p *panel, want string) {
		t.Helper()
		eventually(t, settleTimeout, what, func() (bool, string) { got := state(p); return got == want, got })
	}
	reaches("the first inbound reaches the node", node, "deleted-later,stays | ")
	// The master has to have seen this state, or nothing marks the later one as older.
	time.Sleep(12 * time.Second)

	backup := t.TempDir()
	node.stop()
	copyDatabase(t, filepath.Join(node.dir, "db"), backup)
	node.start()

	master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("after", secondPort, &nodeID, vlessClient("new-inbound")))
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": vlessClient("new-client"), "inboundIds": []int{first.Id}})
	master.call(http.MethodPost, "/panel/api/clients/del/deleted-later", nil)
	const want = "new-client,stays | new-inbound"
	reaches("the later changes reach the node", node, want)
	time.Sleep(12 * time.Second)

	node.stop()
	copyDatabase(t, backup, filepath.Join(node.dir, "db"))
	node.start()
	reaches("the restored node holds the master's config again", node, want)
	time.Sleep(12 * time.Second)
	if got := state(master); got != want {
		t.Fatalf("master took the restored backup for edits: %s, want %s", got, want)
	}
}
