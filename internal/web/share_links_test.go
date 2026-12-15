package web

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/sub"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// linkPanel is the real panel router with the real share-link provider and an admin token.
type linkPanel struct {
	t     *testing.T
	base  string
	token string
}

type linkResponse struct {
	status  int
	Success bool            `json:"success"`
	Msg     string          `json:"msg"`
	Obj     json.RawMessage `json:"obj"`
}

func newLinkPanel(t *testing.T) *linkPanel {
	t.Helper()
	srv := newMCPTestServer(t)
	service.RegisterSubLinkProvider(sub.NewLinkProvider())
	t.Cleanup(func() { service.RegisterSubLinkProvider(nil) })
	return &linkPanel{t: t, base: srv.URL, token: createToken(t, "admin", model.ApiScopeAdmin)}
}

func (p *linkPanel) request(method, path, token string, body any, header http.Header) linkResponse {
	p.t.Helper()
	var payload bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&payload).Encode(body); err != nil {
			p.t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, p.base+"/panel/api"+path, &payload)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for key, values := range header {
		if key == "Host" {
			req.Host = values[0]
			continue
		}
		req.Header[key] = values
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out := linkResponse{status: resp.StatusCode}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

func (p *linkPanel) addInbound(inbound map[string]any) int {
	p.t.Helper()
	res := p.request(http.MethodPost, "/inbounds/add", p.token, inbound, nil)
	var created struct {
		Id int `json:"id"`
	}
	if err := json.Unmarshal(res.Obj, &created); !res.Success || err != nil || created.Id == 0 {
		p.t.Fatalf("add inbound %v: %d %s (%v)", inbound["remark"], res.status, res.Msg, err)
	}
	return created.Id
}

func (p *linkPanel) addClient(client map[string]any, inboundIds ...int) {
	p.t.Helper()
	res := p.request(http.MethodPost, "/clients/add", p.token, map[string]any{"client": client, "inboundIds": inboundIds}, nil)
	if !res.Success {
		p.t.Fatalf("add client %v: %d %s", client["email"], res.status, res.Msg)
	}
}

// links reads a link route and fails unless it answered 200 with success.
func (p *linkPanel) links(path string, header http.Header) []string {
	p.t.Helper()
	res := p.request(http.MethodGet, path, p.token, nil, header)
	var links []string
	if err := json.Unmarshal(res.Obj, &links); res.status != http.StatusOK || !res.Success || err != nil {
		p.t.Fatalf("GET %s = %d %+v (%v)", path, res.status, res, err)
	}
	return links
}

// testTLSSettings writes a throwaway self-signed pair, since saving a TLS inbound reads its files.
func testTLSSettings(t *testing.T, serverName string, alpn ...string) map[string]any {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{serverName}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"serverName": serverName, "alpn": alpn,
		"certificates": []any{map[string]any{"certificateFile": certFile, "keyFile": keyFile}},
		"settings":     map[string]any{"fingerprint": "chrome"},
	}
}

func scopedLinkPaths(email string, inboundId int) [2]string {
	q := "?inboundId=" + strconv.Itoa(inboundId)
	return [2]string{"/inbounds/allLinks" + q, "/clients/links/" + url.PathEscape(email) + q}
}

func vlessInbound(remark string, port int) map[string]any {
	return map[string]any{
		"remark": remark, "protocol": "vless", "port": port, "enable": true,
		"settings":       map[string]any{"clients": []any{}, "decryption": "none"},
		"streamSettings": map[string]any{"network": "tcp", "security": "none"},
	}
}

const linkClientUUID = "11111111-2222-4333-8444-555555555555"

var directHost = http.Header{"Host": {"panel.example.com:2053"}}

// readableLink decodes a vmess:// body so a failure shows which field differs.
func readableLink(t *testing.T, link string) string {
	t.Helper()
	body, ok := strings.CutPrefix(link, "vmess://")
	if !ok {
		return link
	}
	raw, err := base64.StdEncoding.DecodeString(body)
	var obj map[string]any
	if err != nil || json.Unmarshal(raw, &obj) != nil {
		t.Fatalf("undecodable vmess link %q", link)
	}
	canonical, _ := json.Marshal(obj)
	return "vmess://" + string(canonical)
}

