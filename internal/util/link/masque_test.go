package link

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet/masque"
	"google.golang.org/protobuf/proto"
)

// v2rayNGEscape encodes a link value as v2rayNG's exporter does: a space is %20.
func v2rayNGEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// warpKeyPair returns an enrolled-style WARP key pair in the base64 DER the core reads,
// with a "+" in the public key so every link exercises the query-plus rule.
func warpKeyPair(t *testing.T) (privateKey, publicKey string) {
	t.Helper()
	for {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate key: %v", err)
		}
		privateDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatalf("marshal private key: %v", err)
		}
		publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
		if err != nil {
			t.Fatalf("marshal public key: %v", err)
		}
		publicKey = base64.StdEncoding.EncodeToString(publicDER)
		if strings.Contains(publicKey, "+") {
			return base64.StdEncoding.EncodeToString(privateDER), publicKey
		}
	}
}

// coreMasqueTransport builds the parsed outbound's masqueSettings and server settings
// with xray-core's own config loader, as the panel's config does at start.
func coreMasqueTransport(t *testing.T, outbound Outbound) *masque.Config {
	t.Helper()
	stream, _ := outbound["streamSettings"].(map[string]any)
	raw, err := json.Marshal(stream["masqueSettings"])
	if err != nil {
		t.Fatalf("marshal masqueSettings: %v", err)
	}
	var transport conf.MasqueConfig
	if err := json.Unmarshal(raw, &transport); err != nil {
		t.Fatalf("masqueSettings %s is not an xray-core MASQUE transport: %v", raw, err)
	}
	built, err := transport.Build()
	if err != nil {
		t.Fatalf("the core refuses masqueSettings %s: %v", raw, err)
	}
	raw, _ = json.Marshal(outbound["settings"])
	var server conf.MasqueClientConfig
	if err := json.Unmarshal(raw, &server); err != nil {
		t.Fatalf("settings %s are not an xray-core MASQUE outbound: %v", raw, err)
	}
	if _, err := server.Build(); err != nil {
		t.Fatalf("the core refuses settings %s: %v", raw, err)
	}
	return built.(*masque.Config)
}

// A v2rayNG WARP export keeps the private key in the userinfo and the endpoint key,
// tunnel addresses and in-tunnel DNS in the query.
func TestParseMasqueLinkWarpForm(t *testing.T) {
	privateKey, publicKey := warpKeyPair(t)
	link := "masque://" + v2rayNGEscape(privateKey) + "@162.159.198.2:443?vcn=verify.example.test&pcs=abcd" +
		"&address=" + v2rayNGEscape("172.16.0.2/32,2606:4700:110:8a36::2/128") +
		"&alpn=h3&publickey=" + v2rayNGEscape(publicKey) + "&dns=" + v2rayNGEscape("1.1.1.1,2606:4700:4700::1111") +
		"&type=masque&sni=consumer-masque.cloudflareclient.com&security=tls&insecure=0&allowInsecure=0#warp%20masque"

	res, err := ParseLink(link)
	if err != nil {
		t.Fatalf("parse masque: %v", err)
	}
	want := Outbound{
		"protocol": "masque",
		"tag":      "warp masque",
		"settings": map[string]any{
			"address": "162.159.198.2", "port": 443,
			"remoteDNS": []string{"1.1.1.1", "2606:4700:4700::1111"},
		},
		"streamSettings": map[string]any{
			"network": "masque", "security": "tls",
			"masqueSettings": map[string]any{
				"warp": map[string]any{
					"privateKey": privateKey, "publicKey": publicKey,
					"address": []string{"172.16.0.2/32", "2606:4700:110:8a36::2/128"},
				},
			},
			"tlsSettings": map[string]any{
				"serverName": "consumer-masque.cloudflareclient.com", "alpn": []string{"h3"}, "fingerprint": "",
				"echConfigList": "", "verifyPeerCertByName": "verify.example.test", "pinnedPeerCertSha256": "abcd",
				"cipherSuites": "",
			},
		},
	}
	if !reflect.DeepEqual(res.Outbound, want) {
		t.Fatalf("outbound\n got: %v\nwant: %v", res.Outbound, want)
	}
	if warp := coreMasqueTransport(t, res.Outbound).Warp; warp == nil || len(warp.Address) != 2 {
		t.Fatalf("the core built no two-address WARP block: %v", warp)
	}
}

