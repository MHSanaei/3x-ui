package service

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

func TestValidateXhttpDownload(t *testing.T) {
	const valid = `{"network":"xhttp","xhttpSettings":{"mode":"packet-up","extra":{"downloadSettings":{"network":"xhttp","address":"down.test","port":443,"security":"reality","realitySettings":{"password":"AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE","shortId":"abcd"}}}}}`
	for _, tc := range []struct{ from, to, field string }{
		{"packet-up", "packet-up", ""},
		{"packet-up", "stream-one", "stream-one"},
		{`"network":"xhttp","address"`, `"network":"tcp","address"`, "network"},
		{"AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE", "abc", "password"},
		{"abcd", "f", "shortId"},
		{`"shortId":"abcd"`, `"shortId":"abcd","fingerprint":"Chrome"`, ""},
		{`"shortId":"abcd"`, `"shortId":"abcd","fingerprint":"chorme"`, "fingerprint"},
		{`"shortId":"abcd"`, `"shortId":"abcd","fingerprint":"unsafe"`, "fingerprint"},
		{`"security":"reality","realitySettings"`, `"security":"tls","tlsSettings":{"fingerprint":"chorme"},"realitySettings"`, "fingerprint"},
		{`"security":"reality","realitySettings"`, `"security":"tls","tlsSettings":{"fingerprint":"firefox"},"realitySettings"`, ""},
	} {
		err := validateXhttpDownload(strings.Replace(valid, tc.from, tc.to, 1))
		if tc.field == "" && err != nil || tc.field != "" && (err == nil || !strings.Contains(err.Error(), tc.field)) {
			t.Fatalf("%s: %v", tc.to, err)
		}
	}
}

// The core parses h2Params only when the listener starts, where a bad value stops every inbound.
func TestInboundBuildInputRefusesH2ParamsTheCoreCannotParse(t *testing.T) {
	stream := func(xhttp string) string {
		return `{"network":"xhttp","security":"none","xhttpSettings":{"path":"/x",` + xhttp + `}}`
	}
	for _, tc := range []struct {
		name, xhttp string
		refused     bool
	}{
		{"numbers", `"h2Params":{"MaxReadFrameSize":16384,"MaxConcurrentStreams":512}`, false},
		{"none", `"mode":"auto"`, false},
		{"a quoted number", `"h2Params":{"MaxReadFrameSize":"16384"}`, true},
		{"a fraction", `"h2Params":{"MaxReadFrameSize":16384.5}`, true},
		{"a duration written as text", `"h2Params":{"PingTimeout":"15s"}`, true},
		{"not an object", `"h2Params":[16384]`, true},
		{"the copy inside extra, which replaces the outer one", `"h2Params":{"MaxReadFrameSize":16384},"extra":{"h2Params":{"MaxReadFrameSize":"16384"}}`, true},
		{"a key the core reads in any letter case", `"H2Params":{"PingTimeout":"15s"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := 1
			err := validateInboundBuildInput(&model.Inbound{Protocol: model.VLESS, NodeID: &node, StreamSettings: stream(tc.xhttp)})
			if !tc.refused {
				if err != nil {
					t.Fatalf("refused a value the core parses: %v", err)
				}
				return
			}
			if reason := wirecodec.InboundConfigReason(err); reason != wirecodec.InboundValidationFailed {
				t.Fatalf("err = %v with reason %q, want %q", err, reason, wirecodec.InboundValidationFailed)
			}
			if !strings.Contains(err.Error(), "h2Params") {
				t.Fatalf("err = %v, want it to name h2Params", err)
			}
		})
	}
}

// An h3-only listener never reads h2Params, so what it holds there cannot stop the core.
func TestInboundBuildInputLeavesH2ParamsOfAnH3OnlyListenerAlone(t *testing.T) {
	const junk = `"xhttpSettings":{"path":"/x","h2Params":{"MaxReadFrameSize":"16384"}}`
	for _, tc := range []struct {
		name, security string
		refused        bool
	}{
		{"h3 only", `"security":"tls","tlsSettings":{"alpn":["h3"]}`, false},
		{"h3 beside h2", `"security":"tls","tlsSettings":{"alpn":["h3","h2"]}`, true},
		{"reality, which has no ALPN of its own", `"security":"reality","tlsSettings":{"alpn":["h3"]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := 1
			err := validateInboundBuildInput(&model.Inbound{
				Protocol: model.VLESS, NodeID: &node,
				StreamSettings: `{"network":"xhttp",` + tc.security + `,` + junk + `}`,
			})
			if refused := wirecodec.InboundConfigReason(err) == wirecodec.InboundValidationFailed && err != nil; refused != tc.refused {
				t.Fatalf("refused = %t (%v), want %t", refused, err, tc.refused)
			}
		})
	}
}

