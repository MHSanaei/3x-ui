package nodee2e

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"testing"
)

func TestNodeMixedCreateConverges(t *testing.T) {
	bin := panelBinary(t)
	old := os.Getenv("XUI_NODE_E2E_OLD_BINARY")
	if old == "" || os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("requires a baseline panel and Xray")
	}
	target := newPayloadTarget(t)
	payloadPort := target.Listener.Addr().(*net.TCPAddr).Port
	master := newPanel(t, bin, "mixed-create-master")
	receivers := []*panel{newPanel(t, bin, "mixed-current"), newPanel(t, old, "mixed-legacy")}
	master.allowFixturePayload(payloadPort)
	master.start()
	ports := make(map[*panel][]int)
	for _, host := range append([]*panel{master}, receivers...) {
		if host != master {
			host.allowFixturePayload(payloadPort)
			host.start()
		}
		for i := range 2 {
			port := freePort(t)
			host.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound(fmt.Sprintf("%s-%d", host.name, i), port, nil))
			ports[host] = append(ports[host], port)
		}
		if host != master {
			enrollTrafficNode(t, master, host)
		}
	}
	var ids []int
	for _, host := range append([]*panel{master}, receivers...) {
		for _, port := range ports[host] {
			eventually(t, settleTimeout, "master has the inbound", func() (bool, string) {
				ib, ok := master.inboundOnPort(port)
				if ok {
					ids = append(ids, ib.Id)
				}
				return ok, fmt.Sprint(port)
			})
		}
	}
	const email = "mixed-create-e2e"
	body := map[string]any{
		"client":     map[string]any{"email": email, "subId": "mixed-create-fixed", "enable": true},
		"inboundIds": ids,
	}
	master.call(http.MethodPost, "/panel/api/clients/add", body)
	var credential string
	verify := func(host *panel, port int) {
		eventually(t, settleTimeout, "client appears once", func() (bool, string) {
			ib, ok := host.inboundOnPort(port)
			if !ok {
				return false, fmt.Sprint(port)
			}
			var count int
			for _, entry := range ib.clients() {
				if entry.email() == email {
					count++
				}
			}
			id, _ := ib.client(email)["id"].(string)
			if credential == "" && id != "" {
				credential = id
			}
			return count == 1 && id != "" && id == credential, fmt.Sprintf("port=%d count=%d", port, count)
		})
		probeVLESSPayload(t, port, credential, target)
	}
	for _, host := range append([]*panel{master}, receivers...) {
		for _, port := range ports[host] {
			verify(host, port)
		}
	}

	legacy := receivers[1]
	legacy.stop()
	legacy.start()
	master.call(http.MethodPost, "/panel/api/clients/add", body)
	for _, port := range ports[legacy] {
		verify(legacy, port)
	}
}
