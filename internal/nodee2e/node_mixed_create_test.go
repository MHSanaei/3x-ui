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
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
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
	var lostAck atomic.Bool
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
		if host == receivers[0] {
			address, err := url.Parse(host.url())
			if err != nil {
				t.Fatal(err)
			}
			proxy := httputil.NewSingleHostReverseProxy(address)
			proxy.ModifyResponse = func(res *http.Response) error {
				if !strings.HasSuffix(res.Request.URL.Path, "/clients/add") || res.StatusCode != http.StatusOK || lostAck.Load() {
					return nil
				}
				data, err := matrixResponseBody(res)
				if err != nil {
					return err
				}
				var ack struct{ Success bool }
				if wirecodec.IsProtobufMediaType(res.Header.Get("Content-Type")) {
					env, err := nodepb.UnmarshalEnvelopeBounded(data, nodepb.DefaultEnvelopeLimits)
					if err != nil {
						return err
					}
					ack.Success = env.Success
				} else if err := json.Unmarshal(data, &ack); err != nil {
					return err
				}
				if ack.Success && lostAck.CompareAndSwap(false, true) {
					defer res.Body.Close()
					<-res.Request.Context().Done()
					return res.Request.Context().Err()
				}
				return nil
			}
			forwarder := httptest.NewServer(proxy)
			t.Cleanup(forwarder.Close)
			addr, err := url.Parse(forwarder.URL)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(addr.Port())
			if err != nil {
				t.Fatal(err)
			}
			master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
				"name": host.name, "scheme": "http", "address": addr.Hostname(), "port": port, "basePath": "/",
				"apiToken": host.mintToken("mixed-recovery", "node-sync"), "enable": true, "allowPrivateAddress": true,
			})
		} else if host != master {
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
	var result struct {
		NodePending bool
		NodeResults []struct{ Status, Reason string }
	}
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/clients/add", body), &result); err != nil {
		t.Fatal(err)
	}
	var timedOut, applied bool
	for _, node := range result.NodeResults {
		timedOut = timedOut || node.Status == "pending" && node.Reason == "timeout"
		applied = applied || node.Status == "applied"
	}
	if !lostAck.Load() || !result.NodePending || !timedOut || !applied {
		t.Fatalf("expected one lost acknowledgement and a healthy receiver: %+v", result)
	}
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

func TestEnabledAliasDeleteRemovesLiveVLESSUser(t *testing.T) {
	bin := panelBinary(t)
	if os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("requires Xray")
	}
	p := newPanel(t, bin, "enabled-alias-delete")
	target := newPayloadTarget(t)
	p.allowFixturePayload(target.Listener.Addr().(*net.TCPAddr).Port)
	p.start()
	port := freePort(t)
	var inbound inboundView
	if err := json.Unmarshal(p.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("alias", port, nil)), &inbound); err != nil {
		t.Fatal(err)
	}
	const email = "enabled-alias-e2e"
	client := vlessClient(email)
	credential := newUUID(email)
	p.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": client, "inboundIds": []int{inbound.Id}})
	probeVLESSPayload(t, port, credential, target)
	raw := fmt.Sprintf(`{"decryption":"none","clients":[{"Email":%q,"id":%q,"\u0045nable":true}]}`, email, credential)
	setFixtureInboundSettings(p, inbound.Id, raw)
	p.call(http.MethodPost, "/panel/api/clients/del/"+email, nil)
	api := &xray.XrayAPI{}
	if err := api.Init(p.corePort); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	eventually(t, settleTimeout, "Xray removed the enabled aliased user", func() (bool, string) {
		present, err := api.HasInboundUser(t.Context(), email)
		return err == nil && !present, fmt.Sprintf("present=%t err=%v", present, err)
	})
}
