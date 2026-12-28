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

func TestReplaceRefusedValues(t *testing.T) {
	const brutal, postSize = `"brutal" is for Hysteria`, "`scMaxEachPostBytes` must be greater than 0"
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

// Every value the core still takes must stay as the admin wrote it.
func TestReplaceRefusedValuesLeavesValidStreamsAlone(t *testing.T) {
	for _, raw := range []string{
		`{"network":"xhttp","finalmask":{"quicParams":{"congestion":"force-brutal","brutalUp":"60 mbps"}},"xhttpSettings":{"scMaxEachPostBytes":"500000-1000000"}}`,
		`{"network":"xhttp","xhttpSettings":{"scMaxEachPostBytes":0}}`,
		`{"network":"hysteria","security":"tls","tlsSettings":{"alpn":["h3"]},"hysteriaSettings":{"version":2,"auth":"a"},"finalmask":{"quicParams":{"congestion":"brutal","brutalUp":"60 mbps"}}}`,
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
