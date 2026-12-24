package sub

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/link"
)

func TestVmessRealityShareLink(t *testing.T) {
	const reality = `"security":"reality","realitySettings":{
		"serverNames":["reality.example.test"],"shortIds":["ab12cd"],
		"privateKey":"server-only","mldsa65Seed":"server-seed",
		"settings":{"publicKey":"client-public","fingerprint":"chrome","spiderX":"/?p=1","mldsa65Verify":"client-verify"}
	}`
	decode := func(t *testing.T, raw string) map[string]any {
		t.Helper()
		data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(raw, "vmess://"))
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		if err := json.Unmarshal(data, &obj); err != nil {
			t.Fatal(err)
		}
		return obj
	}
	for _, tc := range []struct {
		network, transport, path, modeKey, mode string
	}{
		{"xhttp", `"xhttpSettings":{"path":"/vm","mode":"stream-up"}`, "/vm", "mode", "stream-up"},
		{"grpc", `"grpcSettings":{"serviceName":"vm-svc","multiMode":true}`, "vm-svc", "type", "multi"},
	} {
		t.Run(tc.network, func(t *testing.T) {
			in := shareLinkInbound(`{"network":"` + tc.network + `",` + tc.transport + `,` + reality + `}`)
			in.Protocol = model.VMESS
			s := &SubService{}
			raw := s.genVmessLink(in, "user")
			obj := decode(t, raw)
			for key, want := range map[string]string{
				"tls": "reality", "pbk": "client-public", "sid": "ab12cd", "sni": "reality.example.test", "fp": "chrome",
				"pqv": "client-verify", "net": tc.network, "path": tc.path, tc.modeKey: tc.mode,
			} {
				if got := obj[key]; got != want {
					t.Errorf("%s = %v, want %q", key, got, want)
				}
			}
			spx, _ := obj["spx"].(string)
			if !strings.HasPrefix(spx, "/") || !strings.HasSuffix(spx, "?p=1") ||
				strings.Contains(rawJSON(t, obj), "server-only") || strings.Contains(rawJSON(t, obj), "server-seed") {
				t.Fatalf("unexpected REALITY client parameters: %v", obj)
			}
			parsed, err := link.ParseLink(raw)
			if err != nil {
				t.Fatal(err)
			}
			stream := parsed.Outbound["streamSettings"].(map[string]any)
			if stream["security"] != "reality" {
				t.Fatalf("imported security = %v", stream["security"])
			}
			if tc.network == "xhttp" {
				xhttp := stream["xhttpSettings"].(map[string]any)
				if xhttp["mode"] != "stream-up" || xhttp["path"] != "/vm" {
					t.Fatalf("incorrect imported XHTTP settings: %v", xhttp)
				}
			} else {
				grpc := stream["grpcSettings"].(map[string]any)
				if grpc["serviceName"] != "vm-svc" || grpc["multiMode"] != true {
					t.Fatalf("incorrect imported gRPC settings: %v", grpc)
				}
			}
			settings := stream["realitySettings"].(map[string]any)
			if settings["publicKey"] != "client-public" || settings["shortId"] != "ab12cd" ||
				settings["serverName"] != "reality.example.test" || settings["fingerprint"] != "chrome" ||
				settings["spiderX"] != spx || settings["mldsa65Verify"] != "client-verify" {
				t.Fatalf("incorrect imported REALITY settings: %v", settings)
			}
			in.StreamSettings = strings.TrimSuffix(in.StreamSettings, "}") + `,"externalProxy":[
				{"dest":"same.example.test","port":443,"forceTls":"same"},
				{"dest":"tls.example.test","port":443,"forceTls":"tls","sni":"override.example.test","fingerprint":"firefox"},
				{"dest":"plain.example.test","port":80,"forceTls":"none"}]}`
			parts := strings.Split(s.genVmessLink(in, "user"), "\n")
			if len(parts) != 3 {
				t.Fatalf("expected 3 external endpoints, got %d", len(parts))
			}
			same, tls, none := decode(t, parts[0]), decode(t, parts[1]), decode(t, parts[2])
			if same["tls"] != "reality" || same["pbk"] != obj["pbk"] || same["sid"] != obj["sid"] || same["spx"] != spx {
				t.Errorf("inherited endpoint lost REALITY: %v", same)
			}
			if tls["tls"] != "tls" || tls["sni"] != "override.example.test" || tls["fp"] != "firefox" ||
				none["tls"] != "none" || none["sni"] != nil || none["fp"] != nil {
				t.Errorf("incorrect endpoint override: TLS=%v none=%v", tls, none)
			}
			for _, variant := range []map[string]any{tls, none} {
				for _, key := range []string{"pbk", "sid", "spx", "pqv"} {
					if _, ok := variant[key]; ok {
						t.Errorf("endpoint security %v leaked %s", variant["tls"], key)
					}
				}
			}
			delete(obj, "pbk")
			if _, err := link.ParseLink(buildVmessLink(obj)); err == nil || err.Error() != "vmess REALITY link missing public key" {
				t.Errorf("incomplete REALITY link should not be downgraded: %v", err)
			}
		})
	}
}