// The panel's own link has no userinfo and logs in through the headers param; imported
// on another panel it must dial exactly as the client's user/pass would.
func TestParseMasqueLinkPanelForm(t *testing.T) {
	const link = "masque://203.0.113.9:8443?alpn=h2&fp=chrome" +
		"&headers=%7B%22Authorization%22%3A%22Basic%20aXZ5QGV4YW1wbGUudGVzdDpwP3c%2BfiBpdnk%3D%22%7D" +
		"&path=%2F.well-known%2Fmasque%2Fip%2F%2A%2F%2A%2F&security=tls&sni=masque.example.test&type=masque" +
		"#masque-ivy%40example.test"

	res, err := ParseLink(link)
	if err != nil {
		t.Fatalf("parse masque: %v", err)
	}
	wantSettings := map[string]any{"address": "203.0.113.9", "port": 8443}
	if !reflect.DeepEqual(res.Outbound["settings"], wantSettings) || res.Outbound["tag"] != "masque-ivy@example.test" {
		t.Fatalf("outbound = %v, want %v tagged with the remark", res.Outbound, wantSettings)
	}
	stream := res.Outbound["streamSettings"].(map[string]any)
	tls := stream["tlsSettings"].(map[string]any)
	if !reflect.DeepEqual(tls["alpn"], []string{"h2"}) || tls["serverName"] != "masque.example.test" || tls["fingerprint"] != "chrome" {
		t.Fatalf("tlsSettings = %v, want h2 to masque.example.test as chrome", tls)
	}
	fromClient, err := (&conf.MasqueConfig{Path: "/.well-known/masque/ip/*/*/", User: "ivy@example.test", Pass: "p?w>~ ivy"}).Build()
	if err != nil {
		t.Fatalf("build the client transport: %v", err)
	}
	if got := coreMasqueTransport(t, res.Outbound); !proto.Equal(got, fromClient) {
		t.Fatalf("the imported outbound dials differently from the client\n link: %v\n want: %v", got, fromClient)
	}
	const wantIdentity = `masque:@203.0.113.9:8443?alpn=h2&fp=chrome&headers={"Authorization":"Basic aXZ5QGV4YW1wbGUudGVzdDpwP3c+fiBpdnk="}` +
		"&path=/.well-known/masque/ip/*/*/&security=tls&sni=masque.example.test&type=masque"
	if res.Identity != wantIdentity {
		t.Fatalf("identity\n got: %s\nwant: %s", res.Identity, wantIdentity)
	}
}

func TestParseMasqueLinkFollowsV2rayNG(t *testing.T) {
	privateKey, publicKey := warpKeyPair(t)
	masqueSettings := func(t *testing.T, link string) map[string]any {
		t.Helper()
		res, err := ParseLink(link)
		if err != nil {
			t.Fatalf("parse masque: %v", err)
		}
		stream := res.Outbound["streamSettings"].(map[string]any)
		return stream["masqueSettings"].(map[string]any)
	}

	t.Run("a query plus stays a plus", func(t *testing.T) {
		link := "masque://" + v2rayNGEscape(privateKey) + "@162.159.198.2:443?publickey=" +
			strings.NewReplacer("/", "%2F", "=", "%3D").Replace(publicKey) + "&address=172.16.0.2"
		warp := masqueSettings(t, link)["warp"].(map[string]any)
		if warp["publicKey"] != publicKey {
			t.Fatalf("publicKey = %q, want %q", warp["publicKey"], publicKey)
		}
	})

	t.Run("a WARP link without addresses gets the WARP device address", func(t *testing.T) {
		link := "masque://" + v2rayNGEscape(privateKey) + "@162.159.198.2:443?address=&dns=&publickey=" + v2rayNGEscape(publicKey)
		res, err := ParseLink(link)
		if err != nil {
			t.Fatalf("parse masque: %v", err)
		}
		if got := coreMasqueTransport(t, res.Outbound).Warp.GetAddress(); !reflect.DeepEqual(got, []string{"172.16.0.2/32"}) {
			t.Fatalf("warp address = %v, want the device address 172.16.0.2/32", got)
		}
		if _, set := res.Outbound["settings"].(map[string]any)["remoteDNS"]; set {
			t.Fatalf("an empty dns param set remoteDNS: %v", res.Outbound["settings"])
		}
	})

	t.Run("no ALPN dials HTTP/3", func(t *testing.T) {
		res, err := ParseLink("masque://203.0.113.9:8443?security=tls")
		if err != nil {
			t.Fatalf("parse masque: %v", err)
		}
		tls := res.Outbound["streamSettings"].(map[string]any)["tlsSettings"].(map[string]any)
		if !reflect.DeepEqual(tls["alpn"], []string{"h3"}) {
			t.Fatalf("alpn = %v, want h3", tls["alpn"])
		}
	})

	t.Run("headers that are not a JSON object of strings refuse the link", func(t *testing.T) {
		for _, headers := range []string{"not-json", "null", `{"X-A":1}`, `["X-A"]`} {
			if res, err := ParseLink("masque://203.0.113.9:8443?headers=" + v2rayNGEscape(headers)); err == nil {
				t.Fatalf("headers %s imported as %v, want an error", headers, res.Outbound)
			}
		}
	})
}
