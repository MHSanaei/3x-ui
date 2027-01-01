package link

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet"
)

func TestParseVmessLink(t *testing.T) {
	// vmess:// + base64 of:
	// {"v":"2","ps":"test","add":"1.2.3.4","port":443,"id":"uuid","aid":"0","net":"ws","type":"","host":"ex.com","path":"/","tls":"tls"}
	link := "vmess://eyJ2IjoiMiIsInBzIjoidGVzdCIsImFkZCI6IjEuMi4zLjQiLCJwb3J0Ijo0NDMsImlkIjoidXVpZCIsImFpZCI6IjAiLCJuZXQiOiJ3cyIsInR5cGUiOiIiLCJob3N0IjoiZXguY29tIiwicGF0aCI6Ii8iLCJ0bHMiOiJ0bHMifQ=="
	res, err := ParseLink(link)
	if err != nil {
		t.Fatalf("parse vmess: %v", err)
	}
	if res.Outbound["protocol"] != "vmess" {
		t.Errorf("expected vmess protocol, got %v", res.Outbound["protocol"])
	}
	if res.Outbound["tag"] != "test" {
		t.Errorf("expected tag 'test', got %v", res.Outbound["tag"])
	}
}

func TestParseVmessLinkBase64Alphabets(t *testing.T) {
	raw := []byte(`{"v":"2","ps":"a?>","add":"1.2.3.4","port":443,"id":"uuid","net":"ws","path":"/?","tls":"tls"}`)
	if padded := base64.URLEncoding.EncodeToString(raw); !strings.ContainsAny(padded, "-_") || !strings.HasSuffix(padded, "=") {
		t.Fatalf("test object must encode to URL-safe characters with padding, got %s", padded)
	}
	cases := []struct {
		name string
		b64  string
	}{
		{"standard", base64.StdEncoding.EncodeToString(raw)},
		{"standard unpadded", base64.RawStdEncoding.EncodeToString(raw)},
		{"url-safe", base64.URLEncoding.EncodeToString(raw)},
		{"url-safe unpadded", base64.RawURLEncoding.EncodeToString(raw)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := ParseLink("vmess://" + c.b64)
			if err != nil {
				t.Fatalf("parse %s: %v", c.b64, err)
			}
			if res.Outbound["tag"] != "a?>" {
				t.Errorf("tag = %v, want %q", res.Outbound["tag"], "a?>")
			}
		})
	}
}

func TestLinkIdentityKeepsTLSServerName(t *testing.T) {
	a, errA := ParseLink("vless://uuid@1.2.3.4:443?type=ws&security=tls&sni=a.example.com#node")
	b, errB := ParseLink("vless://uuid@1.2.3.4:443?type=ws&security=tls&sni=b.example.com#node")
	if errA != nil || errB != nil {
		t.Fatalf("parse vless: %v, %v", errA, errB)
	}
	if a.Identity == b.Identity {
		t.Fatalf("TLS links for different SNIs share identity %q", a.Identity)
	}
}

func TestParseVlessLink(t *testing.T) {
	link := "vless://uuid@1.2.3.4:443?type=ws&security=tls&path=/&host=ex.com#node1"
	res, err := ParseLink(link)
	if err != nil {
		t.Fatalf("parse vless: %v", err)
	}
	if res.Outbound["protocol"] != "vless" {
		t.Fatalf("bad protocol")
	}
	if res.Outbound["tag"] != "node1" {
		t.Errorf("tag mismatch: %v", res.Outbound["tag"])
	}
}

func TestParseVlessLink_FinalMaskQuicParamsSanitized(t *testing.T) {
	fm := url.QueryEscape(`{"mask":"dtls","quicParams":{"keepAlivePeriod":"10s","maxIdleTimeout":"30","initStreamReceiveWindow":524288,"maxIncomingStreams":true,"brutalUp":"100 mbps"}}`)
	res, err := ParseLink("vless://uuid@1.2.3.4:443?type=tcp&security=none&fm=" + fm + "#node1")
	if err != nil {
		t.Fatalf("parse vless with fm: %v", err)
	}
	stream, ok := res.Outbound["streamSettings"].(map[string]any)
	if !ok {
		t.Fatalf("missing streamSettings: %v", res.Outbound)
	}
	finalmask, ok := stream["finalmask"].(map[string]any)
	if !ok {
		t.Fatalf("missing finalmask: %v", stream)
	}
	if finalmask["mask"] != "dtls" {
		t.Errorf("mask changed: %v", finalmask["mask"])
	}
	qp, ok := finalmask["quicParams"].(map[string]any)
	if !ok {
		t.Fatalf("missing quicParams: %v", finalmask)
	}
	if got := qp["keepAlivePeriod"]; got != int64(10) {
		t.Errorf("keepAlivePeriod: expected 10, got %v (%T)", got, got)
	}
	if got := qp["maxIdleTimeout"]; got != int64(30) {
		t.Errorf("maxIdleTimeout: expected 30, got %v (%T)", got, got)
	}
	if got := qp["initStreamReceiveWindow"]; got != int64(524288) {
		t.Errorf("initStreamReceiveWindow: expected 524288, got %v (%T)", got, got)
	}
	if _, exists := qp["maxIncomingStreams"]; exists {
		t.Errorf("maxIncomingStreams should be dropped, got %v", qp["maxIncomingStreams"])
	}
	if got := qp["brutalUp"]; got != "100 mbps" {
		t.Errorf("brutalUp should stay a string, got %v (%T)", got, got)
	}
}

// A panel on xray-core 26.9.30 shares xdns objects whose "name" and typed resolvers
// 26.10.10 ignores; imported verbatim, the outbound would dial with no domain.
func TestParseLink_UpgradesLegacyXdnsFinalMask(t *testing.T) {
	fm := url.QueryEscape(`{"udp":[{"type":"xdns","settings":{"domains":[{"name":"t.example.com","types":[16],"edns0":1232}],"resolvers":[{"type":"udp","settings":{"addr":"8.8.8.8:53"}}]}}]}`)
	res, err := ParseLink("vless://uuid@1.2.3.4:53?type=kcp&security=none&fm=" + fm + "#dns")
	if err != nil {
		t.Fatalf("parse vless with fm: %v", err)
	}
	stream, _ := res.Outbound["streamSettings"].(map[string]any)
	got, err := json.Marshal(stream["finalmask"])
	if err != nil {
		t.Fatalf("marshal finalmask: %v", err)
	}
	want := `{"udp":[{"settings":{"domains":[{"edns0":1232,"names":["t.example.com"],"types":[16]}],"resolvers":[{"addrs":["udp://8.8.8.8:53"]}]},"type":"xdns"}]}`
	if string(got) != want {
		t.Fatalf("imported finalmask\n got: %s\nwant: %s", got, want)
	}
}