// v2rayN reads a VMess XHTTP mode from "type" only; "none" left it on auto, which dials
// packet-up over TLS or none, and a stream-one or stream-up inbound refuses that.
func TestVmessXhttpShareLinkCarriesModeAsType(t *testing.T) {
	for _, tc := range []struct{ name, xhttp, want string }{
		{"stream-one", `{"path":"/vm","mode":"stream-one"}`, "stream-one"},
		{"mode unset", `{"path":"/vm"}`, "auto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := shareLinkInbound(`{"network":"xhttp","security":"none","xhttpSettings":` + tc.xhttp + `}`)
			in.Protocol = model.VMESS
			raw := (&SubService{}).genVmessLink(in, "user")
			data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(raw, "vmess://"))
			if err != nil {
				t.Fatal(err)
			}
			var obj map[string]any
			if err := json.Unmarshal(data, &obj); err != nil {
				t.Fatal(err)
			}
			if obj["type"] != tc.want || obj["mode"] != tc.want {
				t.Errorf("type = %v, mode = %v, want both %q", obj["type"], obj["mode"], tc.want)
			}
		})
	}
}

func rawJSON(t *testing.T, obj map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// shareLinkInbound builds a VLESS inbound with one client and the given stream
// settings, mirroring flowTestInbound but without forcing a flow.
func shareLinkInbound(streamSettings string) *model.Inbound {
	return &model.Inbound{
		Listen:         "203.0.113.1",
		Port:           443,
		Protocol:       model.VLESS,
		Remark:         "sharelink",
		Settings:       `{"clients":[{"id":"11111111-2222-4333-8444-555555555555","email":"user"}],"decryption":"none","encryption":"none"}`,
		StreamSettings: streamSettings,
	}
}

// TestGenVlessLink_TLSParamsMapped locks every field that applyShareTLSParams
// (service.go:1029) writes into a TLS share link. Without these assertions a mutant
// that drops `sni`, swaps a key, or skips `pcs`/`alpn`/`fp` survives the whole suite —
// the existing flow tests only check `flow=`.
func TestGenVlessLink_TLSParamsMapped(t *testing.T) {
	stream := `{
		"network":"tcp","security":"tls",
		"tcpSettings":{"header":{"type":"none"}},
		"tlsSettings":{
			"serverName":"sni.example.com",
			"alpn":["h2","http/1.1"],
			"settings":{"fingerprint":"chrome","pinnedPeerCertSha256":["YWJj"]}
		}
	}`
	s := &SubService{}
	link := s.genVlessLink(shareLinkInbound(stream), "user")

	// url.Values.Encode() percent-encodes values: "," -> %2C, "/" -> %2F.
	wants := []string{
		"security=tls",
		"sni=sni.example.com",
		"fp=chrome",
		"alpn=h2%2Chttp%2F1.1",
		"pcs=YWJj",
	}
	for _, w := range wants {
		if !strings.Contains(link, w) {
			t.Fatalf("TLS link missing %q\n got: %s", w, link)
		}
	}
}

// Locks the reality field mapping of applyShareRealityParams; distinct pbk/sid
// catch a swap mutant. spx is now a per-client derived value (#5718 / follow-up).
func TestGenVlessLink_RealityParamsMapped(t *testing.T) {
	stream := `{
		"network":"tcp","security":"reality",
		"tcpSettings":{"header":{"type":"none"}},
		"realitySettings":{
			"serverNames":["reality.example.com"],
			"shortIds":["ab12cd"],
			"settings":{"publicKey":"PBKvalue","fingerprint":"firefox","spiderX":"/mypath"}
		}
	}`
	s := &SubService{}
	link := s.genVlessLink(shareLinkInbound(stream), "user")

	wants := []string{
		"security=reality",
		"support-x25519mlkem768=true",
		"sni=reality.example.com",
		"pbk=PBKvalue",
		"sid=ab12cd",
		"fp=firefox",
		"spx=%2F",
	}
	for _, w := range wants {
		if !strings.Contains(link, w) {
			t.Fatalf("reality link missing %q\n got: %s", w, link)
		}
	}
	// A pbk<->sid swap must not silently pass: pbk must not carry the shortId.
	if strings.Contains(link, "pbk=ab12cd") || strings.Contains(link, "sid=PBKvalue") {
		t.Fatalf("reality pbk/sid mapping crossed: %s", link)
	}
}

// realityTwoClientInbound builds a reality VLESS inbound carrying two clients
// with distinct subIds so the per-client spx derivation can be exercised.
func realityTwoClientInbound() *model.Inbound {
	return &model.Inbound{
		Listen:   "203.0.113.1",
		Port:     443,
		Protocol: model.VLESS,
		Remark:   "sharelink",
		Settings: `{"clients":[
			{"id":"11111111-2222-4333-8444-555555555555","email":"alice","subId":"subAlice"},
			{"id":"22222222-3333-4444-8555-666666666666","email":"bob","subId":"subBob"}
		],"decryption":"none","encryption":"none"}`,
		StreamSettings: `{
			"network":"tcp","security":"reality",
			"tcpSettings":{"header":{"type":"none"}},
			"realitySettings":{
				"serverNames":["reality.example.com"],
				"shortIds":["ab12cd"],
				"settings":{"publicKey":"PBKvalue","fingerprint":"firefox","spiderX":"/seed"}
			}
		}`,
	}
}

func spxParam(t *testing.T, link string) string {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		t.Fatalf("parse link %q: %v", link, err)
	}
	spx := u.Query().Get("spx")
	if spx == "" || spx[0] != '/' {
		t.Fatalf("spx missing or not /-prefixed in %q", link)
	}
	return spx
}

