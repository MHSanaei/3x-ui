package streamcompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/xtls/xray-core/infra/conf"
)

// coreLoads builds a stream through the loader the core runs at startup.
func coreLoads(t *testing.T, stream map[string]any) error {
	t.Helper()
	raw, err := json.Marshal(stream)
	if err != nil {
		t.Fatalf("marshal stream: %v", err)
	}
	config := new(conf.StreamConfig)
	if err := json.Unmarshal(raw, config); err != nil {
		return err
	}
	_, err = config.Build()
	return err
}

const realityPublicKey = "jNXHt1yRo0vDuchQlIP6Z0ZvjT3KtzVI-T4E7RoLJS0"

func TestReplaceRefusedValues(t *testing.T) {
	const brutal, postSize = `"brutal" is for Hysteria`, "`scMaxEachPostBytes` must be greater than 0"
	const insecure, fingerprint = `The feature "allowInsecure" has been removed`, `invalid "fingerprint"`
	tests := []struct{ name, stream, refusal, want string }{
		{
			"brutal on xhttp",
			`{"network":"xhttp","finalmask":{"quicParams":{"congestion":"Brutal","brutalUp":"60 mbps"}}}`, brutal,
			`{"finalmask":{"quicParams":{"brutalUp":"60 mbps","congestion":"bbr"}},"network":"xhttp"}`,
		},
		{
			"brutal under the method alias",
			`{"network":"tcp","method":"splithttp","finalmask":{"quicParams":{"congestion":"brutal"}}}`, brutal,
			`{"finalmask":{"quicParams":{"congestion":"bbr"}},"method":"splithttp","network":"tcp"}`,
		},
		{
			"brutal in an xdns resolver",
			`{"network":"kcp","finalmask":{"udp":[{"type":"xdns","settings":{"domains":[{"names":["t.test"]}],"resolvers":[{"addrs":["https://dns.test/dns-query"],"quicConfig":{"congestion":"brutal"}}]}}]}}`, brutal,
			`{"finalmask":{"udp":[{"settings":{"domains":[{"names":["t.test"]}],"resolvers":[{"addrs":["https://dns.test/dns-query"],"quicConfig":{"congestion":"bbr"}}]},"type":"xdns"}]},"network":"kcp"}`,
		},
		{
			"post range from 0", `{"network":"xhttp","xhttpSettings":{"scMaxEachPostBytes":"0-1000000"}}`, postSize,
			`{"network":"xhttp","xhttpSettings":{"scMaxEachPostBytes":"1-1000000"}}`,
		},
		{
			"negative post size falls back to the core's default", `{"network":"xhttp","xhttpSettings":{"scMaxEachPostBytes":-1}}`, postSize,
			`{"network":"xhttp","xhttpSettings":{}}`,
		},
		{
			"download stream in extra",
			`{"network":"xhttp","xhttpSettings":{"extra":{"scMaxEachPostBytes":"-5-10","downloadSettings":{"network":"xhttp","address":"a.test","port":443,"finalmask":{"quicParams":{"congestion":"brutal"}}}}}}`, "",
			`{"network":"xhttp","xhttpSettings":{"extra":{"downloadSettings":{"address":"a.test","finalmask":{"quicParams":{"congestion":"bbr"}},"network":"xhttp","port":443},"scMaxEachPostBytes":"1-10"}}}`,
		},
		{
			"allowInsecure in a realm mask",
			`{"network":"hysteria","finalmask":{"udp":[{"type":"realm","settings":{"url":"realm://t@a.test/r","stunServers":["s.test:3478"],"tlsConfig":{"serverName":"a.test","allowInsecure":true}}}]}}`, insecure,
			`{"finalmask":{"udp":[{"settings":{"stunServers":["s.test:3478"],"tlsConfig":{"serverName":"a.test"},"url":"realm://t@a.test/r"},"type":"realm"}]},"network":"hysteria"}`,
		},
		{
			"allowInsecure in an xdns resolver",
			`{"network":"kcp","finalmask":{"udp":[{"type":"xdns","settings":{"domains":[{"names":["t.test"]}],"resolvers":[{"addrs":["https://dns.test/dns-query"],"tlsConfig":{"allowInsecure":true}}]}}]}}`, insecure,
			`{"finalmask":{"udp":[{"settings":{"domains":[{"names":["t.test"]}],"resolvers":[{"addrs":["https://dns.test/dns-query"],"tlsConfig":{}}]},"type":"xdns"}]},"network":"kcp"}`,
		},
		{
			"force-brutal on XDRIVE over h3",
			`{"network":"xdrive","security":"tls","tlsSettings":{"alpn":["h3"]},"finalmask":{"quicParams":{"congestion":"force-brutal","brutalUp":"60 mbps"}}}`, "XDRIVE: brutal is for Hysteria",
			`{"finalmask":{"quicParams":{"brutalUp":"60 mbps","congestion":"bbr"}},"network":"xdrive","security":"tls","tlsSettings":{"alpn":["h3"]}}`,
		},
		{
			"a UDP mask Google Drive cannot undo",
			`{"network":"xdrive","security":"tls","tlsSettings":{"alpn":["h3"]},"xdriveSettings":{"service":"google-drive","remoteFolder":"f","secrets":["a","b","c"]},"finalmask":{"udp":[{"type":"salamander","settings":{"password":"secret"}},{"type":"noise","settings":{"reset":"1","noise":[{"rand":"1-3"}]}}]}}`, `the only "udp" mask that works is "noise"`,
			`{"finalmask":{"udp":[{"settings":{"noise":[{"rand":"1-3"}],"reset":"1"},"type":"noise"}]},"network":"xdrive","security":"tls","tlsSettings":{"alpn":["h3"]},"xdriveSettings":{"remoteFolder":"f","secrets":["a","b","c"],"service":"google-drive"}}`,
		},
		{
			"a REALITY client without uTLS",
			`{"network":"tcp","security":"reality","realitySettings":{"fingerprint":"Unsafe","publicKey":"` + realityPublicKey + `","serverName":"a.test"}}`, fingerprint,
			`{"network":"tcp","realitySettings":{"fingerprint":"chrome","publicKey":"` + realityPublicKey + `","serverName":"a.test"},"security":"reality"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stream map[string]any
			if err := json.Unmarshal([]byte(tt.stream), &stream); err != nil {
				t.Fatal(err)
			}
			if err := coreLoads(t, stream); err == nil || !strings.Contains(err.Error(), tt.refusal) {
				t.Fatalf("the core loads the raw stream with %v, want a refusal about %q", err, tt.refusal)
			}
			if !ReplaceRefusedValues(stream) {
				t.Fatal("ReplaceRefusedValues reported no change")
			}
			if got, _ := json.Marshal(stream); string(got) != tt.want {
				t.Fatalf("stream\n got: %s\nwant: %s", got, tt.want)
			}
			if err := coreLoads(t, stream); err != nil {
				t.Fatalf("the core still refuses the rewritten stream: %v", err)
			}
		})
	}
}

// The core never reads an inbound's client half; it leaves in links and JSON subscriptions.
func TestReplaceRefusedValuesFixesTheClientHalfOfARealityInbound(t *testing.T) {
	stream := map[string]any{
		"network": "tcp", "security": "reality",
		"realitySettings": map[string]any{"settings": map[string]any{"fingerprint": "unsafe", "publicKey": realityPublicKey}},
	}
	if !ReplaceRefusedValues(stream) {
		t.Fatal("ReplaceRefusedValues reported no change")
	}
	client := stream["realitySettings"].(map[string]any)["settings"].(map[string]any)
	if client["fingerprint"] != "chrome" {
		t.Fatalf("client fingerprint = %v, want chrome", client["fingerprint"])
	}
}

// Every value the core still takes must stay as the admin wrote it.
func TestReplaceRefusedValuesLeavesValidStreamsAlone(t *testing.T) {
	for _, raw := range []string{
		`{"network":"xhttp","finalmask":{"quicParams":{"congestion":"force-brutal","brutalUp":"60 mbps"}},"xhttpSettings":{"scMaxEachPostBytes":"500000-1000000"}}`,
		`{"network":"xhttp","xhttpSettings":{"scMaxEachPostBytes":0}}`,
		`{"network":"hysteria","security":"tls","tlsSettings":{"alpn":["h3"]},"hysteriaSettings":{"version":2,"auth":"a"},"finalmask":{"quicParams":{"congestion":"brutal","brutalUp":"60 mbps"}}}`,
		`{"network":"xdrive","security":"tls","tlsSettings":{"alpn":["h2"]},"finalmask":{"quicParams":{"congestion":"force-brutal","brutalUp":"60 mbps"},"udp":[{"type":"salamander","settings":{"password":"secret"}}]}}`,
		`{"network":"tcp","security":"tls","tlsSettings":{"fingerprint":"unsafe","cipherSuites":"TLS_AES_128_GCM_SHA256"}}`,
		`{"network":"tcp","security":"reality","realitySettings":{"fingerprint":"hellochrome_133","publicKey":"` + realityPublicKey + `"}}`,
		`{"network":"hysteria","finalmask":{"udp":[{"type":"realm","settings":{"url":"realm://t@a.test/r","stunServers":["s.test:3478"],"tlsConfig":{"allowInsecure":false}}}]}}`,
	} {
		var stream map[string]any
		if err := json.Unmarshal([]byte(raw), &stream); err != nil {
			t.Fatal(err)
		}
		if err := coreLoads(t, stream); err != nil {
			t.Fatalf("the core refuses %s: %v", raw, err)
		}
		if ReplaceRefusedValues(stream) {
			t.Errorf("ReplaceRefusedValues rewrote a stream the core loads: %s", raw)
		}
	}
}