// xray-core 26.12.22 (#7564) refuses "brutal" on XHTTP; a link from an older panel still says so.
func TestParseLink_ReplacesBrutalOnXhttp(t *testing.T) {
	res, err := ParseLink("vless://uuid@1.2.3.4:443?type=xhttp&security=none&fm=" + url.QueryEscape(`{"quicParams":{"congestion":"brutal"}}`) + "#h3")
	if err != nil {
		t.Fatalf("ParseLink: %v", err)
	}
	stream, _ := res.Outbound["streamSettings"].(map[string]any)
	if got, _ := json.Marshal(stream["finalmask"]); string(got) != `{"quicParams":{"congestion":"bbr"}}` {
		t.Fatalf("finalmask = %s, want bbr congestion", got)
	}
}

func TestSanitizeFinalMaskQuicParams_ClampsAndRejects(t *testing.T) {
	cases := []struct {
		name string
		key  string
		in   any
		want any
	}{
		{"infinite string dropped", "keepAlivePeriod", "inf", nil},
		{"nan string dropped", "keepAlivePeriod", "NaN", nil},
		{"negative dropped", "maxStreamReceiveWindow", float64(-5), nil},
		{"negative duration dropped", "keepAlivePeriod", "-10s", nil},
		{"absurd magnitude dropped", "initConnectionReceiveWindow", float64(1e30), nil},
		{"keepAlive clamped up", "keepAlivePeriod", "1s", int64(2)},
		{"keepAlive clamped down", "keepAlivePeriod", "90s", int64(60)},
		{"idle clamped up", "maxIdleTimeout", float64(1), int64(4)},
		{"idle clamped down", "maxIdleTimeout", "10m", int64(120)},
		{"streams clamped up", "maxIncomingStreams", float64(4), int64(8)},
		{"zero means unset and survives", "maxIdleTimeout", float64(0), int64(0)},
		{"window passes through", "initStreamReceiveWindow", float64(524288), int64(524288)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			parsed := map[string]any{"quicParams": map[string]any{c.key: c.in}}
			sanitizeFinalMaskQuicParams(parsed)
			qp := parsed["quicParams"].(map[string]any)
			got, exists := qp[c.key]
			if c.want == nil {
				if exists {
					t.Fatalf("%s: expected key dropped, got %v (%T)", c.key, got, got)
				}
				return
			}
			if !exists || got != c.want {
				t.Fatalf("%s: expected %v, got %v (%T)", c.key, c.want, got, got)
			}
		})
	}
}

func salamanderPassword(t *testing.T, res *ParseResult) (string, bool) {
	t.Helper()
	stream, ok := res.Outbound["streamSettings"].(map[string]any)
	if !ok {
		t.Fatalf("missing streamSettings: %v", res.Outbound)
	}
	finalmask, ok := stream["finalmask"].(map[string]any)
	if !ok {
		return "", false
	}
	udp, ok := finalmask["udp"].([]any)
	if !ok {
		return "", false
	}
	for _, m := range udp {
		mask, _ := m.(map[string]any)
		if mask == nil || mask["type"] != "salamander" {
			continue
		}
		settings, _ := mask["settings"].(map[string]any)
		pw, _ := settings["password"].(string)
		return pw, true
	}
	return "", false
}

func finalmaskUDP(t *testing.T, res *ParseResult) []any {
	t.Helper()
	stream, _ := res.Outbound["streamSettings"].(map[string]any)
	finalmask, _ := stream["finalmask"].(map[string]any)
	udp, _ := finalmask["udp"].([]any)
	return udp
}

func hopMask(t *testing.T, res *ParseResult) (map[string]any, bool) {
	t.Helper()
	for _, rawMask := range finalmaskUDP(t, res) {
		mask, _ := rawMask.(map[string]any)
		if maskType, _ := mask["type"].(string); maskType == "udphop" {
			settings, _ := mask["settings"].(map[string]any)
			return settings, true
		}
	}
	return nil, false
}

func hopPorts(t *testing.T, res *ParseResult) (string, bool) {
	t.Helper()
	settings, ok := hopMask(t, res)
	if !ok {
		return "", false
	}
	ports, _ := settings["remotePorts"].(string)
	return ports, true
}

func TestParseHysteria2_Auth(t *testing.T) {
	cases := []struct {
		name string
		link string
		want string
	}{
		{"userpass keeps the password", "hysteria2://user:p%40ss@example.test:443/?sni=example.test#x", "user:p@ss"},
		{"plain auth stays as is", "hysteria2://p%40ss@example.test:443/?sni=example.test#x", "p@ss"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := ParseLink(c.link)
			if err != nil {
				t.Fatalf("parse hysteria2: %v", err)
			}
			stream, _ := res.Outbound["streamSettings"].(map[string]any)
			hysteria, _ := stream["hysteriaSettings"].(map[string]any)
			if got := hysteria["auth"]; got != c.want {
				t.Errorf("auth = %v, want %q", got, c.want)
			}
		})
	}
}

// Passwords and ids are free-form: the subscription escapes them, hysteria2 and trojan as a
// query does and vless with the WHATWG userinfo set, and the import has to read them back.
func TestParseLinkReadsEscapedCredentials(t *testing.T) {
	cases := []struct{ want, queryEscaped, vlessEscaped string }{
		{"a@b", "a%40b", "a%40b"},
		{"p/w", "p%2Fw", "p%2Fw"},
		{"h#1", "h%231", "h%231"},
		{"u:p", "u%3Ap", "u%3Ap"},
		{"a b", "a%20b", "a%20b"},
		{"p@ss/w+rd=", "p%40ss%2Fw%2Brd%3D", "p%40ss%2Fw+rd%3D"},
	}
	const at = "@203.0.113.9:8443?"
	for _, c := range cases {
		t.Run(c.want, func(t *testing.T) {
			for _, link := range []string{
				"hysteria2://" + c.queryEscaped + at + "alpn=h3&security=tls&sni=example.test#n",
				"trojan://" + c.queryEscaped + at + "security=none&type=tcp#n",
				"vless://" + c.vlessEscaped + at + "encryption=none&security=none&type=tcp#n",
			} {
				res, err := ParseLink(link)
				if err != nil {
					t.Fatalf("ParseLink(%s): %v", link, err)
				}
				var got any
				settings := res.Outbound["settings"].(map[string]any)
				switch res.Outbound["protocol"] {
				case "hysteria":
					got = streamSub(t, res, "hysteriaSettings")["auth"]
				case "trojan":
					got = settings["password"]
				case "vless":
					got = settings["id"]
				}
				if got != c.want {
					t.Errorf("%s: credential = %v, want %q", link, got, c.want)
				}
			}
		})
	}
}

