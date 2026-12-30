package runtime

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// A panel keys a node of its own without a GUID as node:<id>. Read as it is, node 1 of our node 4 would be
// our node 1, and node 4 of our node 4 would be that node itself.
func TestNodesKeysForItsOwnNodesAreNotOurs(t *testing.T) {
	const (
		inbounds = `[{"id":7,"tag":"own","port":443,"protocol":"vless","settings":{"clients":[]},"originNodeGuid":"guid-4"},
			{"id":8,"tag":"deep","port":443,"protocol":"vless","settings":{"clients":[]},"nodeId":4,"originNodeGuid":"node:4"}]`
		trees = `{"guid-4":["a"],"node:4":["b"]}`
	)
	compact := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if compact {
			w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		}
		switch r.URL.Path {
		case "/panel/api/inbounds/list", "/panel/api/inbounds/catalog":
			fmt.Fprintf(w, `{"success":true,"obj":%s}`, inbounds)
		case "/panel/api/inbounds/trafficSnapshot":
			fmt.Fprintf(w, `{"success":true,"obj":{"version":1,"revision":"r1","structure":{"inbounds":%s,"attachments":[]},"inboundTraffic":[{"id":7},{"id":8}],"clients":[],"lastOnlineMap":{},"onlineTree":%s,"activeInboundTree":%s}}`, inbounds, trees, trees)
		case "/panel/api/clients/onlinesByGuid", "/panel/api/clients/activeInbounds":
			fmt.Fprintf(w, `{"success":true,"obj":%s}`, trees)
		case "/panel/api/clients/clientIpsByGuid":
			fmt.Fprint(w, `{"success":true,"obj":{"guid-4":{"a":[]},"node:4":{"b":[]}}}`)
		default:
			fmt.Fprint(w, `{"success":true,"obj":{}}`)
		}
	}))
	defer server.Close()
	node := nodeForPlainServer(t, server, "verify", "token")
	node.Id, node.Guid = 4, "guid-4"
	remote := NewRemote(node, nil)

	want := []string{"guid-4", "node:4/node:4"}
	check := func(what string, got []string) {
		t.Helper()
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: servers %q, want %q", what, got, want)
		}
	}
	for _, mode := range []string{"legacy", "compact"} {
		snap, err := remote.FetchTrafficSnapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.StructuralRevision != ""; got != (mode == "compact") {
			t.Fatalf("%s snapshot came compact: %t", mode, got)
		}
		check(mode+" snapshot", []string{snap.Inbounds[0].OriginNodeGuid, snap.Inbounds[1].OriginNodeGuid})
		check(mode+" online tree", slices.Collect(maps.Keys(snap.OnlineTree)))
		check(mode+" activity tree", slices.Collect(maps.Keys(snap.ActiveInboundTree)))
		compact = true
		if _, err := remote.FetchClientIpsByGuid(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	listed, err := remote.ListInboundOptions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	check("catalog", []string{listed[0].OriginNodeGuid, listed[1].OriginNodeGuid})
	whole, err := remote.FetchInbounds(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	check("full list", []string{whole[7].OriginNodeGuid, whole[8].OriginNodeGuid})
	ips, err := remote.FetchClientIpsByGuid(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	check("client addresses", slices.Collect(maps.Keys(ips)))
}
