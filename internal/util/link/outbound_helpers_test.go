package link

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"reflect"
	"slices"
	"testing"

	"github.com/xtls/xray-core/infra/conf"
)

func TestDefaultPort(t *testing.T) {
	cases := []struct {
		in   string
		def  int
		want int
	}{
		{"", 443, 443},
		{"8080", 443, 8080},
		{"0", 443, 443},   // non-positive falls back
		{"-1", 443, 443},  // negative falls back
		{"abc", 443, 443}, // unparseable falls back
		{"65535", 443, 65535},
	}
	for _, c := range cases {
		if got := defaultPort(c.in, c.def); got != c.want {
			t.Errorf("defaultPort(%q,%d) = %d, want %d", c.in, c.def, got, c.want)
		}
	}
}

func TestFirstNonEmptyAndParam(t *testing.T) {
	if got := firstNonEmpty("a", "b"); got != "a" {
		t.Errorf("firstNonEmpty(a,b) = %q, want a", got)
	}
	if got := firstNonEmpty("", "b"); got != "b" {
		t.Errorf("firstNonEmpty(,b) = %q, want b", got)
	}
	p := url.Values{"x": {""}, "y": {"hit"}, "z": {"z"}}
	if got := firstParam(p, "x", "y", "z"); got != "hit" {
		t.Errorf("firstParam = %q, want hit (first non-empty)", got)
	}
	if got := firstParam(p, "x"); got != "" {
		t.Errorf("firstParam(only empty) = %q, want empty", got)
	}
}

func TestSplitComma(t *testing.T) {
	if got := splitComma(""); got != nil {
		t.Errorf("splitComma(empty) = %v, want nil", got)
	}
	if got := splitComma("a, ,b ,, c"); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Errorf("splitComma trim/skip = %v, want [a b c]", got)
	}
	if got := splitCommaOrDefault("", []string{"d"}); !reflect.DeepEqual(got, []string{"d"}) {
		t.Errorf("splitCommaOrDefault(empty) = %v, want [d]", got)
	}
	if got := splitCommaOrDefault("x,y", []string{"d"}); !reflect.DeepEqual(got, []string{"x", "y"}) {
		t.Errorf("splitCommaOrDefault(x,y) = %v, want [x y]", got)
	}
}

func TestPadAndBase64DecodeFlexible(t *testing.T) {
	if got := padBase64("abc"); got != "abc=" {
		t.Errorf("padBase64(abc) = %q, want abc=", got)
	}
	if got := padBase64("abcd"); got != "abcd" {
		t.Errorf("padBase64(abcd) = %q, want unchanged", got)
	}
	std := base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:secret"))
	if got, err := base64DecodeFlexible(std); err != nil || got != "aes-256-gcm:secret" {
		t.Errorf("base64DecodeFlexible(std) = (%q,%v), want (aes-256-gcm:secret,nil)", got, err)
	}
	rawURL := base64.RawURLEncoding.EncodeToString([]byte("m:p"))
	if got, err := base64DecodeFlexible(rawURL); err != nil || got != "m:p" {
		t.Errorf("base64DecodeFlexible(rawurl) = (%q,%v), want (m:p,nil)", got, err)
	}
	if _, err := base64DecodeFlexible("!!!not!!!"); err == nil {
		t.Error("base64DecodeFlexible(garbage) should error")
	}
}

func TestDecodeHash(t *testing.T) {
	if got := decodeHash(""); got != "" {
		t.Errorf("decodeHash(empty) = %q, want empty", got)
	}
	if got := decodeHash("a%20b"); got != "a b" {
		t.Errorf("decodeHash(a%%20b) = %q, want 'a b'", got)
	}
	if got := decodeHash("plain"); got != "plain" {
		t.Errorf("decodeHash(plain) = %q, want plain", got)
	}
}

func TestCanonicalQuery_SortsKeys(t *testing.T) {
	// unsorted input must come out key-sorted for a stable identity
	got := canonicalQuery(url.Values{"c": {"3"}, "a": {"1"}, "b": {"2"}})
	if got != "a=1&b=2&c=3" {
		t.Fatalf("canonicalQuery = %q, want a=1&b=2&c=3", got)
	}
}