// spx must be stable for a given client across repeated exports (the #5718
// complaint) yet differ between clients so the value can't be fingerprinted.
func TestGenVlessLink_RealitySpiderXPerClientStable(t *testing.T) {
	s := &SubService{}
	inbound := realityTwoClientInbound()

	aliceFirst := spxParam(t, s.genVlessLink(inbound, "alice"))
	aliceSecond := spxParam(t, s.genVlessLink(inbound, "alice"))
	bob := spxParam(t, s.genVlessLink(inbound, "bob"))

	if aliceFirst != aliceSecond {
		t.Fatalf("spx not stable for the same client: %q vs %q", aliceFirst, aliceSecond)
	}
	if aliceFirst == bob {
		t.Fatalf("spx identical across clients (fingerprintable): %q", aliceFirst)
	}
}

// A seed's spider settings (p, c, t, i, r) ride along in the share link's spx,
// escaped so they stay inside that one parameter.
func TestGenVlessLink_RealitySpiderXKeepsSpiderSettings(t *testing.T) {
	s := &SubService{}
	inbound := realityTwoClientInbound()
	inbound.StreamSettings = strings.Replace(inbound.StreamSettings, `"spiderX":"/seed"`, `"spiderX":"/seed?p=40-400&r=500-2000"`, 1)

	link := s.genVlessLink(inbound, "alice")
	if got, want := spxParam(t, link), "/09dd00b3f8c01f5?p=40-400&r=500-2000"; got != want {
		t.Fatalf("spx = %q, want %q", got, want)
	}
	u, _ := url.Parse(link)
	if u.Query().Get("p") != "" || u.Query().Get("r") != "" {
		t.Fatalf("spider settings leaked out of spx into the link's own query: %q", link)
	}
}