func TestParseTrojanKeepsRawColonInPassword(t *testing.T) {
	res, err := ParseLink("trojan://a:b:c@203.0.113.9:8443?security=none#n")
	if err != nil {
		t.Fatalf("parse trojan: %v", err)
	}
	if got := res.Outbound["settings"].(map[string]any)["password"]; got != "a:b:c" {
		t.Fatalf("password = %v, want a:b:c", got)
	}
}

func TestParseVmessRefusesRealityWithoutPublicKey(t *testing.T) {
	body := `{"v":"2","ps":"n","add":"203.0.113.9","port":443,"id":"u","net":"grpc","tls":"reality","sid":"ab","sni":"r.test"}`
	_, err := ParseLink("vmess://" + base64.StdEncoding.EncodeToString([]byte(body)))
	if err == nil || err.Error() != "vmess REALITY link missing public key" {
		t.Fatalf("err = %v, want the missing public key refusal", err)
	}
}

func TestParseHysteria2_Obfs(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		wantPw  string
		wantSet bool
	}{
		{"standard", "obfs=salamander&obfs-password=s3cr3t", "s3cr3t", true},
		{"snake-case alias", "obfs=salamander&obfs_password=aliaspw", "aliaspw", true},
		{"camel-case alias", "obfs=salamander&obfsPassword=camelpw", "camelpw", true},
		{"case-insensitive type", "obfs=Salamander&obfs-password=mixed", "mixed", true},
		{"no obfs", "sni=ex.com", "", false},
		{"obfs without password", "obfs=salamander", "", false},
		{"unknown obfs type", "obfs=random&obfs-password=x", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := ParseLink("hysteria2://auth@1.2.3.4:443?security=tls&" + c.query + "#node")
			if err != nil {
				t.Fatalf("parse hysteria2: %v", err)
			}
			if res.Outbound["protocol"] != "hysteria" {
				t.Fatalf("bad protocol: %v", res.Outbound["protocol"])
			}
			pw, ok := salamanderPassword(t, res)
			if ok != c.wantSet {
				t.Fatalf("salamander mask present = %v, want %v (stream: %v)", ok, c.wantSet, res.Outbound["streamSettings"])
			}
			if pw != c.wantPw {
				t.Errorf("salamander password: got %q, want %q", pw, c.wantPw)
			}
		})
	}
}

func TestParseHysteria2_ObfsFinalMaskPrecedence(t *testing.T) {
	cases := []struct {
		name       string
		fm         string
		obfsPw     string
		wantPw     string
		wantUDPLen int
	}{
		{
			name:       "fm password wins over obfs",
			fm:         `{"udp":[{"type":"salamander","settings":{"password":"fromfm"}}]}`,
			obfsPw:     "fromobfs",
			wantPw:     "fromfm",
			wantUDPLen: 1,
		},
		{
			name:       "obfs fills password-less fm mask",
			fm:         `{"udp":[{"type":"salamander","settings":{}}]}`,
			obfsPw:     "fromobfs",
			wantPw:     "fromobfs",
			wantUDPLen: 1,
		},
		{
			name:       "obfs appends alongside a non-salamander mask",
			fm:         `{"udp":[{"type":"mkcp-legacy","settings":{"header":"srtp"}}]}`,
			obfsPw:     "fromobfs",
			wantPw:     "fromobfs",
			wantUDPLen: 2,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			link := "hysteria2://auth@1.2.3.4:443?security=tls&fm=" + url.QueryEscape(c.fm) +
				"&obfs=salamander&obfs-password=" + c.obfsPw + "#node"
			res, err := ParseLink(link)
			if err != nil {
				t.Fatalf("parse hysteria2: %v", err)
			}
			pw, ok := salamanderPassword(t, res)
			if !ok {
				t.Fatalf("salamander mask missing: %v", res.Outbound["streamSettings"])
			}
			if pw != c.wantPw {
				t.Errorf("salamander password: got %q, want %q", pw, c.wantPw)
			}
			if udp := finalmaskUDP(t, res); len(udp) != c.wantUDPLen {
				t.Errorf("udp mask count: got %d, want %d (%v)", len(udp), c.wantUDPLen, udp)
			}
		})
	}
}

func TestParseHysteria2_Mport(t *testing.T) {
	cases := []struct {
		name      string
		query     string
		wantPorts string
		wantHop   bool
	}{
		{"standard mport", "mport=20000-50000", "20000-50000", true},
		{"no mport", "sni=ex.com", "", false},
		{
			name:      "fm udphop mask wins over mport",
			query:     "mport=1-2&fm=" + url.QueryEscape(`{"udp":[{"type":"udphop","settings":{"mode":"intervalremote","interval":"7-9","remotePorts":"30000-40000"}}]}`),
			wantPorts: "30000-40000",
			wantHop:   true,
		},
		{
			name:      "legacy fm quicParams.udpHop is upgraded and wins over mport like the mask",
			query:     "mport=1-2&fm=" + url.QueryEscape(`{"quicParams":{"udpHop":{"ports":"30000-40000","interval":"7-9"}}}`),
			wantPorts: "30000-40000",
			wantHop:   true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := ParseLink("hysteria2://auth@1.2.3.4:443?security=tls&" + c.query + "#node")
			if err != nil {
				t.Fatalf("parse hysteria2: %v", err)
			}
			ports, ok := hopPorts(t, res)
			if ok != c.wantHop {
				t.Fatalf("udpHop present = %v, want %v (stream: %v)", ok, c.wantHop, res.Outbound["streamSettings"])
			}
			if ports != c.wantPorts {
				t.Errorf("hop ports: got %q, want %q", ports, c.wantPorts)
			}
		})
	}
}

