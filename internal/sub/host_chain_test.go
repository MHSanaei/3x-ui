package sub

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type chainOutbound struct {
	Tag      string `json:"tag"`
	Settings struct {
		Address string `json:"address"`
	} `json:"settings"`
	StreamSettings struct {
		Sockopt struct {
			DialerProxy string `json:"dialerProxy"`
		} `json:"sockopt"`
	} `json:"streamSettings"`
}

type chainDoc struct {
	Remarks   string          `json:"remarks"`
	Outbounds []chainOutbound `json:"outbounds"`
}

func chainDocs(t *testing.T) []chainDoc {
	t.Helper()
	out, _, err := NewSubJsonService("", "", "", "", NewSubService("")).GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	if out == "" {
		return nil
	}
	var docs []chainDoc
	if err := json.Unmarshal([]byte(out), &docs); err != nil {
		t.Fatalf("decode json sub: %v\n%s", err, out)
	}
	return docs
}

func chainDocFor(docs []chainDoc, remark string) *chainDoc {
	for i := range docs {
		if strings.Contains(docs[i].Remarks, remark) {
			return &docs[i]
		}
	}
	return nil
}

// attachChainClient binds the entry client to a hidden hop inbound, the way one
// panel user holds an account on every server of a chain.
func attachChainClient(t *testing.T, hop *model.Inbound) {
	t.Helper()
	db := database.GetDB()
	var client model.ClientRecord
	if err := db.Where("email = ?", "entry@e").First(&client).Error; err != nil {
		t.Fatalf("load entry client: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: hop.Id}).Error; err != nil {
		t.Fatalf("attach entry client to %s: %v", hop.Tag, err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", hop.Id).Update("exclude_from_sub", true).Error; err != nil {
		t.Fatalf("hide %s: %v", hop.Tag, err)
	}
}

func dialerProxyParams(tag string) string {
	return fmt.Sprintf(`{"dialerProxy":%q}`, tag)
}

// seedChain builds an entry host that chains through a hop host on a hidden inbound.
func seedChain(t *testing.T) (entryHost, hopHost *model.Host, hop *model.Inbound) {
	t.Helper()
	seedSubDB(t)
	entry := seedSubInbound(t, "s1", "entry", 4501, 1, tcpTLSStream)
	hop = seedSubInbound(t, "s1", "hop", 4502, 2, tcpTLSStream)
	attachChainClient(t, hop)
	hopHost = seedHost(t, &model.Host{GroupId: "grp-hop", InboundId: hop.Id, Remark: "HOP", Address: "hop.example.com", Port: 8443, Security: "tls"})
	entryHost = seedHost(t, &model.Host{
		GroupId: "grp-entry", InboundId: entry.Id, Remark: "ENTRY", Address: "entry.example.com", Port: 443, Security: "tls",
		SockoptParams: dialerProxyParams("host-grp-hop"),
	})
	return entryHost, hopHost, hop
}

// A host whose dialerProxy names another host must carry that host's outbound
// for the same client, so the subscriber's xray finds the tag it dials through.
func TestSub_HostDialerProxyChainsThroughHost(t *testing.T) {
	seedChain(t)
	tag := "host-grp-hop"

	docs := chainDocs(t)
	entry := chainDocFor(docs, "ENTRY")
	if entry == nil {
		t.Fatalf("entry config missing: %+v", docs)
	}
	if len(entry.Outbounds) < 2 {
		t.Fatalf("outbounds = %+v, want proxy then %s", entry.Outbounds, tag)
	}
	proxy, hop := entry.Outbounds[0], entry.Outbounds[1]
	if proxy.Tag != "proxy" || proxy.StreamSettings.Sockopt.DialerProxy != tag {
		t.Fatalf("proxy outbound = %+v, want tag proxy dialing through %s", proxy, tag)
	}
	if hop.Tag != tag || hop.Settings.Address != "hop.example.com" {
		t.Fatalf("hop outbound = %+v, want tag %s to hop.example.com", hop, tag)
	}
	if chainDocFor(docs, "HOP") != nil {
		t.Fatalf("a hop on a hidden inbound must not be a config of its own: %+v", docs)
	}
}

// A hop that is itself chained brings its own hop along, in dial order.
func TestSub_HostDialerProxyChainsThroughNestedHost(t *testing.T) {
	_, hopHost, _ := seedChain(t)
	far := seedSubInbound(t, "s1", "far", 4503, 3, tcpTLSStream)
	attachChainClient(t, far)
	seedHost(t, &model.Host{GroupId: "grp-far", InboundId: far.Id, Remark: "FAR", Address: "far.example.com", Port: 9443, Security: "tls"})
	farTag := "host-grp-far"
	if err := database.GetDB().Model(hopHost).Update("sockopt_params", dialerProxyParams(farTag)).Error; err != nil {
		t.Fatalf("chain hop to far: %v", err)
	}

	entry := chainDocFor(chainDocs(t), "ENTRY")
	if entry == nil || len(entry.Outbounds) < 3 {
		t.Fatalf("entry config = %+v, want proxy, hop and far outbounds", entry)
	}
	hopOut, farOut := entry.Outbounds[1], entry.Outbounds[2]
	if hopOut.Settings.Address != "hop.example.com" || hopOut.StreamSettings.Sockopt.DialerProxy != farTag {
		t.Fatalf("hop outbound = %+v, want hop.example.com dialing through %s", hopOut, farTag)
	}
	if farOut.Tag != farTag || farOut.Settings.Address != "far.example.com" {
		t.Fatalf("far outbound = %+v, want tag %s to far.example.com", farOut, farTag)
	}
}

// A chain that cannot be built must drop the config: dialing the entry
// directly would send the subscriber's traffic down a path they did not ask for.
func TestSub_HostDialerProxyDropsConfigWhenChainUnusable(t *testing.T) {
	cases := []struct {
		name       string
		breakChain func(t *testing.T, entryHost, hopHost *model.Host, hop *model.Inbound)
	}{
		{"hop host is disabled", func(t *testing.T, _, hopHost *model.Host, _ *model.Inbound) {
			if err := database.GetDB().Model(hopHost).Update("is_disabled", true).Error; err != nil {
				t.Fatalf("disable hop host: %v", err)
			}
		}},
		{"hop host does not exist", func(t *testing.T, entryHost, _ *model.Host, _ *model.Inbound) {
			if err := database.GetDB().Model(entryHost).Update("sockopt_params", dialerProxyParams("host-grp-missing")).Error; err != nil {
				t.Fatalf("point at a missing host: %v", err)
			}
		}},
		{"client has no account on the hop inbound", func(t *testing.T, _, _ *model.Host, hop *model.Inbound) {
			if err := database.GetDB().Where("inbound_id = ?", hop.Id).
				Where("client_id = (SELECT id FROM clients WHERE email = ?)", "entry@e").
				Delete(&model.ClientInbound{}).Error; err != nil {
				t.Fatalf("detach entry client: %v", err)
			}
		}},
		{"host chains to itself", func(t *testing.T, entryHost, _ *model.Host, _ *model.Inbound) {
			self := dialerProxyParams("host-grp-entry")
			if err := database.GetDB().Model(entryHost).Update("sockopt_params", self).Error; err != nil {
				t.Fatalf("chain host to itself: %v", err)
			}
		}},
		{"hops chain in a cycle", func(t *testing.T, entryHost, hopHost *model.Host, _ *model.Inbound) {
			back := dialerProxyParams("host-grp-entry")
			if err := database.GetDB().Model(hopHost).Update("sockopt_params", back).Error; err != nil {
				t.Fatalf("chain hop back to entry: %v", err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entryHost, hopHost, hop := seedChain(t)
			tc.breakChain(t, entryHost, hopHost, hop)
			if entry := chainDocFor(chainDocs(t), "ENTRY"); entry != nil {
				t.Fatalf("config must be dropped, got %+v", entry)
			}
		})
	}
}

// Only host-<id> is a host reference; any other dialerProxy is the subscriber's
// own tag and must reach the config untouched.
func TestSub_HostDialerProxyKeepsForeignTag(t *testing.T) {
	entryHost, _, _ := seedChain(t)
	if err := database.GetDB().Model(entryHost).Update("sockopt_params", dialerProxyParams("my-own-outbound")).Error; err != nil {
		t.Fatalf("set foreign tag: %v", err)
	}

	entry := chainDocFor(chainDocs(t), "ENTRY")
	if entry == nil {
		t.Fatal("entry config missing")
	}
	if got := entry.Outbounds[0].StreamSettings.Sockopt.DialerProxy; got != "my-own-outbound" {
		t.Fatalf("dialerProxy = %q, want it kept as my-own-outbound", got)
	}
	for _, ob := range entry.Outbounds {
		if strings.HasPrefix(ob.Tag, "host-") {
			t.Fatalf("a foreign tag must not pull in a host outbound: %+v", ob)
		}
	}
}

// A chained host that is a balancer member must bring its hop into the balancer
// document, retagged outside the balancer's selector prefix, and dial through it.
func TestSub_HostDialerProxyChainSurvivesBalancer(t *testing.T) {
	entryHost, _, _ := seedChain(t)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "auto", Strategy: "random", InboundIds: []int{entryHost.InboundId}, Enabled: true,
	})
	hopTag := "hop-bal-1-vless-host-grp-hop"

	out, _, err := NewSubJsonService("", "", "", "", NewSubService("")).GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	doc := findDocByRemarks(parseSubJsonDocs(t, out), "auto")
	if doc == nil {
		t.Fatalf("balancer doc missing:\n%s", out)
	}
	if got := strings.Join(docOutboundTags(doc), ","); got != "bal-1-vless,"+hopTag+",direct,block" {
		t.Fatalf("balancer outbound tags = %s", got)
	}
	outbounds, _ := doc["outbounds"].([]any)
	member, _ := outbounds[0].(map[string]any)
	sockopt, _ := member["streamSettings"].(map[string]any)["sockopt"].(map[string]any)
	if sockopt["dialerProxy"] != hopTag {
		t.Fatalf("member dialerProxy = %v, want %s", sockopt["dialerProxy"], hopTag)
	}
}
