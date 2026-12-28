package sub

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/xtls/xray-core/infra/conf"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	masqueLinkEmail    = "ivy@example.test"
	masqueLinkPassword = "p?w>~ ivy"
	masqueLinkPath     = "/.well-known/masque/ip/*/*/"
)

func masqueLinkInbound(alpn, externalProxy string) *model.Inbound {
	return &model.Inbound{
		Listen: "203.0.113.9", Port: 8443, Protocol: model.MASQUE, Remark: "masque",
		Settings: `{"clients":[{"email":"` + masqueLinkEmail + `","password":"` + masqueLinkPassword + `"}],"address":["10.14.0.1/24"]}`,
		StreamSettings: `{"network":"masque","security":"tls",
			"masqueSettings":{"path":"` + masqueLinkPath + `"},
			"tlsSettings":{"serverName":"masque.example.test","alpn":` + alpn + `,
				"certificates":[{"certificateFile":"/etc/ssl/m.crt","keyFile":"/etc/ssl/m.key"}],
				"settings":{"fingerprint":"chrome"}}` + externalProxy + `}`,
	}
}

// v2rayNGQuery decodes a query the way v2rayNG's importer does: a "+" stays a plus.
func v2rayNGQuery(t *testing.T, link string) map[string]string {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		t.Fatalf("link does not parse: %v\n%s", err, link)
	}
	query := map[string]string{}
	for pair := range strings.SplitSeq(u.RawQuery, "&") {
		key, value, _ := strings.Cut(pair, "=")
		decoded, err := url.PathUnescape(value)
		if err != nil {
			t.Fatalf("query value %q does not decode: %v", value, err)
		}
		query[key] = decoded
	}
	return query
}

// v2rayNG reads the userinfo as a WARP private key and builds the outbound from the query
// alone, so the headers param has to log in exactly as the JSON subscription's user/pass.
func TestMasqueLinkLogsInLikeTheJSONSubscription(t *testing.T) {
	link := (&SubService{}).GetLink(masqueLinkInbound(`["h3","h2"]`, ""), masqueLinkEmail)

	const want = "masque://203.0.113.9:8443?alpn=h3&fp=chrome" +
		"&headers=%7B%22Authorization%22%3A%22Basic%20aXZ5QGV4YW1wbGUudGVzdDpwP3c%2BfiBpdnk%3D%22%7D" +
		"&path=%2F.well-known%2Fmasque%2Fip%2F%2A%2F%2A%2F&security=tls&sni=masque.example.test&type=masque" +
		"#masque-ivy%40example.test"
	if link != want {
		t.Fatalf("masque link\n got: %s\nwant: %s", link, want)
	}

	query := v2rayNGQuery(t, link)
	var headers map[string]string
	if err := json.Unmarshal([]byte(query["headers"]), &headers); err != nil {
		t.Fatalf("headers param %q is not a JSON object of strings: %v", query["headers"], err)
	}
	fromLink, err := (&conf.MasqueConfig{Path: query["path"], Headers: headers}).Build()
	if err != nil {
		t.Fatalf("the core refuses the link's transport: %v", err)
	}
	fromSubscription, err := (&conf.MasqueConfig{Path: masqueLinkPath, User: masqueLinkEmail, Pass: masqueLinkPassword}).Build()
	if err != nil {
		t.Fatalf("the core refuses the subscription's transport: %v", err)
	}
	if !proto.Equal(fromLink, fromSubscription) {
		t.Fatalf("the link dials differently from the JSON subscription\n link: %v\n json: %v", fromLink, fromSubscription)
	}
}

// v2rayNG drops a masque link whose alpn is not exactly h2 or h3, and the core dials
// HTTP/2 only when h2 is offered without h3.
func TestMasqueLinkNamesTheOneProtocolTheClientDials(t *testing.T) {
	tests := []struct{ name, serverALPN, want string }{
		{"both listeners prefer HTTP/3", `["h3","h2"]`, "h3"},
		{"an HTTP/2-only listener", `["h2","http/1.1"]`, "h2"},
		{"no ALPN serves HTTP/3", `[]`, "h3"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			link := (&SubService{}).GetLink(masqueLinkInbound(tc.serverALPN, ""), masqueLinkEmail)
			if got := v2rayNGQuery(t, link)["alpn"]; got != tc.want {
				t.Fatalf("alpn = %q, want %q\n%s", got, tc.want, link)
			}
		})
	}
}

// MASQUE is TLS-only, so an endpoint's forceTls cannot strip the TLS fields; its own
// address, SNI and ALPN still replace the inbound's.
func TestMasqueLinkFansOutOverEndpoints(t *testing.T) {
	inbound := masqueLinkInbound(`["h3"]`, `,"externalProxy":[
		{"forceTls":"none","dest":"a.example.test","port":443,"remark":"a"},
		{"forceTls":"tls","dest":"b.example.test","port":2053,"remark":"b","sni":"b-sni.example.test","alpn":["h2","http/1.1"]}]`)

	links := strings.Split((&SubService{}).GetLink(inbound, masqueLinkEmail), "\n")
	if len(links) != 2 {
		t.Fatalf("got %d links, want one per endpoint: %q", len(links), links)
	}
	wants := []struct{ prefix, sni, alpn, remark string }{
		{"masque://a.example.test:443?", "masque.example.test", "h3", "#masque-a-ivy%40example.test"},
		{"masque://b.example.test:2053?", "b-sni.example.test", "h2", "#masque-b-ivy%40example.test"},
	}
	for i, want := range wants {
		query := v2rayNGQuery(t, links[i])
		if !strings.HasPrefix(links[i], want.prefix) || !strings.HasSuffix(links[i], want.remark) ||
			query["security"] != "tls" || query["sni"] != want.sni || query["alpn"] != want.alpn {
			t.Fatalf("endpoint %d link = %s\nwant %s… over TLS, sni %s, alpn %s, remark %s",
				i, links[i], want.prefix, want.sni, want.alpn, want.remark)
		}
	}
}