func TestGenVlessLink_RealityPicksStablePerClient(t *testing.T) {
	s := &SubService{}
	inbound := realityTwoClientInbound()
	names := make([]string, 32)
	ids := make([]string, 32)
	allowedNames := make(map[string]bool, len(names))
	allowedIDs := make(map[string]bool, len(ids))
	for i := range names {
		names[i] = fmt.Sprintf("sni%02d.example.com", i)
		ids[i] = fmt.Sprintf("%02x", i)
		allowedNames[names[i]] = true
		allowedIDs[ids[i]] = true
	}
	namesJSON, _ := json.Marshal(names)
	idsJSON, _ := json.Marshal(ids)
	inbound.StreamSettings = fmt.Sprintf(
		`{"network":"tcp","security":"reality","realitySettings":{"serverNames":%s,"shortIds":%s,"settings":{"publicKey":"PBKvalue","fingerprint":"firefox","spiderX":"/seed"}}}`,
		namesJSON, idsJSON,
	)

	pick := func(email string) (string, string) {
		u, err := url.Parse(s.genVlessLink(inbound, email))
		if err != nil {
			t.Fatalf("parse link for %s: %v", email, err)
		}
		return u.Query().Get("sni"), u.Query().Get("sid")
	}
	for _, email := range []string{"alice", "bob"} {
		sni1, sid1 := pick(email)
		sni2, sid2 := pick(email)
		if sni1 != sni2 || sid1 != sid2 {
			t.Fatalf("%s REALITY picks not stable: (%q,%q) vs (%q,%q)", email, sni1, sid1, sni2, sid2)
		}
		if !allowedNames[sni1] || !allowedIDs[sid1] {
			t.Fatalf("%s picks outside pool: sni=%q sid=%q", email, sni1, sid1)
		}
	}
}

func TestDeriveRealityPick(t *testing.T) {
	pool := []any{"a", "b", "c"}
	if got := deriveRealityPick(pool, "sni", "clientA"); got != deriveRealityPick(pool, "sni", "clientA") {
		t.Fatalf("deriveRealityPick not deterministic: %v", got)
	}
	seen := make(map[any]bool)
	for i := 0; i < 64; i++ {
		seen[deriveRealityPick(pool, "sni", fmt.Sprintf("client%d", i))] = true
	}
	if len(seen) < 2 {
		t.Fatalf("deriveRealityPick did not spread clients across the pool: %v", seen)
	}
	if got := deriveRealityPick([]any{"only"}, "sni", "clientA"); got != "only" {
		t.Fatalf("single-entry pool = %v, want only", got)
	}
}

func TestDeriveSpiderX(t *testing.T) {
	if got := deriveSpiderX("seed", "clientA"); got != deriveSpiderX("seed", "clientA") {
		t.Fatalf("deriveSpiderX not deterministic: %q", got)
	}
	if deriveSpiderX("seed", "clientA") == deriveSpiderX("seed", "clientB") {
		t.Fatal("deriveSpiderX must differ per client")
	}
	if deriveSpiderX("seedA", "clientA") == deriveSpiderX("seedB", "clientA") {
		t.Fatal("rotating the seed must rotate a client's spx")
	}
	got := deriveSpiderX("seed", "clientA")
	if len(got) != 16 || got[0] != '/' {
		t.Fatalf("deriveSpiderX shape = %q, want /-prefixed 15-char path", got)
	}
	if fallback := deriveSpiderX("", ""); len(fallback) != 16 || fallback[0] != '/' {
		t.Fatalf("empty-input fallback = %q, want /-prefixed path", fallback)
	}
}

// Fixed vectors, once shared with the panel's TS copy: the derived spx is in links
// clients already imported, so the derivation must not drift.
func TestDeriveSpiderXMatchesFrontendVectors(t *testing.T) {
	vectors := map[string]struct{ seed, clientKey, want string }{
		"seed and subId": {"/seed", "subAlice", "/c252fbc3ecd3e3c"},
		"seed only":      {"/", "", "/d08ed99bd9afc60"},
		// xray reads p, c, t, i and r from the spiderX query as the spider's
		// own settings, so the seed's query must survive the derivation.
		"seed with spider settings": {"/seed?p=40-400&r=500-2000", "subAlice", "/09dd00b3f8c01f5?p=40-400&r=500-2000"},
		"spider settings only":      {"/?p=40-400&c=1-4&t=1-3&i=1500-6000&r=500-2000", "", "/ac2cb268d22908e?p=40-400&c=1-4&t=1-3&i=1500-6000&r=500-2000"},
	}
	for name, v := range vectors {
		t.Run(name, func(t *testing.T) {
			if got := deriveSpiderX(v.seed, v.clientKey); got != v.want {
				t.Fatalf("deriveSpiderX(%q, %q) = %q, want %q", v.seed, v.clientKey, got, v.want)
			}
		})
	}
}
