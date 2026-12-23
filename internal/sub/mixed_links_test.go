package sub

import (
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// A loopback child behind a fallback master is reached through the master, as its share links are.
func TestMixedProxyLinksProjectThroughFallbackMaster(t *testing.T) {
	seedSubDB(t)
	db := database.GetDB()
	master := &model.Inbound{
		UserId: 1, Tag: "master", Enable: true, Listen: "203.0.113.9", Port: 9443,
		Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`,
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	child := &model.Inbound{
		UserId: 1, Tag: "child", Enable: true, Listen: "127.0.0.1", Port: 1080,
		Protocol: model.Mixed, Settings: `{"auth":"password","accounts":[{"user":"u","pass":"p"}]}`,
	}
	for _, inbound := range []*model.Inbound{master, child} {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatalf("seed %s: %v", inbound.Tag, err)
		}
	}
	if err := db.Create(&model.InboundFallback{MasterId: master.Id, ChildId: child.Id}).Error; err != nil {
		t.Fatalf("seed fallback: %v", err)
	}
	s := NewSubService("")
	s.address = "panel.test"

	got := s.mixedProxyLinks(child)

	addresses := []string{}
	for _, endpoint := range got.Endpoints {
		addresses = append(addresses, endpoint.Address)
	}
	if want := []string{"203.0.113.9:9443"}; !reflect.DeepEqual(addresses, want) {
		t.Errorf("addresses = %q, want %q", addresses, want)
	}
}

const mixedTestInboundId = 7

func mixedInbound(settings string) *model.Inbound {
	return &model.Inbound{
		Id: mixedTestInboundId, Protocol: model.Mixed, Port: 1080, Listen: "0.0.0.0",
		ShareAddrStrategy: "custom", ShareAddr: "proxy.test", Settings: settings,
	}
}

// mixedService resolves addresses like a request on panel.test, with the given Hosts of the inbound.
func mixedService(hosts ...*model.Host) *SubService {
	return &SubService{
		address:        "panel.test",
		hostsLoaded:    map[int]bool{mixedTestInboundId: true},
		hostsByInbound: map[int][]*model.Host{mixedTestInboundId: hosts},
	}
}

func TestMixedProxyLinksEncodeCredentials(t *testing.T) {
	got := mixedService().mixedProxyLinks(mixedInbound(
		`{"auth":"password","accounts":[{"user":"a@b","pass":"p/#% &+✓"},{"user":"a:b","pass":"p:q"}]}`))
	const escaped = "a%40b:p%2F%23%25%20%26%2B%E2%9C%93@proxy.test:1080"
	want := service.MixedProxyLinks{
		Accounts: []service.MixedProxyAccount{{Number: 1, User: "a@b", Pass: "p/#% &+✓"}, {Number: 2, User: "a:b", Pass: "p:q"}},
		Endpoints: []service.MixedProxyEndpoint{{Address: "proxy.test:1080", Links: []service.MixedProxyLink{
			{
				Account: 1, Socks5: "socks5://" + escaped, Socks5h: "socks5h://" + escaped, HTTP: "http://" + escaped,
				Telegram: "https://t.me/socks?server=proxy.test&port=1080&user=a%40b&pass=p%2F%23%25%20%26%2B%E2%9C%93",
				Plain:    "proxy.test:1080:a@b:p/#% &+✓",
			},
			{
				Account: 2, Socks5: "socks5://a%3Ab:p%3Aq@proxy.test:1080", Socks5h: "socks5h://a%3Ab:p%3Aq@proxy.test:1080",
				HTTP: "http://a%3Ab:p%3Aq@proxy.test:1080", Telegram: "https://t.me/socks?server=proxy.test&port=1080&user=a%3Ab&pass=p%3Aq",
			},
		}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("links =\n%+v\nwant\n%+v", got, want)
	}
}

// Stored accounts can be malformed; skipping one keeps the numbers of the rest, and an
// anonymous inbound ignores accounts left over from password auth.
func TestMixedProxyLinksAccounts(t *testing.T) {
	accounts := `[{"user":"","pass":"p@ss"},{"user":"bob","pass":""},null,{"user":"alice"},{"user":"carol","pass":"c"}]`
	got := mixedService().mixedProxyLinks(mixedInbound(`{"auth":"password","accounts":` + accounts + `}`))
	wantAccounts := []service.MixedProxyAccount{{Number: 1, User: "", Pass: "p@ss"}, {Number: 2, User: "bob", Pass: ""}, {Number: 5, User: "carol", Pass: "c"}}
	if !reflect.DeepEqual(got.Accounts, wantAccounts) {
		t.Errorf("accounts = %+v, want %+v", got.Accounts, wantAccounts)
	}
	var socks5 []string
	for _, link := range got.Endpoints[0].Links {
		socks5 = append(socks5, link.Socks5)
	}
	if want := []string{"socks5://:p%40ss@proxy.test:1080", "socks5://bob:@proxy.test:1080", "socks5://carol:c@proxy.test:1080"}; !reflect.DeepEqual(socks5, want) {
		t.Errorf("socks5 = %q, want %q", socks5, want)
	}

	anonymous := mixedService().mixedProxyLinks(mixedInbound(`{"auth":"noauth","accounts":` + accounts + `}`))
	want := service.MixedProxyLinks{
		Accounts: []service.MixedProxyAccount{},
		Endpoints: []service.MixedProxyEndpoint{{Address: "proxy.test:1080", Links: []service.MixedProxyLink{{
			Socks5: "socks5://proxy.test:1080", Socks5h: "socks5h://proxy.test:1080", HTTP: "http://proxy.test:1080",
			Telegram: "https://t.me/socks?server=proxy.test&port=1080",
		}}}},
	}
	if !reflect.DeepEqual(anonymous, want) {
		t.Errorf("anonymous links =\n%+v\nwant\n%+v", anonymous, want)
	}
}

func TestMixedProxyLinksBracketIPv6(t *testing.T) {
	for _, addr := range []string{"2001:db8::1", "[2001:db8::1]"} {
		inbound := mixedInbound(`{"auth":"password","accounts":[{"user":"u","pass":"p"}]}`)
		inbound.ShareAddr = addr
		got := mixedService().mixedProxyLinks(inbound).Endpoints
		want := []service.MixedProxyEndpoint{{Address: "[2001:db8::1]:1080", Links: []service.MixedProxyLink{{
			Account: 1, Socks5: "socks5://u:p@[2001:db8::1]:1080", Socks5h: "socks5h://u:p@[2001:db8::1]:1080",
			HTTP: "http://u:p@[2001:db8::1]:1080", Telegram: "https://t.me/socks?server=2001%3Adb8%3A%3A1&port=1080&user=u&pass=p",
		}}}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: endpoints =\n%+v\nwant\n%+v", addr, got, want)
		}
	}
}

// Hosts replace the inbound's address as in its subscription; a closed inbound still lists
// its accounts, without an address to copy.
func TestMixedProxyLinksFollowHosts(t *testing.T) {
	settings := `{"auth":"password","accounts":[{"user":"u","pass":"p"}]}`
	for _, tc := range []struct {
		name  string
		hosts []*model.Host
		want  []string
	}{
		{
			name: "active hosts, missing port inherited",
			hosts: []*model.Host{
				{Id: 1, InboundId: mixedTestInboundId, Address: "proxy.example.com", Port: 8080},
				{Id: 2, InboundId: mixedTestInboundId, Address: "edge.example.com"},
				{Id: 3, InboundId: mixedTestInboundId, Address: "off.example.com", IsDisabled: true},
			},
			want: []string{"proxy.example.com:8080", "edge.example.com:1080"},
		},
		{
			name:  "disabled hosts fall back to the inbound address",
			hosts: []*model.Host{{Id: 1, InboundId: mixedTestInboundId, Address: "off.example.com", IsDisabled: true}},
			want:  []string{"proxy.test:1080"},
		},
		{
			name:  "hosts closed to share links leave no address",
			hosts: []*model.Host{{Id: 1, InboundId: mixedTestInboundId, Address: "json.example.com", ExcludeFromSubTypes: []string{"raw"}}},
			want:  []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mixedService(tc.hosts...).mixedProxyLinks(mixedInbound(settings))
			addresses := []string{}
			for _, endpoint := range got.Endpoints {
				addresses = append(addresses, endpoint.Address)
				if len(endpoint.Links) != 1 || endpoint.Links[0].Socks5 != "socks5://u:p@"+endpoint.Address {
					t.Errorf("%s links = %+v", endpoint.Address, endpoint.Links)
				}
			}
			if !reflect.DeepEqual(addresses, tc.want) {
				t.Errorf("addresses = %q, want %q", addresses, tc.want)
			}
			if want := []service.MixedProxyAccount{{Number: 1, User: "u", Pass: "p"}}; !reflect.DeepEqual(got.Accounts, want) {
				t.Errorf("accounts = %+v, want %+v", got.Accounts, want)
			}
		})
	}
}

// An HTTPS proxy is the only thing a client can use on a Mixed inbound behind TLS: neither the
// SOCKS links nor Telegram's can say that the connection is encrypted.
func TestMixedProxyLinksUnderTLS(t *testing.T) {
	const settings = `{"auth":"password","accounts":[{"user":"u","pass":"p"}]}`
	const tls = `{"network":"tcp","security":"tls","tlsSettings":{}}`
	https := func(address string) []service.MixedProxyLink {
		return []service.MixedProxyLink{{Account: 1, HTTP: "https://u:p@" + address}}
	}
	for _, tc := range []struct {
		name, stream string
		hosts        []*model.Host
		want         []service.MixedProxyEndpoint
	}{
		{"on the inbound", tls, nil, []service.MixedProxyEndpoint{{Address: "proxy.test:1080", Links: https("proxy.test:1080")}}},
		{
			"on a Host in front of it", "",
			[]*model.Host{{Id: 1, InboundId: mixedTestInboundId, Address: "cdn.test", Port: 443, Security: "tls"}},
			[]service.MixedProxyEndpoint{{Address: "cdn.test:443", Links: https("cdn.test:443")}},
		},
		{
			"taken off by a Host", tls,
			[]*model.Host{{Id: 1, InboundId: mixedTestInboundId, Address: "lan.test", Security: "none"}},
			[]service.MixedProxyEndpoint{{Address: "lan.test:1080", Links: []service.MixedProxyLink{{
				Account: 1, Socks5: "socks5://u:p@lan.test:1080", Socks5h: "socks5h://u:p@lan.test:1080", HTTP: "http://u:p@lan.test:1080",
				Telegram: "https://t.me/socks?server=lan.test&port=1080&user=u&pass=p", Plain: "lan.test:1080:u:p",
			}}}},
		},
		{
			"REALITY of a fallback master", `{"security":"reality"}`, nil,
			[]service.MixedProxyEndpoint{{Address: "proxy.test:1080", Links: []service.MixedProxyLink{}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbound := mixedInbound(settings)
			inbound.StreamSettings = tc.stream
			if got := mixedService(tc.hosts...).mixedProxyLinks(inbound).Endpoints; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("endpoints =\n%+v\nwant\n%+v", got, tc.want)
			}
		})
	}
}