// stream navigates res.Outbound["streamSettings"][key] as a map.
func streamSub(t *testing.T, res *ParseResult, key string) map[string]any {
	t.Helper()
	ss, _ := res.Outbound["streamSettings"].(map[string]any)
	m, ok := ss[key].(map[string]any)
	if !ok {
		t.Fatalf("streamSettings.%s missing/not a map: %#v", key, ss)
	}
	return m
}

func TestParse_RealitySecurityMapped(t *testing.T) {
	res, err := ParseLink("vless://uuid@h.com:443?type=tcp&security=reality&pbk=PBK&sid=SID&sni=SNI&fp=firefox&spx=%2Fspx&pqv=PQV&support-x25519mlkem768=true")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	re := streamSub(t, res, "realitySettings")
	for k, want := range map[string]string{"publicKey": "PBK", "shortId": "SID", "serverName": "SNI", "fingerprint": "firefox", "spiderX": "/spx", "mldsa65Verify": "PQV"} {
		if re[k] != want {
			t.Errorf("realitySettings[%q] = %v, want %q", k, re[k], want)
		}
	}
}

// Xray-core drops unknown JSON keys silently, so a key its REALITYConfig lacks
// would reach the outbound as a setting that does nothing.
func TestParse_RealitySettingsAreXrayFields(t *testing.T) {
	res, err := ParseLink("vless://uuid@h.com:443?type=tcp&security=reality&pbk=PBK&sid=SID&sni=SNI&fp=firefox&spx=%2Fspx&pqv=PQV&support-x25519mlkem768=true")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	raw, err := json.Marshal(streamSub(t, res, "realitySettings"))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&conf.REALITYConfig{}); err != nil {
		t.Fatalf("realitySettings %s is not an xray-core REALITY config: %v", raw, err)
	}
}

func TestParse_TLSSecurityMapped(t *testing.T) {
	res, err := ParseLink("trojan://pw@h.com:443?type=tcp&security=tls&sni=SNI&fp=chrome&alpn=h2,http/1.1&ech=ECH&vcn=VCN&pcs=PCS&cs=TLS_AES_128_GCM_SHA256")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tls := streamSub(t, res, "tlsSettings")
	if tls["serverName"] != "SNI" || tls["fingerprint"] != "chrome" || tls["echConfigList"] != "ECH" || tls["verifyPeerCertByName"] != "VCN" || tls["pinnedPeerCertSha256"] != "PCS" || tls["cipherSuites"] != "TLS_AES_128_GCM_SHA256" {
		t.Errorf("tlsSettings fields = %#v", tls)
	}
	if alpn, _ := tls["alpn"].([]string); !reflect.DeepEqual(alpn, []string{"h2", "http/1.1"}) {
		t.Errorf("alpn = %#v, want [h2 http/1.1]", tls["alpn"])
	}
}

func TestParse_WSAndGRPCTransport(t *testing.T) {
	ws, err := ParseLink("vless://uuid@h.com:443?type=ws&host=H&path=%2Fwspath")
	if err != nil {
		t.Fatalf("parse ws: %v", err)
	}
	wss := streamSub(t, ws, "wsSettings")
	if wss["host"] != "H" || wss["path"] != "/wspath" {
		t.Errorf("wsSettings = %#v, want host=H path=/wspath", wss)
	}

	grpc, err := ParseLink("vless://uuid@h.com:443?type=grpc&serviceName=svc&authority=auth&mode=multi")
	if err != nil {
		t.Fatalf("parse grpc: %v", err)
	}
	gs := streamSub(t, grpc, "grpcSettings")
	if gs["serviceName"] != "svc" || gs["authority"] != "auth" || gs["multiMode"] != true {
		t.Errorf("grpcSettings = %#v, want serviceName=svc authority=auth multiMode=true", gs)
	}
}