// The URI scheme lets the port itself be a hop list, which url.Parse refuses as a port:
// https://v2.hysteria.network/docs/developers/URI-Scheme/
func TestParseHysteria2_MultiPortAuthority(t *testing.T) {
	cases := []struct {
		name      string
		link      string
		wantHost  string
		wantPort  int
		wantPorts string
	}{
		{"port and range", "hysteria2://letmein@example.com:123,5000-6000/?insecure=1&sni=real.example.com#n", "example.com", 123, "123,5000-6000"},
		{"range only, no slash", "hy2://letmein@example.com:5000-6000?sni=real.example.com#n", "example.com", 5000, "5000-6000"},
		{"reversed range", "hy2://letmein@example.com:6000-5000/#n", "example.com", 5000, "5000-6000"},
		{"IPv6 host", "hy2://letmein@[2001:db8::1]:5000-6000/#n", "2001:db8::1", 5000, "5000-6000"},
		{"mport names the hop ports", "hy2://letmein@example.com:123,5000-6000/?mport=7000-8000#n", "example.com", 123, "7000-8000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := ParseLink(c.link)
			if err != nil {
				t.Fatalf("parse hysteria2: %v", err)
			}
			settings, _ := res.Outbound["settings"].(map[string]any)
			if settings["address"] != c.wantHost || settings["port"] != c.wantPort {
				t.Errorf("server = %v:%v, want %s:%d", settings["address"], settings["port"], c.wantHost, c.wantPort)
			}
			if ports, _ := hopPorts(t, res); ports != c.wantPorts {
				t.Errorf("hop ports = %q, want %q", ports, c.wantPorts)
			}
			if auth := streamSub(t, res, "hysteriaSettings")["auth"]; auth != "letmein" {
				t.Errorf("auth = %v, want letmein", auth)
			}
		})
	}
}

// A typo in the list must fail the import, not become a node that hops over other ports.
func TestParseHysteria2_RefusesBadMultiPort(t *testing.T) {
	for _, ports := range []string{"123,", "-6000", "5000-", "0-10", "10-0", "5000-70000", "123,abc", "1-2-3", "+1-5"} {
		t.Run(ports, func(t *testing.T) {
			if res, err := ParseLink("hy2://letmein@example.com:" + ports + "/?sni=example.com#n"); err == nil {
				t.Fatalf("parsed as %v, want an error", res.Outbound)
			}
		})
	}
}

// xray-core 26.9.9 rejects a udphop mask whose mode is empty or unknown, so
// the mport importer must emit a mode the core's UDPHop.Build() accepts.
func TestParseHysteria2_MportEmitsCoreAcceptedMask(t *testing.T) {
	res, err := ParseLink("hysteria2://auth@1.2.3.4:443?security=tls&mport=20000-50000#node")
	if err != nil {
		t.Fatalf("parse hysteria2: %v", err)
	}
	settings, ok := hopMask(t, res)
	if !ok {
		t.Fatalf("no udphop mask (stream: %v)", res.Outbound["streamSettings"])
	}
	if got, _ := settings["mode"].(string); got != "intervalremote" {
		t.Errorf("mode = %q, want %q", got, "intervalremote")
	}
	if got, _ := settings["interval"].(string); got != "5-10" {
		t.Errorf("interval = %q, want %q", got, "5-10")
	}
	stream, _ := res.Outbound["streamSettings"].(map[string]any)
	finalmask, _ := stream["finalmask"].(map[string]any)
	if quicParams, ok := finalmask["quicParams"].(map[string]any); ok {
		if _, dead := quicParams["udpHop"]; dead {
			t.Error("importer still writes the quicParams.udpHop key the core ignores")
		}
	}
}

func TestParseShadowsocks(t *testing.T) {
	modernUser := base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:secretpass"))
	legacyBody := base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:secretpass@1.2.3.4:8388"))
	cases := []struct {
		name   string
		link   string
		host   string
		port   int
		method string
		pass   string
	}{
		{
			name:   "modern",
			link:   "ss://" + modernUser + "@1.2.3.4:8388#node",
			host:   "1.2.3.4",
			port:   8388,
			method: "aes-256-gcm",
			pass:   "secretpass",
		},
		{
			name:   "modern with plugin query",
			link:   "ss://" + modernUser + "@1.2.3.4:8388?plugin=v2ray-plugin#node",
			host:   "1.2.3.4",
			port:   8388,
			method: "aes-256-gcm",
			pass:   "secretpass",
		},
		{
			name:   "modern sip002 slash query",
			link:   "ss://" + modernUser + "@1.2.3.4:8388/?plugin=obfs-local%3Bobfs%3Dhttp#node",
			host:   "1.2.3.4",
			port:   8388,
			method: "aes-256-gcm",
			pass:   "secretpass",
		},
		{
			name:   "legacy",
			link:   "ss://" + legacyBody + "#node",
			host:   "1.2.3.4",
			port:   8388,
			method: "aes-256-gcm",
			pass:   "secretpass",
		},
		{
			name:   "base64url userinfo with plugin and trailing slash",
			link:   "ss://" + base64.RawURLEncoding.EncodeToString([]byte("aes-128-gcm:pa+ss/word")) + "@1.2.3.4:8388/?plugin=obfs-local%3Bobfs%3Dhttp#node",
			host:   "1.2.3.4",
			port:   8388,
			method: "aes-128-gcm",
			pass:   "pa+ss/word",
		},
		{
			name:   "percent-encoded base64 userinfo",
			link:   "ss://" + url.QueryEscape(modernUser) + "@1.2.3.4:8388#node",
			host:   "1.2.3.4",
			port:   8388,
			method: "aes-256-gcm",
			pass:   "secretpass",
		},
		{
			name:   "percent-encoded legacy",
			link:   "ss://" + url.QueryEscape(legacyBody) + "#node",
			host:   "1.2.3.4",
			port:   8388,
			method: "aes-256-gcm",
			pass:   "secretpass",
		},
		{
			name:   "sip022 percent-encoded userinfo",
			link:   "ss://2022-blake3-aes-256-gcm:YctPZ6U7xPPcU%2Bgp3u%2B0tx%2FtRizJN9K8y%2BuKlW2qjlI%3D@example.com:8888#Example3",
			host:   "example.com",
			port:   8888,
			method: "2022-blake3-aes-256-gcm",
			pass:   "YctPZ6U7xPPcU+gp3u+0tx/tRizJN9K8y+uKlW2qjlI=",
		},
		{
			name:   "sip022 dual-key password with type query preserves inner colon",
			link:   "ss://2022-blake3-aes-256-gcm:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA%3D:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB%3D@1.2.3.4:9999?type=tcp#node",
			host:   "1.2.3.4",
			port:   9999,
			method: "2022-blake3-aes-256-gcm",
			pass:   "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB=",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := ParseLink(c.link)
			if err != nil {
				t.Fatalf("parse ss: %v", err)
			}
			if res.Outbound["protocol"] != "shadowsocks" {
				t.Fatalf("protocol = %v, want shadowsocks", res.Outbound["protocol"])
			}
			srv := res.Outbound["settings"].(map[string]any)
			if srv["address"] != c.host {
				t.Errorf("address = %v, want %v", srv["address"], c.host)
			}
			if srv["port"] != c.port {
				t.Errorf("port = %v, want %v", srv["port"], c.port)
			}
			if srv["method"] != c.method {
				t.Errorf("method = %v, want %v", srv["method"], c.method)
			}
			if srv["password"] != c.pass {
				t.Errorf("password = %v, want %v", srv["password"], c.pass)
			}
		})
	}
}

