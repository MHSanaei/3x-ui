package sub

import (
	"net/url"
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A Host in front of a Hysteria2 inbound can have its own certificate, hop range and obfuscation;
// its link has to carry those, and the inbound's own only where the Host sets nothing. pinSHA256 is hex.
func TestHysteriaLinkCarriesHostOverrides(t *testing.T) {
	inbound := func(host string) *model.Inbound {
		return &model.Inbound{
			Listen: "203.0.113.1", Port: 443, Protocol: model.Hysteria, Remark: "hy",
			Settings: `{"version":2,"clients":[{"auth":"hyauth","email":"user"}]}`,
			StreamSettings: `{"network":"hysteria","security":"tls",
				"tlsSettings":{"serverName":"in.example.test","alpn":["h3"],"settings":{
					"fingerprint":"chrome","echConfigList":"AAAA","verifyPeerCertByName":"incert.example.test","pinnedPeerCertSha256":["` + pinHexA + `"]}},
				"finalmask":{"udp":[{"type":"udphop","settings":{"mode":"intervalRemote","remotePorts":"20000-30000"}}]},
				"externalProxy":[{"dest":"host.example.test","port":8443,"isHost":true` + host + `}]}`,
		}
	}
	cases := []struct {
		name, host string
		want       map[string]string
	}{
		{"nothing set", "", map[string]string{
			"security": "tls", "sni": "in.example.test", "alpn": "h3", "fp": "chrome", "ech": "AAAA",
			"vcn": "incert.example.test", "pinSHA256": pinHexA, "mport": "20000-30000",
		}},
		{
			"everything set",
			`,"sni":"hostsni.example.test","alpn":["h3","h2"],"fingerprint":"safari","echConfigList":"BBBB","verifyPeerCertByName":"hostcert.example.test",
			"pinnedPeerCertSha256":["yEfdI5XQl4wHgLggHEsomosoFZfUfCdfLXfT+W2N6cQ="],"allowInsecure":true,
			"finalMask":"{\"udp\":[{\"type\":\"salamander\",\"settings\":{\"password\":\"obfs\"}}],\"quicParams\":{\"udpHop\":{\"ports\":\"40000-50000\"}}}"`,
			map[string]string{
				"security": "tls", "sni": "hostsni.example.test", "alpn": "h3,h2", "fp": "safari", "ech": "BBBB",
				"vcn": "hostcert.example.test", "pinSHA256": "c847dd2395d0978c0780b8201c4b289a8b281597d47c275f2d77d3f96d8de9c4", "insecure": "1", "mport": "40000-50000",
				"obfs": "salamander", "obfs-password": "obfs",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			link := (&SubService{}).genHysteriaLink(inbound(tc.host), "user")
			u, err := url.Parse(link)
			if err != nil || u.Host != "host.example.test:8443" {
				t.Fatalf("link %q does not point at the host: %v", link, err)
			}
			got := map[string]string{}
			for key := range u.Query() {
				got[key] = u.Query().Get(key)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("link params = %v\nwant %v", got, tc.want)
			}
		})
	}
}