// The per-inbound export and the info modal must get the subscription's own link
// for each protocol, through the real routes and with nothing from other inbounds.
func TestScopedShareLinksRenderEachProtocol(t *testing.T) {
	p := newLinkPanel(t)
	inbounds := []struct {
		inbound map[string]any
		want    string
	}{
		{
			map[string]any{
				"remark": "vm", "protocol": "vmess", "port": 39102, "enable": true,
				"settings":       map[string]any{"clients": []any{}},
				"streamSettings": map[string]any{"network": "ws", "security": "none", "wsSettings": map[string]any{"path": "/vm", "host": "cdn.example.com"}},
			},
			`vmess://{"add":"panel.example.com","host":"cdn.example.com","id":"` + linkClientUUID + `","net":"ws","path":"/vm","port":39102,"ps":"vm-alice","scy":"auto","tls":"none","type":"none","v":"2"}`,
		},
		{
			map[string]any{
				"remark": "tj", "protocol": "trojan", "port": 39103, "enable": true,
				"settings":       map[string]any{"clients": []any{}},
				"streamSettings": map[string]any{"network": "grpc", "security": "tls", "grpcSettings": map[string]any{"serviceName": "tj"}, "tlsSettings": testTLSSettings(t, "edge.example.com", "h2")},
			},
			"trojan://BBBBBBBBBBBBBBBBBBBBBB%3D%3D@panel.example.com:39103?alpn=h2&authority=&fp=chrome&security=tls&serviceName=tj&sni=edge.example.com&type=grpc#tj-alice",
		},
		{
			map[string]any{
				"remark": "ss", "protocol": "shadowsocks", "port": 39104, "enable": true,
				"settings":       map[string]any{"method": "2022-blake3-aes-128-gcm", "password": "AAAAAAAAAAAAAAAAAAAAAA==", "network": "tcp,udp", "clients": []any{}},
				"streamSettings": map[string]any{"network": "tcp", "security": "none"},
			},
			"ss://2022-blake3-aes-128-gcm:AAAAAAAAAAAAAAAAAAAAAA%3D%3D:BBBBBBBBBBBBBBBBBBBBBB%3D%3D@panel.example.com:39104?type=tcp#ss-alice",
		},
		{
			map[string]any{
				"remark": "hy", "protocol": "hysteria", "port": 39105, "enable": true,
				"settings":       map[string]any{"version": 2, "clients": []any{}},
				"streamSettings": map[string]any{"network": "hysteria", "security": "tls", "tlsSettings": testTLSSettings(t, "hy.example.com", "h3"), "hysteriaSettings": map[string]any{"version": 2}},
			},
			"hysteria2://hy-auth@panel.example.com:39105?alpn=h3&fp=chrome&security=tls&sni=hy.example.com#hy-alice",
		},
	}
	ids := make([]int, len(inbounds))
	for i, in := range inbounds {
		ids[i] = p.addInbound(in.inbound)
	}
	p.addClient(map[string]any{"email": "alice", "id": linkClientUUID, "password": "BBBBBBBBBBBBBBBBBBBBBB==", "auth": "hy-auth"}, ids...)

	for i, in := range inbounds {
		for _, path := range scopedLinkPaths("alice", ids[i]) {
			got := p.links(path, directHost)
			if len(got) != 1 || readableLink(t, got[0]) != in.want {
				t.Errorf("GET %s:\n got %q\nwant %s", path, got, in.want)
			}
		}
	}
}