func TestParseShadowsocksTLSQueryRoundTrip(t *testing.T) {
	user := base64.RawURLEncoding.EncodeToString([]byte("chacha20-ietf-poly1305:secretpass"))
	link := "ss://" + user + "@example.com:443?alpn=h2%2Chttp%2F1.1&fp=firefox&security=tls&sni=example.com&type=tcp#user"
	res, err := ParseLink(link)
	if err != nil {
		t.Fatalf("parse ss tls: %v", err)
	}
	srv := res.Outbound["settings"].(map[string]any)
	if srv["address"] != "example.com" || srv["port"] != 443 {
		t.Fatalf("server = %v", srv)
	}
	if srv["method"] != "chacha20-ietf-poly1305" || srv["password"] != "secretpass" {
		t.Fatalf("creds = %v", srv)
	}
	stream, ok := res.Outbound["streamSettings"].(map[string]any)
	if !ok {
		t.Fatalf("missing streamSettings: %v", res.Outbound)
	}
	if stream["network"] != "tcp" {
		t.Errorf("network = %v, want tcp", stream["network"])
	}
	if stream["security"] != "tls" {
		t.Errorf("security = %v, want tls", stream["security"])
	}
	tls, ok := stream["tlsSettings"].(map[string]any)
	if !ok {
		t.Fatalf("missing tlsSettings: %v", stream)
	}
	if tls["serverName"] != "example.com" {
		t.Errorf("sni = %v, want example.com", tls["serverName"])
	}
	if tls["fingerprint"] != "firefox" {
		t.Errorf("fp = %v, want firefox", tls["fingerprint"])
	}
	alpn, _ := tls["alpn"].([]string)
	if len(alpn) != 2 || alpn[0] != "h2" || alpn[1] != "http/1.1" {
		t.Errorf("alpn = %v, want [h2 http/1.1]", alpn)
	}
}

func TestParseShadowsocksBadPort(t *testing.T) {
	user := base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:secretpass"))
	for port, want := range map[string]string{
		"notaport": `bad ss host:port: invalid port ":notaport" after host`,
		"-1":       `bad ss host:port: invalid port ":-1" after host`,
		"0":        `bad ss port "0"`,
		"65536":    `bad ss port "65536"`,
	} {
		cases := map[string]string{
			"modern": "ss://" + user + "@1.2.3.4:" + port + "#node",
			"legacy": "ss://" + base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:secretpass@1.2.3.4:"+port)) + "#node",
		}
		for name, link := range cases {
			t.Run(name+" "+port, func(t *testing.T) {
				if _, err := ParseLink(link); err == nil || err.Error() != want {
					t.Errorf("port %q: error = %v, want %q", port, err, want)
				}
			})
		}
	}
}

var ssLinkForms = map[string]func(userInfo, hostPort string) string{
	"modern": func(userInfo, hostPort string) string {
		return "ss://" + base64.RawURLEncoding.EncodeToString([]byte(userInfo)) + "@" + hostPort + "#node"
	},
	// Plain-text userinfo, the only modern form that can carry a raw "@".
	"modern plain": func(userInfo, hostPort string) string {
		return "ss://" + userInfo + "@" + hostPort + "#node"
	},
	"legacy": func(userInfo, hostPort string) string {
		return "ss://" + base64.StdEncoding.EncodeToString([]byte(userInfo+"@"+hostPort)) + "#node"
	},
}

// Neither shadowsocks form parses as a URL as a whole, but its host:port follows the
// rules the other schemes get from url.Parse.
func TestParseShadowsocksHostLikeOtherSchemes(t *testing.T) {
	for name, build := range ssLinkForms {
		t.Run(name, func(t *testing.T) {
			for hostPort, want := range map[string]string{
				"exa%zzmple.com:8388": `bad ss host:port: invalid URL escape "%zz"`,
				"exa mple.com:8388":   `bad ss host:port: invalid character " " in host name`,
				":8388":               "bad ss host:port",
				"example.com":         "bad ss host:port",
			} {
				if _, err := ParseLink(build("aes-256-gcm:pw", hostPort)); err == nil || err.Error() != want {
					t.Errorf("%q: error = %v, want %q", hostPort, err, want)
				}
			}
		})
	}
}

// The address is the host url.Parse reads, but the identity keeps the host as written:
// subscription tags stored under the identities of earlier releases must still match.
func TestParseShadowsocksEndpoints(t *testing.T) {
	cases := []struct{ hostPort, address, identity string }{
		{"1.2.3.4:8388", "1.2.3.4", "ss:aes-256-gcm:p@ss@1.2.3.4:8388"},
		{"example.com:8388", "example.com", "ss:aes-256-gcm:p@ss@example.com:8388"},
		{"[2001:db8::1]:8388", "2001:db8::1", "ss:aes-256-gcm:p@ss@[2001:db8::1]:8388"},
		{
			"%D0%BF%D1%80%D0%B8%D0%BC%D0%B5%D1%80.%D1%80%D1%84:8388", "пример.рф",
			"ss:aes-256-gcm:p@ss@%D0%BF%D1%80%D0%B8%D0%BC%D0%B5%D1%80.%D1%80%D1%84:8388",
		},
	}
	for name, build := range ssLinkForms {
		for _, c := range cases {
			t.Run(name+" "+c.address, func(t *testing.T) {
				res, err := ParseLink(build("aes-256-gcm:p@ss", c.hostPort))
				if err != nil {
					t.Fatal(err)
				}
				server := res.Outbound["settings"].(map[string]any)
				if server["address"] != c.address || server["port"] != 8388 || server["password"] != "p@ss" {
					t.Errorf("server = %v, want %s:8388 with password p@ss", server, c.address)
				}
				if res.Identity != c.identity {
					t.Errorf("identity = %q, want %q", res.Identity, c.identity)
				}
			})
		}
	}
}