func TestParse_XhttpExtraAndSnakeCaseFields(t *testing.T) {
	q := url.Values{}
	q.Set("type", "xhttp")
	q.Set("encryption", "none")
	q.Set("security", "none")
	q.Set("mode", "auto")
	q.Set("x_padding_bytes", "1-50")
	q.Set("extra", `{"mode":"auto","xPaddingBytes":"1-50","scMaxEachPostBytes":"1000000"}`)
	res, err := ParseLink("vless://uuid@h.com:443?" + q.Encode() + "#r")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	xh := streamSub(t, res, "xhttpSettings")
	if xh["xPaddingBytes"] != "1-50" {
		t.Errorf("xPaddingBytes = %v, want 1-50 (dropped from the snake_case/extra payload the emitter writes)", xh["xPaddingBytes"])
	}
	if xh["scMaxEachPostBytes"] != "1000000" {
		t.Errorf("scMaxEachPostBytes = %v, want 1000000 (dropped from the extra blob)", xh["scMaxEachPostBytes"])
	}
}

func TestParse_VmessXhttpInlineFields(t *testing.T) {
	// The vmess emitter writes the XHTTP extra fields at the top level of the link JSON.
	cases := []struct {
		name  string
		extra string
		want  map[string]any
	}{
		{
			name:  "session placement and padding obfs",
			extra: `"sessionIDPlacement":"header","sessionIDKey":"X-Sid","sessionPlacement":"header","sessionKey":"X-Sid","xPaddingObfsMode":true,"xPaddingKey":"pk","xPaddingHeader":"X-Pad","xPaddingPlacement":"header","xPaddingMethod":"tokenish"`,
			want: map[string]any{
				"sessionIDPlacement": "header", "sessionIDKey": "X-Sid", "xPaddingObfsMode": true,
				"xPaddingKey": "pk", "xPaddingHeader": "X-Pad", "xPaddingPlacement": "header", "xPaddingMethod": "tokenish",
			},
		},
		{
			name:  "uplink and xmux",
			extra: `"uplinkDataPlacement":"cookie","uplinkDataKey":"d","uplinkHTTPMethod":"PUT","uplinkChunkSize":4096,"xmux":{"maxConcurrency":"16-32"}`,
			want: map[string]any{
				"uplinkDataPlacement": "cookie", "uplinkDataKey": "d", "uplinkHTTPMethod": "PUT",
				"uplinkChunkSize": float64(4096), "xmux": map[string]any{"maxConcurrency": "16-32"},
			},
		},
		{
			name:  "legacy session keys",
			extra: `"sessionPlacement":"query","sessionKey":"sid"`,
			want:  map[string]any{"sessionIDPlacement": "query", "sessionIDKey": "sid"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inner := `{"v":"2","add":"h","port":443,"id":"11111111-2222-4333-8444-555555555555","net":"xhttp","path":"/xh","mode":"packet-up","tls":"none",` + c.extra + `}`
			res, err := ParseLink("vmess://" + base64.StdEncoding.EncodeToString([]byte(inner)))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			xh := streamSub(t, res, "xhttpSettings")
			for k, want := range c.want {
				if !reflect.DeepEqual(xh[k], want) {
					t.Errorf("xhttpSettings.%s = %#v, want %#v", k, xh[k], want)
				}
			}
		})
	}
}

func TestParse_VmessWSPathWithoutHostKey(t *testing.T) {
	inner := `{"v":"2","add":"h","port":443,"id":"11111111-2222-4333-8444-555555555555","net":"ws","path":"/api","tls":"tls"}`
	link := "vmess://" + base64.StdEncoding.EncodeToString([]byte(inner))
	res, err := ParseLink(link)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	wss := streamSub(t, res, "wsSettings")
	if wss["path"] != "/api" {
		t.Errorf("wsSettings path = %v, want /api (dropped when host key absent)", wss["path"])
	}
}