// An absent inboundId keeps the unfiltered export; any other value that is not one
// positive id is refused, never widened to every inbound or read as another id.
func TestShareLinkInboundIdQuery(t *testing.T) {
	p := newLinkPanel(t)
	first := p.addInbound(vlessInbound("first", 39201))
	second := p.addInbound(vlessInbound("second", 39202))
	p.addClient(map[string]any{"email": "alice", "id": linkClientUUID}, first, second)
	link := func(remark string, port int) string {
		return "vless://" + linkClientUUID + "@panel.example.com:" + strconv.Itoa(port) + "?encryption=none&security=none&type=tcp#" + remark + "-alice"
	}
	both := []string{link("first", 39201), link("second", 39202)}

	for _, tc := range []struct {
		name, query string
		want        []string
		refusal     string
	}{
		{"absent", "", both, ""},
		{"one inbound", "?inboundId=" + strconv.Itoa(second), both[1:], ""},
		{"empty", "?inboundId=", nil, `invalid inboundId ""`},
		{"malformed", "?inboundId=two", nil, `invalid inboundId "two"`},
		{"zero", "?inboundId=0", nil, `invalid inboundId "0"`},
		{"negative", "?inboundId=-1", nil, `invalid inboundId "-1"`},
		{"signed", "?inboundId=%2B1", nil, `invalid inboundId "+1"`},
		{"leading zero", "?inboundId=01", nil, `invalid inboundId "01"`},
		{"repeated", "?inboundId=1&inboundId=2", nil, "inboundId given 2 times"},
		{"overflow", "?inboundId=9223372036854775808", nil, `invalid inboundId "9223372036854775808"`},
	} {
		for _, route := range []string{"/inbounds/allLinks", "/clients/links/alice"} {
			t.Run(tc.name+" "+route, func(t *testing.T) {
				if tc.refusal == "" {
					if got := p.links(route+tc.query, directHost); !slices.Equal(got, tc.want) {
						t.Fatalf("links = %q, want %q", got, tc.want)
					}
					return
				}
				res := p.request(http.MethodGet, route+tc.query, p.token, nil, directHost)
				if res.status != http.StatusBadRequest || res.Success || !strings.HasSuffix(res.Msg, "("+tc.refusal+")") {
					t.Fatalf("response = %d %+v, want a 400 ending in (%s)", res.status, res, tc.refusal)
				}
			})
		}
	}
}

// The filter adds no way around the panel's auth: tokens without the admin scope
// and anonymous callers stay out of both scoped routes.
func TestScopedShareLinkRoutesKeepPanelAuth(t *testing.T) {
	p := newLinkPanel(t)
	id := p.addInbound(vlessInbound("first", 39301))
	p.addClient(map[string]any{"email": "alice", "id": linkClientUUID}, id)
	for _, tc := range []struct {
		scope string
		code  int
	}{
		{model.ApiScopeMonitor, http.StatusForbidden},
		{model.ApiScopeNodeSync, http.StatusForbidden},
		{model.ApiScopeNodeAdmin, http.StatusForbidden},
		{"", http.StatusNotFound},
	} {
		token := ""
		if tc.scope != "" {
			token = createToken(t, tc.scope, tc.scope)
		}
		for _, path := range scopedLinkPaths("alice", id) {
			if res := p.request(http.MethodGet, path, token, nil, directHost); res.status != tc.code || res.Success {
				t.Errorf("scope %q GET %s = %d %+v, want %d", tc.scope, path, res.status, res, tc.code)
			}
		}
	}
}