// The listener matches a download GET against its own session and padding rules, so a leg
// saved before the inbound's rules changed must not keep the old ones.
func TestNormalizeStreamSettingsSyncsXhttpDownloadRequestShape(t *testing.T) {
	inbound := &model.Inbound{Protocol: model.VLESS, StreamSettings: `{"network":"xhttp","xhttpSettings":{
		"path":"/up","sessionIDPlacement":"query","sessionIDKey":"sid","xPaddingBytes":"100-200",
		"downloadSettings":{"network":"xhttp","address":"down.test","port":443,"security":"tls",
			"xhttpSettings":{"path":"/down","host":"cdn.test","sessionIDPlacement":"path","seqKey":"stale"}}}}`}
	(&InboundService{}).normalizeStreamSettings(inbound)

	var stream struct {
		XhttpSettings struct {
			DownloadSettings struct {
				XhttpSettings map[string]any `json:"xhttpSettings"`
			} `json:"downloadSettings"`
		} `json:"xhttpSettings"`
	}
	if err := json.Unmarshal([]byte(inbound.StreamSettings), &stream); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"path": "/down", "host": "cdn.test",
		"sessionIDPlacement": "query", "sessionIDKey": "sid", "xPaddingBytes": "100-200",
	}
	if got := stream.XhttpSettings.DownloadSettings.XhttpSettings; !reflect.DeepEqual(got, want) {
		t.Fatalf("download leg xhttpSettings = %v, want %v", got, want)
	}
}

// Values xray-core 26.12.22 (#7564) refuses stop every inbound, so the build heals the rows and
// templates that reached it past the seeder and the save path, and a save stores them healed.
func TestRefusedXhttpValuesNeverReachTheCore(t *testing.T) {
	const legacy = `{"network":"xhttp","security":"none","finalmask":{"quicParams":{"congestion":"brutal"}},"xhttpSettings":{"path":"/x","scMaxEachPostBytes":"0-1000000"}}`
	const healed = `{"finalmask":{"quicParams":{"congestion":"bbr"}},"network":"xhttp","security":"none","xhttpSettings":{"path":"/x","scMaxEachPostBytes":"1-1000000"}}`
	compact := func(raw []byte) string {
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		out, _ := json.Marshal(decoded)
		return string(out)
	}

	setupConflictDB(t)
	seedInboundConflict(t, "row", "127.0.0.1", 45302, model.VLESS, legacy, `{"clients":[],"decryption":"none"}`)
	template := `{"inbounds":[{"tag":"template-in","listen":"127.0.0.1","port":45303,"protocol":"vless","settings":{"clients":[],"decryption":"none"},"streamSettings":` + legacy + `}],
		"outbounds":[{"protocol":"vless","tag":"template-out","settings":{"address":"10.0.0.4","port":443,"id":"c9f0c2d0-0000-4000-8000-000000000000","encryption":"none"},"streamSettings":` + legacy + `}]}`
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatalf("seed template: %v", err)
	}
	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}
	got := map[string]string{}
	for _, inbound := range cfg.InboundConfigs {
		if inbound.Tag == "row" || inbound.Tag == "template-in" {
			got[inbound.Tag] = compact(inbound.StreamSettings)
		}
	}
	var outbounds []struct {
		Tag            string          `json:"tag"`
		StreamSettings json.RawMessage `json:"streamSettings"`
	}
	if err := json.Unmarshal(cfg.OutboundConfigs, &outbounds); err != nil {
		t.Fatalf("decode outbounds: %v", err)
	}
	for _, outbound := range outbounds {
		if outbound.Tag == "template-out" {
			got[outbound.Tag] = compact(outbound.StreamSettings)
		}
	}
	posted := &model.Inbound{Protocol: model.VLESS, StreamSettings: legacy}
	(&InboundService{}).normalizeStreamSettings(posted)
	got["saved"] = compact([]byte(posted.StreamSettings))

	want := map[string]string{"row": healed, "template-in": healed, "template-out": healed, "saved": healed}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("streams\n got: %v\nwant: %v", got, want)
	}
}
