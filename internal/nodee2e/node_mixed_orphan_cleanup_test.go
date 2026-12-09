package nodee2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
)

func TestNodeMixedOrphanCleanupPreservesDeferredAttach(t *testing.T) {
	bin := panelBinary(t)
	old := os.Getenv("XUI_NODE_E2E_OLD_BINARY")
	if old == "" {
		t.Skip("requires a baseline panel")
	}
	master := newPanel(t, bin, "orphan-master")
	current := newPanel(t, bin, "orphan-current")
	legacy := newPanel(t, old, "orphan-legacy")
	ports := make(map[*panel]int)
	for _, host := range []*panel{master, current, legacy} {
		host.start()
		ports[host] = freePort(t)
		host.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound(host.name, ports[host], nil))
		if host != master {
			enrollTrafficNode(t, master, host)
		}
	}
	inboundIDs := make(map[*panel]int)
	for _, host := range []*panel{master, current, legacy} {
		eventually(t, settleTimeout, "master has "+host.name+" inbound", func() (bool, string) {
			ib, ok := master.inboundOnPort(ports[host])
			if ok {
				inboundIDs[host] = ib.Id
			}
			return ok, fmt.Sprint(ports[host])
		})
	}
	const attached, removed = "mixed-attach-before-cleanup", "mixed-explicit-orphan"
	localIDs := []int{inboundIDs[master]}
	create := func(email string) {
		master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
			"client": map[string]any{"email": email, "subId": email, "enable": true}, "inboundIds": localIDs,
		})
	}
	for _, email := range []string{attached, removed} {
		create(email)
		master.call(http.MethodPost, "/panel/api/clients/"+email+"/detach", map[string][]int{"inboundIds": localIDs})
	}
	legacy.stop()
	master.call(http.MethodPost, "/panel/api/clients/"+attached+"/attach", map[string][]int{
		"inboundIds": {inboundIDs[current], inboundIDs[legacy]},
	})
	var result struct{ Deleted int }
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/clients/delOrphans", nil), &result); err != nil || result.Deleted != 1 {
		t.Fatalf("explicit cleanup = %+v err=%v, want the unattached client only", result, err)
	}
	master.call(http.MethodPost, "/panel/api/inbounds/pushClientTraffics", map[string]any{
		"masterGuid": "stale-peer", "traffics": []map[string]any{{"email": removed, "up": 100}},
	})
	if result, err := master.try(http.MethodGet, "/panel/api/clients/get/"+removed, nil); err != nil || result.Success {
		t.Fatalf("deleted orphan survived late accounting: %+v %v", result, err)
	}
	legacy.start()
	for _, peer := range []*panel{current, legacy} {
		eventually(t, settleTimeout, peer.name+" receives the attach after cleanup", func() (bool, string) {
			ib, ok := peer.inboundOnPort(ports[peer])
			return ok && ib.client(attached) != nil && ib.client(removed) == nil, fmt.Sprint(ib.emails())
		})
	}
	create(removed)
	master.call(http.MethodGet, "/panel/api/clients/get/"+removed, nil)
}