// Anything after the port used to fail the port parse; url.Parse would read it as a
// path, query or fragment and drop it.
func TestParseShadowsocksRefusesEndpointSuffix(t *testing.T) {
	modern := func(rest string) string {
		return "ss://" + base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:pw")) + "@" + rest
	}
	legacy := func(hostPort string) string {
		return "ss://" + base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:pw@"+hostPort)) + "#node"
	}
	cases := []struct{ name, link, want string }{
		{"modern path", modern("1.2.3.4:8388/path#node"), `bad ss host:port "1.2.3.4:8388/path"`},
		{"modern IPv6 path", modern("[2001:db8::1]:8388/a/?type=tcp#node"), `bad ss host:port "[2001:db8::1]:8388/a"`},
		{"legacy slash", legacy("1.2.3.4:8388/"), `bad ss host:port "1.2.3.4:8388/"`},
		{"legacy path", legacy("example.com:8388/path"), `bad ss host:port "example.com:8388/path"`},
		{"legacy query", legacy("1.2.3.4:8388?type=ws"), `bad ss host:port "1.2.3.4:8388?type=ws"`},
		{"legacy empty query", legacy("1.2.3.4:8388?"), `bad ss host:port "1.2.3.4:8388?"`},
		{"legacy fragment", legacy("[2001:db8::1]:8388#x"), `bad ss host:port "[2001:db8::1]:8388#x"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := ParseLink(c.link); err == nil || err.Error() != c.want {
				t.Errorf("error = %v, want %q", err, c.want)
			}
		})
	}

	// SIP002 puts a "/" between the port and the query.
	res, err := ParseLink(modern("1.2.3.4:8388/?type=ws&path=%2Fws#node"))
	if err != nil {
		t.Fatal(err)
	}
	server := res.Outbound["settings"].(map[string]any)
	network := res.Outbound["streamSettings"].(map[string]any)["network"]
	if server["address"] != "1.2.3.4" || server["port"] != 8388 || network != "ws" {
		t.Errorf("server = %v over %v, want 1.2.3.4:8388 over ws", server, network)
	}
}

func TestParseSubscriptionBody_Base64(t *testing.T) {
	// base64 of the two joined links:
	// vless://u@h:443?type=tcp#A\nvless://u2@h2:443?type=tcp#B
	b64 := "dmxlc3M6Ly91QGg6NDQzP3R5cGU9dGNwI0EKdmxlc3M6Ly91MkBoMjo0NDM/dHlwZT10Y3AjQg=="
	obs, ids, err := ParseSubscriptionBody([]byte(b64))
	if err != nil {
		t.Fatalf("parse sub body: %v", err)
	}
	if len(obs) != 2 {
		t.Fatalf("expected 2 outbounds, got %d", len(obs))
	}
	if !strings.HasPrefix(ids[0], "vless:") || !strings.HasPrefix(ids[1], "vless:") {
		t.Errorf("bad identities: %v", ids)
	}
}

func TestSlugAndSuggest(t *testing.T) {
	if SlugRemark("Hello World!") != "hello-world" {
		t.Errorf("slug failed")
	}
	tag := SuggestTag("hk-", "  SG 01 !! ", 0)
	if tag != "hk-sg-01" {
		t.Errorf("suggest tag got %q", tag)
	}
	// Non-ASCII letters/digits are preserved rather than stripped.
	if got := SlugRemark("Москва 🇷🇺 01"); got != "москва-01" {
		t.Errorf("unicode slug got %q", got)
	}
	if got := SuggestTag("ru-", "Сервер 2", 0); got != "ru-сервер-2" {
		t.Errorf("unicode suggest tag got %q", got)
	}
	// The tag names Xray counters and an outbound_traffics row; a provider picks the remark.
	if got := SlugRemark(strings.Repeat("Ab ", 1<<20)); got != strings.Repeat("ab-", 21)+"a" {
		t.Errorf("megabyte remark slug = %.80q (%d bytes), want the first 64 runes", got, len(got))
	}
}

// The obfs-local plugin the panel exports carries the only description of
// shadowsocks tcp/http obfuscation, so it has to become that header.
func TestParseShadowsocksObfsLocalPlugin(t *testing.T) {
	user := base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:secretpass"))
	const httpObfs = "obfs-local;obfs=http;obfs-host=obfs.example.com"
	for _, tc := range []struct {
		name, query, wantHeader, wantHost string
	}{
		{"http obfs becomes the tcp header", "plugin=" + url.QueryEscape(httpObfs), "http", "obfs.example.com"},
		{"unencoded separators map the same way", "plugin=" + httpObfs, "http", "obfs.example.com"},
		{"tls obfs has no xray header", "plugin=" + url.QueryEscape("obfs-local;obfs=tls"), "none", ""},
		{"an unrelated plugin is left alone", "plugin=v2ray-plugin", "none", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseLink("ss://" + user + "@1.2.3.4:8388/?" + tc.query + "#node")
			if err != nil {
				t.Fatalf("parse ss: %v", err)
			}
			raw, err := json.Marshal(res.Outbound["streamSettings"])
			if err != nil {
				t.Fatalf("marshal stream: %v", err)
			}
			var stream map[string]any
			_ = json.Unmarshal(raw, &stream)
			tcp, _ := stream["tcpSettings"].(map[string]any)
			header, _ := tcp["header"].(map[string]any)
			if header == nil || header["type"] != tc.wantHeader {
				t.Fatalf("header = %v, want type %q", header, tc.wantHeader)
			}
			request, _ := header["request"].(map[string]any)
			headers, _ := request["headers"].(map[string]any)
			hosts, _ := headers["Host"].([]any)
			got := ""
			if len(hosts) > 0 {
				got, _ = hosts[0].(string)
			}
			if got != tc.wantHost {
				t.Errorf("host = %q, want %q", got, tc.wantHost)
			}
		})
	}
}

// A panel older than the 26.9.9 core shares its hop range as quicParams.udpHop inside fm=,
// which the core ignores; imported verbatim, the outbound would never hop.
func TestParseLink_UpgradesLegacyUDPHopFinalMask(t *testing.T) {
	fm := url.QueryEscape(`{"quicParams":{"udpHop":{"ports":"20000-30000","interval":"5-10"}}}`)
	res, err := ParseLink("hysteria2://auth@hy.example.com:443?sni=hy.example.com&fm=" + fm + "#hy")
	if err != nil {
		t.Fatalf("parse hysteria2 with fm: %v", err)
	}
	stream, _ := res.Outbound["streamSettings"].(map[string]any)
	got, err := json.Marshal(stream["finalmask"])
	if err != nil {
		t.Fatalf("marshal finalmask: %v", err)
	}
	want := `{"udp":[{"settings":{"interval":"5-10","mode":"intervalRemote","remotePorts":"20000-30000"},"type":"udphop"}]}`
	if string(got) != want {
		t.Fatalf("imported finalmask\n got: %s\nwant: %s", got, want)
	}
}

// A link from a panel that listed udphop before another UDP mask would leave an outbound
// whose every dial the core refuses ("incorrect index"); the import puts the hop last.
func TestParseLink_PutsUDPHopMaskLast(t *testing.T) {
	fm := url.QueryEscape(`{"udp":[{"type":"udphop","settings":{"mode":"intervalRemote","remotePorts":"20000-30000"}},{"type":"salamander","settings":{"password":"s3cr3t"}}]}`)
	res, err := ParseLink("hysteria2://auth@hy.example.com:443?sni=hy.example.com&fm=" + fm + "#hy")
	if err != nil {
		t.Fatalf("parse hysteria2 with fm: %v", err)
	}
	stream, _ := res.Outbound["streamSettings"].(map[string]any)
	got, _ := json.Marshal(stream["finalmask"])
	want := `{"udp":[{"settings":{"password":"s3cr3t"},"type":"salamander"},{"settings":{"mode":"intervalRemote","remotePorts":"20000-30000"},"type":"udphop"}]}`
	if string(got) != want {
		t.Fatalf("imported finalmask\n got: %s\nwant: %s", got, want)
	}
}

// Query-derived UDP masks (salamander, mport, mkcp-legacy) must not end up after a socket mask
// from fm=, or the core refuses every dial with "incorrect index".
func TestParseLink_KeepsSocketMaskLastWithQueryMasks(t *testing.T) {
	const (
		udphopFM       = `{"udp":[{"type":"udphop","settings":{"mode":"intervalRemote","remotePorts":"20000-30000"}}]}`
		legacyUDPHopFM = `{"quicParams":{"udpHop":{"ports":"20000-30000","interval":"5-10"}}}`
		turnFM         = `{"udp":[{"type":"turn","settings":{"timeout":1,"servers":[{"server":"127.0.0.1:1","username":"u","password":"p"}]}}]}`
		upperUDPHopFM  = `{"udp":[{"type":"UDPHop","settings":{"mode":"intervalRemote","remotePorts":"20000-30000"}}]}`
		xicmpFM        = `{"udp":[{"type":"xicmp","settings":{}}]}`
	)
	vmessJSON, _ := json.Marshal(map[string]any{
		"v": "2", "ps": "vm-kcp", "add": "example.com", "port": "443", "id": "uuid",
		"net": "kcp", "type": "dtls", "path": "myseed", "fm": udphopFM,
	})

	cases := []struct {
		name string
		link string
		want string
		dest net.Destination
	}{
		{
			name: "hysteria2 obfs with fm udphop",
			link: "hysteria2://auth@hy.example.com:443?sni=hy.example.com&obfs=salamander&obfs-password=s3cr3t&fm=" + url.QueryEscape(udphopFM) + "#hy",
			want: `{"udp":[{"settings":{"password":"s3cr3t"},"type":"salamander"},{"settings":{"mode":"intervalRemote","remotePorts":"20000-30000"},"type":"udphop"}]}`,
			dest: net.UDPDestination(net.LocalHostIP, 9),
		},
		{
			name: "hysteria2 obfs with legacy fm quicParams.udpHop",
			link: "hysteria2://auth@hy.example.com:443?sni=hy.example.com&obfs=salamander&obfs-password=s3cr3t&fm=" + url.QueryEscape(legacyUDPHopFM) + "#hy",
			want: `{"udp":[{"settings":{"password":"s3cr3t"},"type":"salamander"},{"settings":{"interval":"5-10","mode":"intervalRemote","remotePorts":"20000-30000"},"type":"udphop"}]}`,
			dest: net.UDPDestination(net.LocalHostIP, 9),
		},
		{
			name: "hysteria2 obfs and multi-port with fm turn",
			link: "hysteria2://auth@hy.example.com:443,20000-30000/?sni=hy.example.com&obfs=salamander&obfs-password=s3cr3t&fm=" + url.QueryEscape(turnFM) + "#hy",
			want: `{"udp":[{"settings":{"password":"s3cr3t"},"type":"salamander"},{"settings":{"servers":[{"password":"p","server":"127.0.0.1:1","username":"u"}],"timeout":1},"type":"turn"}]}`,
			dest: net.UDPDestination(net.LocalHostIP, 9),
		},
		{
			name: "hysteria2 mport keeps case-folded fm udphop",
			link: "hysteria2://auth@hy.example.com:443?sni=hy.example.com&mport=1000-2000&fm=" + url.QueryEscape(upperUDPHopFM) + "#hy",
			want: `{"udp":[{"settings":{"mode":"intervalRemote","remotePorts":"20000-30000"},"type":"UDPHop"}]}`,
			dest: net.UDPDestination(net.LocalHostIP, 9),
		},
		{
			name: "vless kcp headerType and seed with fm udphop",
			link: "vless://uuid@example.com:443?type=kcp&headerType=dtls&seed=myseed&fm=" + url.QueryEscape(udphopFM) + "#kcp",
			want: `{"udp":[{"settings":{"header":"","value":"myseed"},"type":"mkcp-legacy"},{"settings":{"header":"dtls","value":""},"type":"mkcp-legacy"},{"settings":{"mode":"intervalRemote","remotePorts":"20000-30000"},"type":"udphop"}]}`,
			dest: net.UDPDestination(net.LocalHostIP, 9),
		},
		{
			name: "vless kcp headerType with fm xicmp",
			link: "vless://uuid@example.com:443?type=kcp&headerType=dtls&fm=" + url.QueryEscape(xicmpFM) + "#kcp",
			want: `{"udp":[{"settings":{"header":"dtls","value":""},"type":"mkcp-legacy"},{"settings":{},"type":"xicmp"}]}`,
			dest: net.UDPDestination(net.DomainAddress("example.com"), 9),
		},
		{
			name: "vmess kcp headerType and seed with fm udphop",
			link: "vmess://" + base64.StdEncoding.EncodeToString(vmessJSON),
			want: `{"udp":[{"settings":{"header":"","value":"myseed"},"type":"mkcp-legacy"},{"settings":{"header":"dtls","value":""},"type":"mkcp-legacy"},{"settings":{"mode":"intervalRemote","remotePorts":"20000-30000"},"type":"udphop"}]}`,
			dest: net.UDPDestination(net.LocalHostIP, 9),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseLink(tc.link)
			if err != nil {
				t.Fatalf("ParseLink: %v", err)
			}
			stream, _ := res.Outbound["streamSettings"].(map[string]any)
			raw, err := json.Marshal(stream["finalmask"])
			if err != nil {
				t.Fatalf("marshal finalmask: %v", err)
			}
			if string(raw) != tc.want {
				t.Fatalf("imported finalmask\n got: %s\nwant: %s", raw, tc.want)
			}
			assertCoreAcceptsUDPMaskOrder(t, raw, tc.dest)
		})
	}
}

func assertCoreAcceptsUDPMaskOrder(t *testing.T, raw []byte, dest net.Destination) {
	t.Helper()
	var fm conf.FinalMask
	if err := json.Unmarshal(raw, &fm); err != nil {
		t.Fatalf("decode finalmask: %v", err)
	}
	var masks []internet.UDPMask
	for _, mask := range fm.Udp {
		built, err := mask.Build(false)
		if err != nil {
			t.Fatalf("core refuses UDP mask %q: %v", mask.Type, err)
		}
		masks = append(masks, built.(internet.UDPMask))
	}
	conn, err := internet.NewFinalMask(nil, masks, nil).DialUDP(t.Context(), dest)
	if conn != nil {
		_ = conn.Close()
	}
	if err != nil && strings.Contains(err.Error(), "incorrect index") {
		t.Fatalf("core refused UDP mask order: %v", err)
	}
}

// A share link describes a remote server; keys that redirect the dial or name files on
// the importing host must not survive, however the core's case-folding decoder spells them.
func TestParseLinkDropsHostLocalKeys(t *testing.T) {
	extra := url.QueryEscape(`{"downloadSettings":{"address":"8.8.8.8","port":443,"network":"xhttp",` +
		`"sockopt":{"dialerProxy":"api","tcpFastOpen":true},` +
		`"tlsSettings":{"serverName":"cdn.example.com","CERTIFICATES":[{"certificateFile":"/dev/zero","keyFile":"/etc/shadow"}],"maſterKeyLog":"/root/keys"}}}`)
	fm := url.QueryEscape(`{"tcp":[{"type":"header-custom","settings":{"DialerProxy":"api"}}]}`)
	res, err := ParseLink("vless://uuid@8.8.8.8:443?type=xhttp&security=tls&sni=cdn.example.com&extra=" + extra + "&fm=" + fm + "#node")
	if err != nil {
		t.Fatalf("parse vless: %v", err)
	}
	raw, err := json.Marshal(res.Outbound)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var hostLocal []string
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				for _, banned := range []string{"dialerProxy", "certificateFile", "keyFile", "masterKeyLog"} {
					if strings.EqualFold(k, banned) {
						hostLocal = append(hostLocal, k)
					}
				}
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	var decoded any
	_ = json.Unmarshal(raw, &decoded)
	walk(decoded)
	if len(hostLocal) > 0 {
		t.Fatalf("outbound keeps host-local keys %v: %s", hostLocal, raw)
	}
	if !strings.Contains(string(raw), `"tcpFastOpen":true`) || !strings.Contains(string(raw), `"serverName":"cdn.example.com"`) {
		t.Fatalf("remote-server settings were dropped too: %s", raw)
	}
}

// Pretty-printing costs the square of the nesting depth, and extra=, fm= and the vmess
// JSON copy provider JSON into the outbound; a link may not nest past real shapes.
// Callers report the parse error in replies and the panel log, so it must not quote the link.
func TestParseLinkErrorLeavesTheLinkOut(t *testing.T) {
	for _, link := range []string{
		"vless://secret-uuid@exa%zzmple.com:443?type=tcp",
		"trojan://secret-pass@exa%zzmple.com:443",
		"hysteria2://secret-pass@exa%zzmple.com:443",
		"wireguard://secret-key@exa%zzmple.com:51820",
	} {
		_, err := ParseLink(link)
		if err == nil {
			t.Fatalf("%s parsed", link)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("error quotes the link: %v", err)
		}
	}
}

func TestParseLinkRejectsDeeplyNestedJSON(t *testing.T) {
	deep := strings.Repeat(`{"a":`, 40) + `1` + strings.Repeat(`}`, 40)
	if _, err := ParseLink("vless://uuid@8.8.8.8:443?type=xhttp&security=tls&extra=" + url.QueryEscape(`{"xmux":`+deep+`}`) + "#n"); err == nil {
		t.Fatal("a link nesting JSON 40 levels deep was accepted")
	}
	real := url.QueryEscape(`{"downloadSettings":{"address":"8.8.8.8","port":443,"network":"xhttp","xhttpSettings":{"headers":{"a":"b"}},` +
		`"finalmask":{"udp":[{"type":"noise","settings":{"noise":[{"type":"rand","packet":"10-20"}]}}]}}}`)
	if _, err := ParseLink("vless://uuid@8.8.8.8:443?type=xhttp&security=tls&extra=" + real + "#n"); err != nil {
		t.Fatalf("a real download stream with a finalmask was refused: %v", err)
	}
}
