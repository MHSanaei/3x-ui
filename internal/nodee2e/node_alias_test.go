package nodee2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
)

// An inbound renamed on the node's own panel is tracked by the master under another tag.
func TestAliasedInboundKeepsMasterEditsAcrossRestart(t *testing.T) {
	bin := panelBinary(t)
	const nodeTag = "node-side-name"
	slots := make(chan struct{}, 3) // Each case runs two panels, each with its own core.

	find := func(t *testing.T, p *panel, port int) inboundView {
		t.Helper()
		ib, ok := p.inboundOnPort(port)
		if !ok {
			t.Fatalf("%s has no inbound on port %d", p.name, port)
		}
		return ib
	}
	// edit posts the stored row back with only these fields changed: any other difference
	// would itself be a config change for the next sync to record.
	edit := func(t *testing.T, p *panel, port int, changes map[string]any) {
		t.Helper()
		path := fmt.Sprintf("/panel/api/inbounds/%%s/%d", find(t, p, port).Id)
		var row map[string]any
		if err := json.Unmarshal(p.call(http.MethodGet, fmt.Sprintf(path, "get"), nil), &row); err != nil {
			t.Fatal(err)
		}
		for field, value := range changes {
			row[field] = value
		}
		p.call(http.MethodPost, fmt.Sprintf(path, "update"), row)
	}
	addClient := func(t *testing.T, p *panel, port int, email string) {
		t.Helper()
		p.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
			"client": vlessClient(email), "inboundIds": []int{find(t, p, port).Id},
		})
	}

	// setup leaves the master stopped, with an inbound it imported from the node and the node
	// then renamed. With pushedOnce the master delivered one edit of its own before that.
	setup := func(t *testing.T, selected, pushedOnce bool, emails ...string) (*pair, int) {
		t.Helper()
		slots <- struct{}{}
		t.Cleanup(func() { <-slots })
		master, node := newPanel(t, bin, "alias-master"), newPanel(t, bin, "alias-node")
		token := node.mintToken("alias-link", "node-sync")
		master.start()
		node.start()
		pr, port := &pair{t: t, master: master, node: node}, freePort(t)
		node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("original", port, nil))
		for _, email := range emails {
			addClient(t, node, port, email)
		}
		var enrolled struct {
			Id int `json:"id"`
		}
		enrollment := map[string]any{
			"name": "alias-node", "scheme": "http", "address": "127.0.0.1", "port": node.port, "basePath": "/",
			"apiToken": token, "enable": true, "allowPrivateAddress": true, "inboundSyncMode": "all",
		}
		if selected {
			// A snapshot left empty by the selection is never swept against, so a second tag stays reported.
			beside := freePort(t)
			node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("beside", beside, nil))
			enrollment["inboundSyncMode"] = "selected"
			enrollment["inboundTags"] = []string{find(t, node, port).Tag, find(t, node, beside).Tag}
		}
		obj := master.call(http.MethodPost, "/panel/api/nodes/add", enrollment)
		if err := json.Unmarshal(obj, &enrolled); err != nil || enrolled.Id == 0 {
			t.Fatalf("node enrollment = %s: %v", obj, err)
		}
		pr.nodeID = enrolled.Id
		eventually(t, settleTimeout, "master imports the node inbound", func() (bool, string) {
			ib, ok := pr.masterInbound(port)
			return ok && hasAll(ib.emails(), emails...), fmt.Sprintf("found=%t emails=%v", ok, ib.emails())
		})
		if pushedOnce {
			edit(t, master, port, map[string]any{"remark": "pushed-once"})
			pr.waitNode("an edit before the rename", port, func(ib inboundView) bool { return ib.Remark == "pushed-once" })
		}
		// The node holds an edit before the master has recorded it as delivered.
		eventually(t, settleTimeout, "master has nothing pending for the node", func() (bool, string) {
			var state struct {
				ConfigDirty bool `json:"configDirty"`
			}
			if err := json.Unmarshal(master.call(http.MethodGet, fmt.Sprintf("/panel/api/nodes/get/%d", pr.nodeID), nil), &state); err != nil {
				t.Fatal(err)
			}
			return !state.ConfigDirty, "configDirty=true"
		})
		edit(t, node, port, map[string]any{"tag": nodeTag})
		if ib := find(t, node, port); ib.Tag != nodeTag {
			t.Fatalf("node tag = %q, want %q", ib.Tag, nodeTag)
		}
		master.stop()
		return pr, port
	}
	// converge waits for the change on the node, then for a later clean sync, which importing
	// a new node inbound proves, and requires both panels to still hold the change.
	converge := func(pr *pair, port int, what string, ok func(inboundView) bool) {
		pr.t.Helper()
		pr.waitNode(what, port, ok)
		marker := freePort(pr.t)
		pr.node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("marker", marker, nil))
		eventually(pr.t, settleTimeout, "a later clean sync", func() (bool, string) {
			_, found := pr.masterInbound(marker)
			return found, "marker inbound not imported"
		})
		for _, p := range []*panel{pr.master, pr.node} {
			if ib := find(pr.t, p, port); !ok(ib) {
				pr.t.Fatalf("%s undone on %s by a later sync: remark=%q emails=%v", what, p.name, ib.Remark, ib.emails())
			}
		}
	}

	for _, tc := range []struct {
		name       string
		pushedOnce bool
	}{{"imported, never pushed", false}, {"pushed once before", true}} {
		t.Run("remark edit/"+tc.name, func(t *testing.T) {
			t.Parallel()
			pr, port := setup(t, false, tc.pushedOnce)
			pr.master.start()
			edit(t, pr.master, port, map[string]any{"remark": "edited-after-restart"})
			converge(pr, port, "the edited remark", func(ib inboundView) bool { return ib.Remark == "edited-after-restart" })
		})
		// An inbound without clients would be pushed again by the empty-snapshot guard (#6734).
		t.Run("client add/"+tc.name, func(t *testing.T) {
			t.Parallel()
			pr, port := setup(t, false, tc.pushedOnce, "staying")
			pr.master.start()
			addClient(t, pr.master, port, "late-client")
			converge(pr, port, "the added client", func(ib inboundView) bool { return hasAll(ib.emails(), "late-client", "staying") })
		})
		t.Run("client detach/"+tc.name, func(t *testing.T) {
			t.Parallel()
			pr, port := setup(t, false, tc.pushedOnce, "leaving", "staying")
			pr.master.start()
			pr.master.call(http.MethodPost, "/panel/api/clients/leaving/detach", map[string]any{"inboundIds": []int{find(t, pr.master, port).Id}})
			converge(pr, port, "the detached client", func(ib inboundView) bool {
				return !slices.Contains(ib.emails(), "leaving") && slices.Contains(ib.emails(), "staying")
			})
		})
		t.Run("unedited alias keeps a client added on the node/"+tc.name, func(t *testing.T) {
			t.Parallel()
			pr, port := setup(t, false, tc.pushedOnce, "staying")
			addClient(t, pr.node, port, "node-only")
			// With the node down the other inbound stays pending, so the first contact is a
			// reconcile that finds the alias and not a clean sync that imports the client.
			pr.node.stop()
			pr.master.start()
			other := freePort(t)
			pr.master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("other", other, &pr.nodeID))
			pr.node.start()
			pr.waitNode("the other inbound", other, func(inboundView) bool { return true })
			converge(pr, port, "the client added on the node", func(ib inboundView) bool { return hasAll(ib.emails(), "node-only", "staying") })
			if ib := find(t, pr.node, port); ib.Tag != nodeTag {
				t.Fatalf("node tag = %q after an unedited alias was found, want %q", ib.Tag, nodeTag)
			}
		})
	}
	// The selection lists the old tag only, and a restarted master has no runtime that learned the
	// new one: read as a deletion, the rename cost the master the inbound and its clients.
	t.Run("selected node keeps the renamed inbound across a master restart", func(t *testing.T) {
		t.Parallel()
		pr, port := setup(t, true, false, "staying")
		addClient(t, pr.node, port, "node-only")
		pr.master.start()
		eventually(t, settleTimeout, "the renamed inbound's new client reaches the master", func() (bool, string) {
			ib, found := pr.masterInbound(port)
			return found && hasAll(ib.emails(), "node-only", "staying"), fmt.Sprintf("found=%t emails=%v", found, ib.emails())
		})
	})
}
