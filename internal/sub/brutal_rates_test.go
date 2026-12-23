package sub

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func quicParamsJSON(t *testing.T, finalmask any) string {
	t.Helper()
	fm, _ := finalmask.(map[string]any)
	out, err := json.Marshal(fm["quicParams"])
	if err != nil {
		t.Fatalf("marshal quicParams: %v", err)
	}
	return string(out)
}

func hysteriaJSONQuicParams(t *testing.T, stream string) string {
	t.Helper()
	inbound := &model.Inbound{
		Listen: "203.0.113.1", Port: 443, Protocol: model.Hysteria, Remark: "hy",
		Settings:       `{"version":2,"clients":[{"email":"user","auth":"a"}]}`,
		StreamSettings: `{"network":"hysteria","security":"tls","tlsSettings":{"serverName":"hy.example.test","alpn":["h3"]},` + stream + `}`,
	}
	got, _ := jsonSubStream(t, inbound, model.Client{Email: "user", Auth: "a"})
	return quicParamsJSON(t, got["finalmask"])
}

// Each end of a QUIC connection sends at its own brutalUp and tells the other its brutalDown, so a
// client that is handed the listener's two rates runs both directions at the lower one.
func TestClientsGetTheBrutalRatesOfTheOtherEnd(t *testing.T) {
	for _, tc := range []struct {
		name, listener, want string
	}{
		{
			"negotiated rates trade places",
			`{"congestion":"brutal","brutalUp":"100 mbps","brutalDown":"20 mbps"}`,
			`{"brutalDown":"100 mbps","brutalUp":"20 mbps","congestion":"brutal"}`,
		},
		{
			"a forced rate trades places too",
			`{"congestion":"force-brutal","brutalUp":"100 mbps","brutalDown":"20 mbps"}`,
			`{"brutalDown":"100 mbps","brutalUp":"20 mbps","congestion":"force-brutal"}`,
		},
		{
			"the core refuses force-brutal on a client that has no rate to send at",
			`{"congestion":"force-brutal","brutalUp":"100 mbps"}`,
			`{"brutalDown":"100 mbps"}`,
		},
		{
			"a rate of zero is no rate",
			`{"congestion":"force-brutal","brutalUp":"100 mbps","brutalDown":"0 mbps"}`,
			`{"brutalDown":"100 mbps","brutalUp":"0 mbps"}`,
		},
		{
			"keys in the spelling the core also reads",
			`{"BrutalUp":"100 mbps","brutaldown":"20 mbps"}`,
			`{"brutalDown":"100 mbps","brutalUp":"20 mbps"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hysteriaJSONQuicParams(t, `"hysteriaSettings":{"version":2},"finalmask":{"quicParams":`+tc.listener+`}`); got != tc.want {
				t.Errorf("JSON quicParams = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestBrutalRatesAreMirroredWhereverAnInboundMaskReachesAClient(t *testing.T) {
	const (
		listener = `{"congestion":"force-brutal","brutalUp":"100 mbps","brutalDown":"20 mbps"}`
		want     = `{"brutalDown":"100 mbps","brutalUp":"20 mbps","congestion":"force-brutal"}`
		xhttp    = `{"network":"xhttp","security":"tls","tlsSettings":{"serverName":"a.example.test","alpn":["h3"]},
			"xhttpSettings":{"path":"/x"},"finalmask":{"quicParams":` + listener + `}}`
		uuid = "11111111-2222-4333-8444-555555555555"
	)
	fmQuicParams := func(t *testing.T, fm any) string {
		t.Helper()
		var finalmask map[string]any
		text, _ := fm.(string)
		if err := json.Unmarshal([]byte(text), &finalmask); err != nil {
			t.Fatalf("fm %q: %v", text, err)
		}
		return quicParamsJSON(t, finalmask)
	}

	t.Run("link parameter", func(t *testing.T) {
		inbound := &model.Inbound{
			Listen: "203.0.113.1", Port: 443, Protocol: model.VLESS, Remark: "r", StreamSettings: xhttp,
			Settings: `{"encryption":"none","clients":[{"id":"` + uuid + `","email":"user"}]}`,
		}
		link := (&SubService{}).genVlessLink(inbound, "user")
		if got := fmQuicParams(t, decodedLinkQuery(t, link, "vless").Get("fm")); got != want {
			t.Errorf("fm quicParams = %s, want %s", got, want)
		}
	})
	t.Run("VMess link object", func(t *testing.T) {
		inbound := &model.Inbound{
			Listen: "203.0.113.1", Port: 443, Protocol: model.VMESS, Remark: "r", StreamSettings: xhttp,
			Settings: `{"clients":[{"id":"` + uuid + `","email":"user"}]}`,
		}
		link := (&SubService{}).genVmessLink(inbound, "user")
		if got := fmQuicParams(t, vmessLinkObject(t, strings.Split(link, "\n")[0])["fm"]); got != want {
			t.Errorf("fm quicParams = %s, want %s", got, want)
		}
	})
	t.Run("mask stored inside hysteriaSettings", func(t *testing.T) {
		if got := hysteriaJSONQuicParams(t, `"hysteriaSettings":{"version":2,"finalmask":{"quicParams":`+listener+`}}`); got != want {
			t.Errorf("JSON quicParams = %s, want %s", got, want)
		}
	})
}

// The global JSON mask and a Host's mask are written for the client, so their rates already are the
// client's own.
func TestMasksWrittenForTheClientKeepTheirBrutalRates(t *testing.T) {
	const clientMask = `{"quicParams":{"brutalDown":"60 mbps","brutalUp":"30 mbps","congestion":"force-brutal"}}`
	const want = `{"brutalDown":"60 mbps","brutalUp":"30 mbps","congestion":"force-brutal"}`
	const xhttp = `{"network":"xhttp","security":"tls","tlsSettings":{"serverName":"a.example.test","alpn":["h3"]},"xhttpSettings":{"path":"/x"}}`

	t.Run("global JSON mask", func(t *testing.T) {
		stream := NewSubJsonService("", "", clientMask, "", nil).streamData(xhttp, "")
		if got := quicParamsJSON(t, stream["finalmask"]); got != want {
			t.Errorf("JSON quicParams = %s, want %s", got, want)
		}
	})
	t.Run("host mask", func(t *testing.T) {
		seedSubDB(t)
		ib := seedSubInbound(t, "s1", "brutal", 4461, 1, xhttp)
		seedHost(t, &model.Host{InboundId: ib.Id, Remark: "H", Address: "h.cdn.example", Port: 8446, FinalMask: clientMask})

		links, _, _, _, err := NewSubService("").GetSubs("s1", "req.example.com")
		if err != nil || len(links) == 0 {
			t.Fatalf("GetSubs = %v, %v", links, err)
		}
		var linkMask map[string]any
		fm := linkQuery(t, strings.Split(links[0], "\n")[0]).Get("fm")
		if err := json.Unmarshal([]byte(fm), &linkMask); err != nil {
			t.Fatalf("fm %q: %v", fm, err)
		}
		if got := quicParamsJSON(t, linkMask); got != want {
			t.Errorf("fm quicParams = %s, want %s", got, want)
		}

		out, _, err := NewSubJsonService("", "", "", "", NewSubService("")).GetJson("s1", "req.example.com", false)
		if err != nil {
			t.Fatalf("GetJson: %v", err)
		}
		var config map[string]any
		if err := json.Unmarshal([]byte(out), &config); err != nil {
			t.Fatalf("unmarshal JSON subscription: %v", err)
		}
		if got := quicParamsJSON(t, proxyStreamSettings(t, config)["finalmask"]); got != want {
			t.Errorf("JSON quicParams = %s, want %s", got, want)
		}
	})
}
