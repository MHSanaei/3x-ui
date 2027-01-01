package sub

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// TestTunnelEndpointsAreTheHostsOfTheClient: the panel built the WireGuard, AmneziaWG and TUIC configs of a
// client from every host of the inbound, also from those its own or its group's host rules leave out.
func TestTunnelEndpointsAreTheHostsOfTheClient(t *testing.T) {
	endpoint := func(dest string, port int) service.TunnelEndpoint {
		return service.TunnelEndpoint{Dest: dest, Port: port}
	}
	const own, groupId = 1, "vip"
	for _, tc := range []struct {
		name     string
		protocol model.Protocol
		hosts    []model.Host
		rules    []int
		grouped  bool
		want     []service.TunnelEndpoint
	}{
		{name: "no host", protocol: model.WireGuard, want: nil},
		{
			name: "every host", protocol: model.AmneziaWG,
			hosts: []model.Host{{Address: "a.example", Port: 443}, {Address: "off.example", IsDisabled: true}, {Address: "b.example"}},
			want:  []service.TunnelEndpoint{endpoint("a.example", 443), endpoint("b.example", 4460)},
		},
		{
			name: "the rules of the client", protocol: model.WireGuard, rules: []int{own},
			hosts: []model.Host{{Address: "own.example"}, {Address: "other.example"}},
			want:  []service.TunnelEndpoint{endpoint("own.example", 4460)},
		},
		{
			name: "the rules of its group", protocol: model.WireGuard, grouped: true,
			hosts: []model.Host{{Address: "other.example"}, {Address: "vip.example", GroupId: groupId}},
			want:  []service.TunnelEndpoint{endpoint("vip.example", 4460)},
		},
		{
			name: "a rule whose host is off", protocol: model.WireGuard, rules: []int{own},
			hosts: []model.Host{{Address: "own.example", IsDisabled: true}, {Address: "other.example"}},
			want:  []service.TunnelEndpoint{},
		},
		{
			name: "no host for this format", protocol: model.WireGuard,
			hosts: []model.Host{{Address: "clash.example", ExcludeFromSubTypes: []string{"raw"}}},
			want:  []service.TunnelEndpoint{},
		},
		{
			name: "TUIC is a Clash profile", protocol: model.TUIC,
			hosts: []model.Host{
				{Address: "raw.example", ExcludeFromSubTypes: []string{"clash"}},
				{Address: "", Port: 443, Remark: "CDN", Sni: "host.sni", Alpn: []string{"h3"}, AllowInsecure: true},
				{Address: "blank.example", Sni: "host.sni", KeepSniBlank: true},
			},
			want: []service.TunnelEndpoint{
				{Dest: "203.0.113.5", Port: 443, Remark: "CDN", Sni: "host.sni", Alpn: []string{"h3"}, AllowInsecure: true},
				{Dest: "blank.example", Port: 4460, KeepSniBlank: true},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedSubDB(t)
			inbound := seedSubInbound(t, "s1", "tun", 4460, 1, `{}`)
			inbound.Protocol = tc.protocol
			for i, host := range tc.hosts {
				host.InboundId, host.SortOrder = inbound.Id, i
				if host.GroupId == "" {
					host.GroupId = fmt.Sprint("g", i)
				}
				seedHost(t, &host)
			}
			client := &model.ClientRecord{Email: "tun@e", SubID: "s1", Enable: true, ClientHostRuleIds: tc.rules}
			if tc.grouped {
				group := seedClientGroup(t, "VIP")
				client.Group = group.Name
				bindHostGroup(t, groupId, group.Id)
			}

			got, err := NewLinkProvider().TunnelEndpointsForClient("panel.example", []*model.Inbound{inbound}, client)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got[inbound.Id], tc.want) {
				t.Errorf("endpoints = %#v, want %#v", got[inbound.Id], tc.want)
			}
		})
	}
}

// TestTunnelEndpointsReportUnreadableRules: a config for a host the rules keep from the client is worse
// than an error.
func TestTunnelEndpointsReportUnreadableRules(t *testing.T) {
	seedSubDB(t)
	inbound := seedSubInbound(t, "s1", "tun", 4460, 1, `{}`)
	inbound.Protocol = model.WireGuard
	seedHost(t, &model.Host{InboundId: inbound.Id, GroupId: "default", Address: "default.example"})
	group := seedClientGroup(t, "VIP")
	bindHostGroup(t, "vip", group.Id)
	failReadsOf(t, "client_groups")

	client := &model.ClientRecord{Email: "tun@e", SubID: "s1", Group: group.Name, Enable: true}
	if got, err := NewLinkProvider().TunnelEndpointsForClient("panel.example", []*model.Inbound{inbound}, client); err == nil {
		t.Errorf("endpoints = %v, want the read error", got)
	}
}

// TestTunnelLinksKeepToTheRulesOfTheRecord: node sync leaves the host rules out of the settings of an
// inbound, so the client's links in the panel and the export listed hosts its subscription does not have.
func TestTunnelLinksKeepToTheRulesOfTheRecord(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("grouped=%v", grouped), func(t *testing.T) {
			seedSubDB(t)
			db := database.GetDB()
			key, public, err := wgutil.GenerateWireguardKeypair()
			if err != nil {
				t.Fatal(err)
			}
			inbound := &model.Inbound{
				Tag: "wg", Enable: true, Listen: "203.0.113.7", Port: 4460, Protocol: model.WireGuard,
				Settings: fmt.Sprintf(`{"secretKey":%q,"clients":[{"email":"tun@e","subId":"s1","enable":true,"privateKey":%q,"publicKey":%q,"allowedIPs":["10.0.0.5/32"]}]}`, key, key, public),
			}
			if err := db.Create(inbound).Error; err != nil {
				t.Fatal(err)
			}
			seedHost(t, &model.Host{InboundId: inbound.Id, GroupId: "other", Address: "other.example"})
			bound := seedHost(t, &model.Host{InboundId: inbound.Id, GroupId: "bound", Address: "bound.example", SortOrder: 1})
			client := &model.ClientRecord{Email: "tun@e", SubID: "s1", Enable: true}
			if grouped {
				group := seedClientGroup(t, "VIP")
				client.Group = group.Name
				bindHostGroup(t, "bound", group.Id)
			} else {
				client.ClientHostRuleIds = []int{bound.Id}
			}
			if err := db.Create(client).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error; err != nil {
				t.Fatal(err)
			}

			provider := NewLinkProvider()
			inSubscription, err := provider.SubLinksForSubId("panel.example", "s1")
			if err != nil {
				t.Fatal(err)
			}
			ofClient, ofInbound := *inbound, *inbound
			want := []string{"bound.example:4460"}
			for name, links := range map[string][]string{
				"subscription": inSubscription,
				"client":       provider.LinksForClientInbounds("panel.example", []*model.Inbound{&ofClient}, client, nil),
				"export":       provider.LinksForInbounds("panel.example", []*model.Inbound{&ofInbound}),
			} {
				if got := rawEndpointSet(t, links); !slices.Equal(got, want) {
					t.Errorf("%s links go to %v, want %v", name, got, want)
				}
			}
		})
	}
}