func TestParse_VmessCipherSuites(t *testing.T) {
	inner := `{"v":"2","add":"h","port":443,"id":"11111111-2222-4333-8444-555555555555","net":"ws","tls":"tls","cs":"TLS_AES_128_GCM_SHA256"}`
	link := "vmess://" + base64.StdEncoding.EncodeToString([]byte(inner))
	res, err := ParseLink(link)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tls := streamSub(t, res, "tlsSettings")
	if tls["cipherSuites"] != "TLS_AES_128_GCM_SHA256" {
		t.Errorf("tlsSettings cipherSuites = %v, want TLS_AES_128_GCM_SHA256", tls["cipherSuites"])
	}
}

func TestParse_Hysteria2VerifyPeerCertByName(t *testing.T) {
	res, err := ParseLink("hysteria2://auth@h.com:443?security=tls&sni=decoy.com&vcn=real-cert.com#r")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tls := streamSub(t, res, "tlsSettings")
	if tls["verifyPeerCertByName"] != "real-cert.com" {
		t.Errorf("verifyPeerCertByName = %v, want real-cert.com (vcn param ignored)", tls["verifyPeerCertByName"])
	}
}

// xray-core fails the whole config on a null header value, which a link naming no host produced.
func TestParse_TCPHTTPHeaderWithoutHostBuilds(t *testing.T) {
	vmess := `{"v":"2","add":"h","port":443,"id":"11111111-2222-4333-8444-555555555555","net":"tcp","type":"http","host":"","path":""}`
	for _, link := range []string{
		"vless://uuid@h.com:443?type=tcp&headerType=http",
		"vmess://" + base64.StdEncoding.EncodeToString([]byte(vmess)),
	} {
		res, err := ParseLink(link)
		if err != nil {
			t.Fatalf("parse %s: %v", link, err)
		}
		raw, err := json.Marshal(res.Outbound["streamSettings"])
		if err != nil {
			t.Fatal(err)
		}
		var stream conf.StreamConfig
		if err := json.Unmarshal(raw, &stream); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if _, err := stream.Build(); err != nil {
			t.Errorf("%s: streamSettings %s rejected by xray-core: %v", link, raw, err)
		}
	}
}

func TestParse_TCPHTTPHeader(t *testing.T) {
	res, err := ParseLink("vless://uuid@h.com:443?type=tcp&headerType=http&host=ex.com&path=%2F")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tcp := streamSub(t, res, "tcpSettings")
	header, _ := tcp["header"].(map[string]any)
	if header["type"] != "http" {
		t.Errorf("tcp header type = %v, want http", header["type"])
	}
}