// The panel used to build links from the browser's hostname; the backend now
// answers with the subscription's address, so each source must survive the move.
func TestScopedShareLinksAddressSource(t *testing.T) {
	const proxied = "edge.example.net"
	viaProxy := http.Header{"Host": {"panel.example.com:2053"}, "X-Forwarded-Host": {proxied}}
	for _, tc := range []struct {
		name   string
		header http.Header
		setup  func(t *testing.T, p *linkPanel, id int) int
		want   string
	}{
		{name: "direct access uses the request host", header: directHost, want: "panel.example.com:39401"},
		{name: "trusted proxy forwards its host", header: viaProxy, want: proxied + ":39401"},
		{
			name: "untrusted proxy cannot pick the host", header: viaProxy, want: "panel.example.com:39401",
			setup: func(t *testing.T, _ *linkPanel, id int) int {
				saveSetting(t, "trustedProxyCIDRs", "192.0.2.0/24")
				return id
			},
		},
		{
			name: "configured subscription domain wins", header: viaProxy, want: "public.example.org:39401",
			setup: func(t *testing.T, _ *linkPanel, id int) int {
				saveSetting(t, "subDomain", "public.example.org")
				return id
			},
		},
		{
			name: "remote node inbound uses the node address", header: viaProxy, want: "node7.example.com:39401",
			setup: func(t *testing.T, _ *linkPanel, id int) int {
				node := model.Node{Name: "node7", Address: "node7.example.com", Port: 2053, ApiToken: "x"}
				dbCreate(t, &node)
				dbUpdate(t, &model.Inbound{}, id, "node_id", node.Id)
				return id
			},
		},
		{
			name: "host record replaces the address", header: viaProxy, want: "cdn.example.com:8443",
			setup: func(t *testing.T, _ *linkPanel, id int) int {
				dbCreate(t, &model.Host{InboundId: id, Remark: "cdn", Address: "cdn.example.com", Port: 8443})
				return id
			},
		},
		{
			name: "disabled host records fall back to the inbound address", header: viaProxy, want: proxied + ":39401",
			setup: func(t *testing.T, _ *linkPanel, id int) int {
				dbCreate(t, &model.Host{InboundId: id, Remark: "off", Address: "cdn.example.com", Port: 8443, IsDisabled: true})
				return id
			},
		},
		{
			name: "hosts closed to share links give no link", header: viaProxy, want: "",
			setup: func(t *testing.T, _ *linkPanel, id int) int {
				dbCreate(t, &model.Host{InboundId: id, Remark: "json only", Address: "cdn.example.com", Port: 8443, ExcludeFromSubTypes: []string{"raw"}})
				return id
			},
		},
		{
			name: "fallback child is reached through its master", header: viaProxy, want: proxied + ":39443",
			setup: func(t *testing.T, p *linkPanel, id int) int {
				master := p.addInbound(map[string]any{
					"remark": "master", "protocol": "vless", "port": 39443, "enable": true,
					"settings":       map[string]any{"clients": []any{}, "decryption": "none"},
					"streamSettings": map[string]any{"network": "tcp", "security": "tls", "tlsSettings": testTLSSettings(t, "master.example.com")},
				})
				dbUpdate(t, &model.Inbound{}, id, "listen", "127.0.0.1")
				dbCreate(t, &model.InboundFallback{MasterId: master, ChildId: id})
				return id
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newLinkPanel(t)
			id := p.addInbound(vlessInbound("edge", 39401))
			p.addClient(map[string]any{"email": "alice", "id": linkClientUUID}, id)
			if tc.setup != nil {
				id = tc.setup(t, p, id)
				service.InvalidateSettingsCache()
				service.InvalidateAllInboundMeta()
			}
			for _, path := range scopedLinkPaths("alice", id) {
				got := p.links(path, tc.header)
				if tc.want == "" {
					if len(got) != 0 {
						t.Errorf("GET %s = %q, want no link", path, got)
					}
					continue
				}
				if len(got) != 1 {
					t.Fatalf("GET %s = %q, want one link", path, got)
				}
				if u, err := url.Parse(got[0]); err != nil || u.Host != tc.want {
					t.Errorf("GET %s = %q, want the address %s", path, got[0], tc.want)
				}
			}
		})
	}
}

// The info modal shows the flow a client has on this inbound, not its record's default.
func TestScopedClientLinksApplyTheInboundFlow(t *testing.T) {
	p := newLinkPanel(t)
	id := p.addInbound(map[string]any{
		"remark": "vision", "protocol": "vless", "port": 39501, "enable": true,
		"settings":       map[string]any{"clients": []any{}, "decryption": "none"},
		"streamSettings": map[string]any{"network": "tcp", "security": "tls", "tlsSettings": testTLSSettings(t, "vision.example.com")},
	})
	p.addClient(map[string]any{"email": "alice", "id": linkClientUUID}, id)
	if err := database.GetDB().Model(&model.ClientInbound{}).Where("inbound_id = ?", id).
		Update("flow_override", "xtls-rprx-vision").Error; err != nil {
		t.Fatal(err)
	}
	service.InvalidateAllInboundMeta()
	for _, path := range scopedLinkPaths("alice", id) {
		got := p.links(path, directHost)
		if u, err := url.Parse(strings.Join(got, "")); err != nil || len(got) != 1 || u.Query().Get("flow") != "xtls-rprx-vision" {
			t.Errorf("GET %s = %q, want one link with flow=xtls-rprx-vision", path, got)
		}
	}
}

func saveSetting(t *testing.T, key, value string) {
	t.Helper()
	db := database.GetDB()
	if err := db.Where("key = ?", key).Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	dbCreate(t, &model.Setting{Key: key, Value: value})
}

func dbCreate(t *testing.T, row any) {
	t.Helper()
	if err := database.GetDB().Create(row).Error; err != nil {
		t.Fatal(err)
	}
}

func dbUpdate(t *testing.T, table any, id int, column string, value any) {
	t.Helper()
	if err := database.GetDB().Model(table).Where("id = ?", id).Update(column, value).Error; err != nil {
		t.Fatal(err)
	}
}
