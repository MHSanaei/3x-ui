package nodee2e

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func selfSignedTLSStream(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"node.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	lines := func(kind string, der []byte) []string {
		return strings.Split(strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))), "\n")
	}
	stream, err := json.Marshal(map[string]any{
		"network": "tcp", "security": "tls",
		"tlsSettings": map[string]any{"certificates": []any{map[string]any{"certificate": lines("CERTIFICATE", cert), "key": lines("PRIVATE KEY", der)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(stream)
}

// httpStatus asks the inbound on port like a browser would: only an inbound behind it can answer.
func httpStatus(port int, path string) (int, error) {
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 3 * time.Second}, Config: &tls.Config{InsecureSkipVerify: true, ServerName: "node.test"}}
	conn, err := dialer.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: node.test\r\nConnection: close\r\n\r\n", path); err != nil {
		return 0, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

func fallbackDestsOf(ib inboundView) []string {
	raw := ib.Settings
	var text string
	if json.Unmarshal(raw, &text) == nil {
		raw = json.RawMessage(text)
	}
	var settings struct {
		Fallbacks []struct{ Dest string }
	}
	_ = json.Unmarshal(raw, &settings)
	dests := []string{}
	for _, fallback := range settings.Fallbacks {
		dests = append(dests, fallback.Dest)
	}
	return dests
}

func TestNodeFallsBackToTheInboundsItServes(t *testing.T) {
	bin := panelBinary(t)
	master, node := newPanel(t, bin, "fallback-master"), newPanel(t, bin, "fallback-node")
	master.start()
	node.start()
	nodeID := enrollRoutingNode(t, master, node, "node-sync")
	hostPort, sitePort, laterPort := freePort(t), freePort(t), freePort(t)
	const websocket = `{"network":"ws","security":"none","wsSettings":{"path":"/ws"}}`
	host := vlessInbound("host", hostPort, &nodeID, vlessClient("fallback-client"))
	host["streamSettings"] = selfSignedTLSStream(t)
	site, later := vlessInbound("site", sitePort, &nodeID), vlessInbound("later", laterPort, &nodeID)
	site["streamSettings"], later["streamSettings"], later["enable"] = websocket, websocket, false
	for _, inbound := range []map[string]any{host, site, later} {
		master.call(http.MethodPost, "/panel/api/inbounds/add", inbound)
	}
	id := func(port int) int {
		ib, ok := master.inboundOnPort(port)
		if !ok {
			t.Fatalf("the master has no inbound on port %d", port)
		}
		return ib.Id
	}
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/%d/fallbacks", id(hostPort)), map[string]any{
		"fallbacks": []any{map[string]any{"childId": id(sitePort)}, map[string]any{"childId": id(laterPort), "path": "/later"}},
	})
	dest := func(port int) string { return fmt.Sprintf("127.0.0.1:%d", port) }
	falls := func(what string, dests ...string) {
		t.Helper()
		eventually(t, 2*settleTimeout, what, func() (bool, string) {
			there, _ := node.inboundOnPort(hostPort)
			status, err := httpStatus(hostPort, "/")
			got := fallbackDestsOf(there)
			return fmt.Sprint(got) == fmt.Sprint(dests) && err == nil && status >= 400 && len(there.emails()) == 1,
				fmt.Sprintf("dests=%v status=%d err=%v clients=%v", got, status, err, there.emails())
		})
	}
	falls("the fallback to the inbound that serves", dest(sitePort))
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/setEnable/%d", id(laterPort)), map[string]any{"enable": true})
	falls("the second fallback once its inbound is on", dest(sitePort), dest(laterPort))
	node.stop()
	node.start()
	falls("both fallbacks after a restart of the node", dest(sitePort), dest(laterPort))

	// A web server of the node's own: the master cannot lead there, but keeps nobody else waiting.
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	t.Cleanup(web.Close)
	own := map[string]any{"dest": web.Listener.Addr().String()}
	setFallbacks := func(p *panel, id int, rules ...any) {
		p.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/%d/fallbacks", id), map[string]any{"fallbacks": rules})
	}
	setFallbacks(master, id(hostPort), own, map[string]any{"childId": id(sitePort), "path": "/moved"}, map[string]any{"childId": id(laterPort)})
	falls("the fallbacks beside a refused one", dest(sitePort), dest(laterPort))

	there, _ := node.inboundOnPort(hostPort)
	setFallbacks(master, id(hostPort))
	setFallbacks(node, there.Id, own)
	host["remark"] = "edited"
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", id(hostPort)), host)
	eventually(t, 2*settleTimeout, "the node's own web server behind the host", func() (bool, string) {
		there, _ := node.inboundOnPort(hostPort)
		status, err := httpStatus(hostPort, "/")
		return status == http.StatusTeapot && there.Remark == "edited" && len(fallbackDestsOf(there)) == 0,
			fmt.Sprintf("status=%d err=%v remark=%q dests=%v", status, err, there.Remark, fallbackDestsOf(there))
	})
}
