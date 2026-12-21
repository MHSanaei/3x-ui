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
	"slices"
	"sync/atomic"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

type wireCounters struct {
	protoAccept   atomic.Int64
	protoReqBody  atomic.Int64
	protoRespBody atomic.Int64
	jsonRespBody  atomic.Int64
}

func startWireProxy(t *testing.T, targetURL string) (*httptest.Server, *wireCounters) {
	t.Helper()
	u, err := url.Parse(targetURL)
	if err != nil {
		t.Fatal(err)
	}
	counters := &wireCounters{}
	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if wirecodec.IsProtobufMediaType(resp.Header.Get("Content-Type")) {
			counters.protoRespBody.Add(1)
		} else {
			counters.jsonRespBody.Add(1)
		}
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wirecodec.AcceptsProtobuf(r.Header.Get("Accept")) {
			counters.protoAccept.Add(1)
		}
		if wirecodec.IsProtobufMediaType(r.Header.Get("Content-Type")) {
			counters.protoReqBody.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, counters
}

func runBinaryPairSyncCheck(t *testing.T, masterBin, nodeBin string, expectProtobuf bool) {
	t.Helper()
	master := newPanel(t, masterBin, "pb-master")
	node := newPanel(t, nodeBin, "pb-node")
	token := node.mintToken("pb-link", "node-sync")
	node.start()
	master.start()

	proxySrv, wire := startWireProxy(t, node.url())
	proxyAddr := proxySrv.Listener.Addr().(*net.TCPAddr)

	prePort := freePort(t)
	node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("pre-existing", prePort, nil, vlessClient("adopted@example.com")))

	nodeAddObj := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": "pb-peer", "scheme": "http", "address": "127.0.0.1", "port": proxyAddr.Port,
		"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
	})
	var createdNode struct {
		Id int `json:"id"`
	}
	if err := json.Unmarshal(nodeAddObj, &createdNode); err != nil || createdNode.Id <= 0 {
		t.Fatalf("decode added node: err=%v body=%s", err, nodeAddObj)
	}

	eventually(t, settleTimeout, "master adopts pre-existing node inbound", func() (bool, string) {
		for _, ib := range master.inbounds() {
			if ib.Port == prePort && ib.NodeID != nil && *ib.NodeID == createdNode.Id {
				return slices.Contains(ib.emails(), "adopted@example.com"), fmt.Sprintf("adopted emails=%v", ib.emails())
			}
		}
		return false, "pre-existing inbound not yet adopted"
	})

	if expectProtobuf {
		eventually(t, settleTimeout, "master/node negotiate Protobuf responses", func() (bool, string) {
			return wire.protoRespBody.Load() > 0 && wire.protoAccept.Load() > 0,
				fmt.Sprintf("protoAccept=%d protoResp=%d jsonResp=%d", wire.protoAccept.Load(), wire.protoRespBody.Load(), wire.jsonRespBody.Load())
		})
	}

	// Push a new inbound, then create, update, and delete a client via the master.
	pushedPort := freePort(t)
	pushedObj := master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("pushed-proto", pushedPort, &createdNode.Id))
	var pushed inboundView
	if err := json.Unmarshal(pushedObj, &pushed); err != nil {
		t.Fatalf("decode pushed inbound: %v", err)
	}
	eventually(t, settleTimeout, "node receives pushed inbound", func() (bool, string) {
		ib, ok := node.inboundOnPort(pushedPort)
		return ok && ib.Remark == "pushed-proto", fmt.Sprintf("found=%t remark=%q", ok, ib.Remark)
	})

	if expectProtobuf {
		// Restart before the client delete: a delete retry failing in the restart gap
		// holds every push to this node for the master's 30 s delete retry window.
		node.stop()
		node.start()
		secondPort := freePort(t)
		master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("post-restart", secondPort, &createdNode.Id))
		eventually(t, settleTimeout, "node converges after process restart", func() (bool, string) {
			ib, ok := node.inboundOnPort(secondPort)
			return ok && ib.Remark == "post-restart", fmt.Sprintf("found=%t remark=%q", ok, ib.Remark)
		})
	}

	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client":     map[string]any{"email": "proto-c1", "enable": true, "comment": "initial"},
		"inboundIds": []int{pushed.Id},
	})
	eventually(t, settleTimeout, "node receives created client", func() (bool, string) {
		ib, ok := node.inboundOnPort(pushedPort)
		if !ok {
			return false, "pushed inbound not on node"
		}
		return slices.Contains(ib.emails(), "proto-c1"), fmt.Sprintf("emails=%v", ib.emails())
	})

	master.call(http.MethodPost, "/panel/api/clients/update/proto-c1", map[string]any{
		"email": "proto-c1", "enable": false, "limitIp": 2,
	})
	eventually(t, settleTimeout, "node applies partial client update", func() (bool, string) {
		ib, ok := node.inboundOnPort(pushedPort)
		if !ok {
			return false, "pushed inbound missing"
		}
		c := ib.client("proto-c1")
		if c == nil {
			return false, "proto-c1 missing"
		}
		return c["enable"] == false && c["limitIp"] == float64(2) && c["comment"] == "initial",
			fmt.Sprintf("client=%v", c)
	})

	master.call(http.MethodPost, "/panel/api/clients/del/proto-c1", nil)
	eventually(t, settleTimeout, "node removes deleted client", func() (bool, string) {
		ib, ok := node.inboundOnPort(pushedPort)
		if !ok {
			return false, "pushed inbound disappeared"
		}
		return !slices.Contains(ib.emails(), "proto-c1"), fmt.Sprintf("emails=%v", ib.emails())
	})

	if expectProtobuf {
		if wire.protoReqBody.Load() == 0 || wire.protoRespBody.Load() == 0 {
			t.Fatalf("expected bidirectional Protobuf wire traffic: reqBody=%d respBody=%d", wire.protoReqBody.Load(), wire.protoRespBody.Load())
		}
	} else {
		if wire.protoAccept.Load() != 0 || wire.protoReqBody.Load() != 0 || wire.protoRespBody.Load() != 0 {
			t.Fatalf("mixed-version pair unexpectedly sent Protobuf: accept=%d req=%d resp=%d",
				wire.protoAccept.Load(), wire.protoReqBody.Load(), wire.protoRespBody.Load())
		}
		if wire.jsonRespBody.Load() == 0 {
			t.Fatal("expected JSON responses on mixed-version pair")
		}
	}
}

func TestNodeProtobufWireNegotiationAndRestartE2E(t *testing.T) {
	bin := panelBinary(t)
	runBinaryPairSyncCheck(t, bin, bin, true)
}

func TestNodeProtobufMixedVersionBinariesE2E(t *testing.T) {
	current := panelBinary(t)
	legacy := os.Getenv("XUI_NODE_E2E_PRE_UPGRADE_BINARY")
	if legacy == "" {
		t.Skip("requires XUI_NODE_E2E_PRE_UPGRADE_BINARY")
	}
	t.Run("new_master_old_node", func(t *testing.T) {
		runBinaryPairSyncCheck(t, current, legacy, false)
	})
	t.Run("old_master_new_node", func(t *testing.T) {
		runBinaryPairSyncCheck(t, legacy, current, false)
	})
}
