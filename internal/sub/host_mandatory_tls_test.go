package sub

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Hysteria and MASQUE have no form without TLS. A host with security "none" keeps the inbound's in
// the link, and a JSON client without the server name and the pin could not connect.
func TestJSONKeepsTLSOfProtocolsThatCannotDropIt(t *testing.T) {
	for protocol, settings := range map[model.Protocol]string{
		model.Hysteria: `{"version":2,"clients":[{"auth":"hyauth","email":"user"}]}`,
		model.MASQUE:   `{"clients":[{"email":"user","password":"pw"}],"address":["10.14.0.1/24"]}`,
	} {
		t.Run(string(protocol), func(t *testing.T) {
			outbound := func(forceTls string) (stream map[string]any, remark string) {
				t.Helper()
				inbound := &model.Inbound{
					Listen: "203.0.113.1", Port: 443, Protocol: protocol, Remark: "in", Settings: settings,
					StreamSettings: `{"network":"` + string(protocol) + `","security":"tls",
						"tlsSettings":{"serverName":"in.example.test","alpn":["h3"],"settings":{"fingerprint":"chrome","pinnedPeerCertSha256":["` + pinHexA + `"]}},
						"externalProxy":[{"dest":"host.example.test","port":8443,"isHost":true,"forceTls":"` + forceTls + `"}]}`,
				}
				client := model.Client{Email: "user", Auth: "hyauth", Password: "pw"}
				svc := NewSubService("{{SECURITY}}")
				svc.subscriptionBody = true
				configs := NewSubJsonService("", "", "", "", nil).getConfig(svc, inbound, client, "sub.example.test")
				if len(configs) != 1 {
					t.Fatalf("got %d configs, want one", len(configs))
				}
				var config struct {
					Remarks   string `json:"remarks"`
					Outbounds []struct {
						StreamSettings map[string]any `json:"streamSettings"`
					} `json:"outbounds"`
				}
				if err := json.Unmarshal(configs[0], &config); err != nil {
					t.Fatal(err)
				}
				return config.Outbounds[0].StreamSettings, config.Remarks
			}

			want, wantRemark := outbound("same")
			if tls, _ := want["tlsSettings"].(map[string]any); tls["serverName"] != "in.example.test" {
				t.Fatalf("seed: tlsSettings = %v, want the inbound's", want["tlsSettings"])
			}
			if got, remark := outbound("none"); !reflect.DeepEqual(got, want) || remark != wantRemark {
				t.Errorf("host without TLS: stream %v remark %q\nwant %v %q", got, remark, want, wantRemark)
			}
		})
	}
}