func TestParseVless_CoreFields(t *testing.T) {
	res, err := ParseLink("vless://the-uuid@9.9.9.9:8443?type=tcp&security=none&flow=xtls-rprx-vision#tag1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	st, _ := res.Outbound["settings"].(map[string]any)
	if st["address"] != "9.9.9.9" || st["port"] != 8443 || st["id"] != "the-uuid" || st["flow"] != "xtls-rprx-vision" {
		t.Errorf("vless settings = %#v", st)
	}
}

func TestParseTrojanAndSS_CoreFields(t *testing.T) {
	tr, err := ParseLink("trojan://secret@t.com:443?type=tcp&security=tls#tj")
	if err != nil {
		t.Fatalf("parse trojan: %v", err)
	}
	srv := tr.Outbound["settings"].(map[string]any)
	if srv["address"] != "t.com" || srv["port"] != 443 || srv["password"] != "secret" {
		t.Errorf("trojan server = %#v", srv)
	}

	ssLink := "ss://" + base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:sspass")) + "@s.com:8388#ss1"
	ss, err := ParseLink(ssLink)
	if err != nil {
		t.Fatalf("parse ss: %v", err)
	}
	ssrv := ss.Outbound["settings"].(map[string]any)
	if ssrv["address"] != "s.com" || ssrv["port"] != 8388 || ssrv["password"] != "sspass" || ssrv["method"] != "aes-256-gcm" {
		t.Errorf("ss server = %#v", ssrv)
	}
}

type mkcpMask struct{ header, value string }

func mkcpLegacyMasks(t *testing.T, res *ParseResult) []mkcpMask {
	t.Helper()
	var out []mkcpMask
	for _, raw := range finalmaskUDP(t, res) {
		mask, _ := raw.(map[string]any)
		if mask["type"] != "mkcp-legacy" {
			t.Fatalf("unexpected udp mask %#v", mask)
		}
		settings, _ := mask["settings"].(map[string]any)
		header, _ := settings["header"].(string)
		value, _ := settings["value"].(string)
		out = append(out, mkcpMask{header, value})
	}
	return out
}

func vmessKcpLink(fields string) string {
	inner := `{"v":"2","add":"h.com","port":443,"id":"11111111-2222-4333-8444-555555555555","net":"kcp","tls":"none",` + fields + `}`
	return "vmess://" + base64.StdEncoding.EncodeToString([]byte(inner))
}

func TestParse_KcpShareParams(t *testing.T) {
	// The emitter flattens one mkcp-legacy mask per field into headerType/seed; a merged
	// mask drops the seed in xray-core (MkcpLegacy.Build), so import rebuilds them separately.
	cases := []struct {
		name      string
		link      string
		wantMTU   int
		wantTTI   int
		wantMasks []mkcpMask
	}{
		{
			name:      "vless header and seed become two masks, seed first",
			link:      "vless://uuid@h.com:443?type=kcp&headerType=wechat-video&seed=secret-seed&mtu=1400&tti=50&security=none#kcp1",
			wantMTU:   1400,
			wantTTI:   50,
			wantMasks: []mkcpMask{{"", "secret-seed"}, {"wechat", ""}},
		},
		{
			name:      "trojan header only adds no seed mask",
			link:      "trojan://pw@h.com:443?type=kcp&headerType=srtp&security=none#kcp-tj",
			wantMTU:   1350,
			wantTTI:   20,
			wantMasks: []mkcpMask{{"srtp", ""}},
		},
		{
			name:      "seed only adds no header mask",
			link:      "vless://uuid@h.com:443?type=kcp&headerType=none&seed=abc123&security=none",
			wantMTU:   1350,
			wantTTI:   20,
			wantMasks: []mkcpMask{{"", "abc123"}},
		},
		{
			name:    "mtu/tti outside KCPConfig.Build bounds keep the defaults",
			link:    "vless://uuid@h.com:443?type=kcp&mtu=10&tti=5000&security=none",
			wantMTU: 1350,
			wantTTI: 20,
		},
		{
			name:      "vmess header and seed from type and path",
			link:      vmessKcpLink(`"type":"wechat-video","path":"secret-seed","mtu":1400,"tti":50`),
			wantMTU:   1400,
			wantTTI:   50,
			wantMasks: []mkcpMask{{"", "secret-seed"}, {"wechat", ""}},
		},
		{
			name:      "vmess fm mkcp-legacy mask wins over path",
			link:      vmessKcpLink(`"type":"none","path":"s3cr3tSeed","mtu":1350,"tti":20,"fm":"{\"udp\":[{\"settings\":{\"header\":\"\",\"value\":\"s3cr3tSeed\"},\"type\":\"mkcp-legacy\"}]}"`),
			wantMTU:   1350,
			wantTTI:   20,
			wantMasks: []mkcpMask{{"", "s3cr3tSeed"}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := ParseLink(c.link)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			kcp := streamSub(t, res, "kcpSettings")
			if kcp["mtu"] != c.wantMTU || kcp["tti"] != c.wantTTI {
				t.Fatalf("kcpSettings mtu/tti = %v/%v, want %d/%d", kcp["mtu"], kcp["tti"], c.wantMTU, c.wantTTI)
			}
			if got := mkcpLegacyMasks(t, res); !slices.Equal(got, c.wantMasks) {
				t.Fatalf("mkcp-legacy masks = %v, want %v", got, c.wantMasks)
			}
		})
	}
}

func TestParse_VmessFinalMask(t *testing.T) {
	res, err := ParseLink(vmessKcpLink(`"type":"none","fm":"{\"udp\":[{\"settings\":{\"password\":\"obfspw123\"},\"type\":\"salamander\"}]}"`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	udp := finalmaskUDP(t, res)
	want := []any{map[string]any{"type": "salamander", "settings": map[string]any{"password": "obfspw123"}}}
	if !reflect.DeepEqual(udp, want) {
		t.Fatalf("finalmask.udp = %#v, want %#v", udp, want)
	}
}

func TestParseWireguard_Endpoint(t *testing.T) {
	cases := []struct {
		link string
		want string
	}{
		{"wireguard://key@a.com:51820?publickey=pub#x", "a.com:51820"},
		{"wireguard://key@1.2.3.4:51820?publickey=pub#x", "1.2.3.4:51820"},
		{"wireguard://key@[2001:db8::1]:51820?publickey=pub#x", "[2001:db8::1]:51820"},
		{"wireguard://key@a.com?publickey=pub#x", "a.com"},
	}
	for _, c := range cases {
		res, err := ParseLink(c.link)
		if err != nil {
			t.Fatalf("parse %s: %v", c.link, err)
		}
		peer := res.Outbound["settings"].(map[string]any)["peers"].([]any)[0].(map[string]any)
		if peer["endpoint"] != c.want {
			t.Errorf("%s: endpoint = %v, want %q", c.link, peer["endpoint"], c.want)
		}
	}
}

// The subscription escapes the key with url.QueryEscape; unescaping it twice turned every "+" into a space.
func TestParseWireguard_PrivateKeyKeepsPlus(t *testing.T) {
	const key = "+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/s="
	res, err := ParseLink("wireguard://" + url.QueryEscape(key) + "@203.0.113.7:51820?publickey=pub&address=10.0.0.2%2F32#user")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := res.Outbound["settings"].(map[string]any)["secretKey"]; got != key {
		t.Fatalf("secretKey = %q, want %q", got, key)
	}
}

// Many lists write the base64 keys unescaped; v2rayN and v2rayNG read "+" in a query as a plus.
func TestParseWireguard_UnescapedKeys(t *testing.T) {
	const secret = "aA+/bB/cC+dDeEfFgGhHiIjJkKlLmMnNoOpPqQrRsS0="
	const public = "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo="
	const psk = "pP+/qQ/rR+sStTuUvVwWxXyYzZ0123456789abcdef0="
	for name, link := range map[string]string{
		"raw":            "wireguard://" + secret + "@203.0.113.7:51820?publickey=" + public + "&presharedkey=" + psk + "&address=172.16.0.2/32#a/b@c",
		"escaped":        "wireguard://" + url.QueryEscape(secret) + "@203.0.113.7:51820?publickey=" + url.QueryEscape(public) + "&presharedkey=" + url.QueryEscape(psk) + "&address=172.16.0.2%2F32#a%2Fb%40c",
		"slash and path": "wg://" + secret + "@203.0.113.7:51820/?public_key=" + public + "&psk=" + psk + "&address=172.16.0.2/32#a/b@c",
	} {
		t.Run(name, func(t *testing.T) {
			res, err := ParseLink(link)
			if err != nil {
				t.Fatalf("ParseLink: %v", err)
			}
			settings := res.Outbound["settings"].(map[string]any)
			peer := settings["peers"].([]any)[0].(map[string]any)
			if settings["secretKey"] != secret || peer["publicKey"] != public || peer["preSharedKey"] != psk {
				t.Errorf("keys = %v, %v, %v", settings["secretKey"], peer["publicKey"], peer["preSharedKey"])
			}
			if peer["endpoint"] != "203.0.113.7:51820" || res.Outbound["tag"] != "a/b@c" {
				t.Errorf("endpoint, tag = %v, %v", peer["endpoint"], res.Outbound["tag"])
			}
		})
	}
}

func TestParseWireguard_FinalMask(t *testing.T) {
	// The link genWireguardLink (internal/sub) emits for an inbound with a salamander mask.
	res, err := ParseLink("wireguard://QGVlb2dXc1ZTWGw0ZXBzZndsWmtMaUM5MUlNYjBHWFdYbz0%3D@203.0.113.7:51820" +
		"?address=10.0.0.2%2F32&fm=%7B%22udp%22%3A%5B%7B%22settings%22%3A%7B%22password%22%3A%22pw%22%7D%2C%22type%22%3A%22salamander%22%7D%5D%7D" +
		"&publickey=Piehk2n8UewhMHMyJiBS%2BSxn%2FOK0FalyFW1GAGzokHM%3D#user")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := map[string]any{"finalmask": map[string]any{"udp": []any{
		map[string]any{"type": "salamander", "settings": map[string]any{"password": "pw"}},
	}}}
	if got := res.Outbound["streamSettings"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("streamSettings = %#v, want %#v", got, want)
	}
}

func TestParse_RemarkDecodedOnce(t *testing.T) {
	// Remarks as the subscription server writes them (encodeURIComponent).
	cases := []struct {
		fragment string
		want     string
	}{
		{"VIP%2B", "VIP+"},
		{"US%2BEU%201", "US+EU 1"},
		{"a%2520b", "a%20b"},
		{"%D0%A2%D0%B5%D1%81%D1%82", "Тест"},
	}
	prefixes := []string{
		"vless://uuid@1.2.3.4:443?type=tcp#",
		"trojan://pw@1.2.3.4:443#",
		"hysteria2://auth@1.2.3.4:443#",
		"wireguard://key@1.2.3.4:51820?publickey=pub#",
		"ss://YWVzLTI1Ni1nY206cHc@1.2.3.4:8388#",
	}
	for _, p := range prefixes {
		for _, c := range cases {
			res, err := ParseLink(p + c.fragment)
			if err != nil {
				t.Fatalf("parse %s%s: %v", p, c.fragment, err)
			}
			if res.Outbound["tag"] != c.want {
				t.Errorf("%s%s: tag = %q, want %q", p, c.fragment, res.Outbound["tag"], c.want)
			}
		}
	}
}

// Remarks typed by hand: a fragment's "+" is a plus, and a bare "%" used to reject the whole link.
func TestParse_RemarkAsTyped(t *testing.T) {
	prefixes := []string{
		"vless://uuid@1.2.3.4:443?type=tcp#",
		"trojan://pw@1.2.3.4:443#",
		"hysteria2://auth@1.2.3.4:443#",
		"wireguard://key@1.2.3.4:51820?publickey=pub#",
		"masque://1.2.3.4:443#",
		"ss://YWVzLTI1Ni1nY206cHc@1.2.3.4:8388#",
	}
	for _, p := range prefixes {
		for _, remark := range []string{"VIP+EU", "100%off"} {
			res, err := ParseLink(p + remark)
			if err != nil {
				t.Fatalf("parse %s%s: %v", p, remark, err)
			}
			if res.Outbound["tag"] != remark {
				t.Errorf("%s%s: tag = %q, want %q", p, remark, res.Outbound["tag"], remark)
			}
		}
	}
}

// The core refuses a wireguard outbound whose remoteDNS holds anything but a bare IP.
func TestParseWireguardKeepsTunnelDNS(t *testing.T) {
	for query, want := range map[string]any{
		"&dns=9.9.9.9%2C%202620%3Afe%3A%3Afe%2Cdns.example": []string{"9.9.9.9", "2620:fe::fe"},
		"&dns=dns.example": nil,
		"":                 nil,
	} {
		res, err := ParseLink("wireguard://key@a.example:51820?publickey=pub" + query + "#x")
		if err != nil {
			t.Fatalf("%q: %v", query, err)
		}
		settings, _ := res.Outbound["settings"].(map[string]any)
		if got := settings["remoteDNS"]; !reflect.DeepEqual(got, want) {
			t.Errorf("%q: remoteDNS = %#v, want %#v", query, got, want)
		}
	}
}
