package sub

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const overrideUUID = "11111111-2222-4333-8444-000000000001"

// seedOverrideInbound gives subscription s1 one inbound of any protocol, all of its host the test's own.
func seedOverrideInbound(t *testing.T, protocol model.Protocol, stream string, host model.Host) *model.Inbound {
	t.Helper()
	seedSubDB(t)
	inbound := seedSubInbound(t, "s1", "ovr", 4460, 1, stream)
	inbound.Protocol = protocol
	method := ""
	if protocol == model.Shadowsocks {
		method = `"method":"aes-256-gcm","password":"",`
	}
	inbound.Settings = fmt.Sprintf(`{%s"clients":[{"id":%q,"password":"pw","email":"ovr@e","subId":"s1","enable":true}]}`, method, overrideUUID)
	db := database.GetDB()
	if err := db.Save(inbound).Error; err != nil {
		t.Fatalf("save inbound: %v", err)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "ovr@e").
		Updates(map[string]any{"uuid": overrideUUID, "password": "pw"}).Error; err != nil {
		t.Fatalf("save client: %v", err)
	}
	host.InboundId = inbound.Id
	if host.Address == "" {
		host.Address = "cdn.example"
	}
	seedHost(t, &host)
	return inbound
}

func onlyRawLink(t *testing.T) string {
	t.Helper()
	links, _, _, _, err := NewSubService("").GetSubs("s1", "req.example.com")
	if err != nil || len(links) != 1 {
		t.Fatalf("GetSubs = %q, %v, want one link", links, err)
	}
	return links[0]
}

func onlyJSONStream(t *testing.T, globalFinalMask string) map[string]any {
	t.Helper()
	out, _, err := NewSubJsonService("", "", globalFinalMask, "", NewSubService("")).GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	docs := parseSubJsonDocs(t, out)
	if len(docs) != 1 {
		t.Fatalf("GetJson = %s, want one profile", out)
	}
	return proxyStreamSettings(t, docs[0])
}

func onlyClashProxy(t *testing.T) map[string]any {
	t.Helper()
	out, _, err := NewSubClashService(false, "", false, NewSubService("")).GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	return clashProxyByServer(t, out, "cdn.example")
}

const httpHeaderStream = `{"network":"tcp","security":"none","tcpSettings":{"header":{"type":"http","request":{"path":["/base"],"headers":{"host":["base.host"]}}}}}`

// TestHostPathReplacesOnlyAPath: a VMess link holds the gRPC service name and the mKCP seed in "path", and
// with the path of a host there instead it opened no connection.
func TestHostPathReplacesOnlyAPath(t *testing.T) {
	for _, tc := range []struct{ name, stream, want string }{
		{"grpc", `{"network":"grpc","security":"none","grpcSettings":{"serviceName":"svc"}}`, "svc"},
		{"kcp", `{"network":"kcp","security":"none","kcpSettings":{"seed":"s33d"}}`, "s33d"},
		{"ws", `{"network":"ws","security":"none","wsSettings":{"path":"/base"}}`, "/host"},
		{"http header", httpHeaderStream, "/host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedOverrideInbound(t, model.VMESS, tc.stream, model.Host{Path: "/host"})
			if got := vmessLinkObject(t, onlyRawLink(t))["path"]; got != tc.want {
				t.Errorf("path = %v, want %q", got, tc.want)
			}
		})
	}
}

// TestHostHeaderAndPathReachTheHTTPHeader: the raw link of a TCP HTTP header had the host's own values
// while the JSON profile, the Clash proxy and the Shadowsocks plugin kept those of the inbound.
func TestHostHeaderAndPathReachTheHTTPHeader(t *testing.T) {
	host := model.Host{HostHeader: "front.example", Path: "/"}

	t.Run("json", func(t *testing.T) {
		seedOverrideInbound(t, model.VLESS, httpHeaderStream, host)
		request, _ := lookupPath(onlyJSONStream(t, ""), "tcpSettings.header.request").(map[string]any)
		if got := fmt.Sprint(request["headers"], request["path"]); got != "map[Host:[front.example]] [/]" {
			t.Errorf("request headers and path = %s", got)
		}
	})
	t.Run("shadowsocks link", func(t *testing.T) {
		seedOverrideInbound(t, model.Shadowsocks, httpHeaderStream, host)
		if got := linkQuery(t, onlyRawLink(t)).Get("plugin"); got != "obfs-local;obfs=http;obfs-host=front.example" {
			t.Errorf("plugin = %q", got)
		}
	})
	t.Run("shadowsocks clash", func(t *testing.T) {
		seedOverrideInbound(t, model.Shadowsocks, httpHeaderStream, host)
		if got := lookupPath(onlyClashProxy(t), "plugin-opts.host"); got != "front.example" {
			t.Errorf("obfs host = %v", got)
		}
	})
}

// TestVmessLinkCarriesTheHostsServerCheck: only the URL links had the REALITY server name, the
// fingerprint and the skipped certificate check of a host.
func TestVmessLinkCarriesTheHostsServerCheck(t *testing.T) {
	t.Run("reality", func(t *testing.T) {
		seedOverrideInbound(t, model.VMESS, mihomoRealityStream, model.Host{Sni: "other.reality.com", Fingerprint: "firefox"})
		obj := vmessLinkObject(t, onlyRawLink(t))
		if obj["sni"] != "other.reality.com" || obj["fp"] != "firefox" || obj["pbk"] != "PBK" {
			t.Errorf("sni = %v, fp = %v, pbk = %v", obj["sni"], obj["fp"], obj["pbk"])
		}
	})
	t.Run("tls without a certificate check", func(t *testing.T) {
		seedOverrideInbound(t, model.VMESS, tcpTLSStream, model.Host{AllowInsecure: true})
		if got := vmessLinkObject(t, onlyRawLink(t))["insecure"]; got != "1" {
			t.Errorf("insecure = %v, want 1, the key v2rayN and v2rayNG read", got)
		}
	})
}

// TestHostKeepsTheSNIBlank: the switch only ignored the names of the host, so the link still told the
// server name of the inbound.
func TestHostKeepsTheSNIBlank(t *testing.T) {
	blank := model.Host{Sni: "host.sni", KeepSniBlank: true}
	t.Run("raw", func(t *testing.T) {
		seedOverrideInbound(t, model.VLESS, wsTLSStream, blank)
		if q := linkQuery(t, onlyRawLink(t)); q.Has("sni") {
			t.Errorf("sni = %q, want none", q.Get("sni"))
		}
	})
	t.Run("vmess", func(t *testing.T) {
		seedOverrideInbound(t, model.VMESS, wsTLSStream, blank)
		if sni, has := vmessLinkObject(t, onlyRawLink(t))["sni"]; has {
			t.Errorf("sni = %v, want none", sni)
		}
	})
	t.Run("json", func(t *testing.T) {
		seedOverrideInbound(t, model.VLESS, wsTLSStream, blank)
		if name := lookupPath(onlyJSONStream(t, ""), "tlsSettings.serverName"); name != nil {
			t.Errorf("serverName = %v, want none", name)
		}
	})
	t.Run("clash", func(t *testing.T) {
		seedOverrideInbound(t, model.VLESS, wsTLSStream, blank)
		if name, has := onlyClashProxy(t)["servername"]; has {
			t.Errorf("servername = %v, want none", name)
		}
	})
	t.Run("reality cannot do without one", func(t *testing.T) {
		seedOverrideInbound(t, model.VLESS, mihomoRealityStream, blank)
		if got := linkQuery(t, onlyRawLink(t)).Get("sni"); got != "base.reality.com" {
			t.Errorf("sni = %q, want the one the REALITY server accepts", got)
		}
	})
}

// TestHostQUICParamsReplaceTheInbounds: every other field of a host wins, and its QUIC params were
// dropped as soon as the inbound or the JSON settings had some.
func TestHostQUICParamsReplaceTheInbounds(t *testing.T) {
	const stream = `{"network":"xhttp","security":"tls","xhttpSettings":{"path":"/"},"tlsSettings":{"alpn":["h3"]},` +
		`"finalmask":{"quicParams":{"congestion":"reno","keepAlivePeriod":15}}}`
	host := model.Host{FinalMask: `{"quicParams":{"congestion":"bbr"}}`}
	const want = `{"congestion":"bbr"}`

	t.Run("raw", func(t *testing.T) {
		seedOverrideInbound(t, model.VLESS, stream, host)
		if got := linkQuery(t, onlyRawLink(t)).Get("fm"); got != `{"quicParams":`+want+`}` {
			t.Errorf("fm = %s", got)
		}
	})
	t.Run("json", func(t *testing.T) {
		seedOverrideInbound(t, model.VLESS, stream, host)
		if got := quicParamsJSON(t, onlyJSONStream(t, `{"quicParams":{"congestion":"reno"}}`)["finalmask"]); got != want {
			t.Errorf("quicParams = %s, want %s", got, want)
		}
	})
	t.Run("a hop range alone leaves them", func(t *testing.T) {
		seedOverrideInbound(t, model.VLESS, stream, model.Host{FinalMask: `{"quicParams":{"udpHop":{"ports":"2000-3000"}}}`})
		if got := quicParamsJSON(t, onlyJSONStream(t, "")["finalmask"]); got != `{"congestion":"reno","keepAlivePeriod":15}` {
			t.Errorf("quicParams = %s, want the inbound's", got)
		}
	})
}

// TestHostWithoutTLSCarriesNoTLSFields: a link without TLS still named the ECH config and the
// certificate name of the inbound, or asked to skip the check of a certificate that is not there.
func TestHostWithoutTLSCarriesNoTLSFields(t *testing.T) {
	const tls = `{"network":"ws","security":"tls","wsSettings":{"path":"/"},"tlsSettings":{"serverName":"base.sni","settings":{"echConfigList":"ECH","verifyPeerCertByName":"cert.name"}}}`
	t.Run("raw", func(t *testing.T) {
		seedOverrideInbound(t, model.VLESS, tls, model.Host{Security: "none", AllowInsecure: true})
		q := linkQuery(t, onlyRawLink(t))
		for _, key := range []string{"ech", "vcn", "sni", "allowInsecure"} {
			if q.Has(key) {
				t.Errorf("%s = %q, want none", key, q.Get(key))
			}
		}
	})
	t.Run("vmess", func(t *testing.T) {
		seedOverrideInbound(t, model.VMESS, tls, model.Host{Security: "none", AllowInsecure: true})
		obj := vmessLinkObject(t, onlyRawLink(t))
		for _, key := range []string{"ech", "vcn", "sni", "insecure"} {
			if value, has := obj[key]; has {
				t.Errorf("%s = %v, want none", key, value)
			}
		}
	})
	t.Run("inbound without a security", func(t *testing.T) {
		seedOverrideInbound(t, model.VLESS, `{"network":"ws","wsSettings":{"path":"/"}}`, model.Host{AllowInsecure: true})
		if q := linkQuery(t, onlyRawLink(t)); q.Has("allowInsecure") {
			t.Errorf("allowInsecure = %q, want none", q.Get("allowInsecure"))
		}
	})
}

// TestHostRemarkNamesTheSecurityOfTheHost: {{SECURITY}} named the security of the inbound on a link
// that has another one.
func TestHostRemarkNamesTheSecurityOfTheHost(t *testing.T) {
	for security, want := range map[string]string{"tls": "TLS", "none": "NONE", "same": "REALITY"} {
		t.Run(security, func(t *testing.T) {
			seedOverrideInbound(t, model.VLESS, mihomoRealityStream, model.Host{Security: security})
			svc := NewSubService("{{SECURITY}}")
			svc.subscriptionBody = true
			links, _, _, _, err := svc.GetSubs("s1", "req.example.com")
			if err != nil || len(links) != 1 {
				t.Fatalf("GetSubs = %q, %v", links, err)
			}
			if _, remark, _ := strings.Cut(links[0], "#"); remark != want {
				t.Errorf("remark = %q, want %q", remark, want)
			}
		})
	}
}

// TestSharedSNIComesFromThePoolOfItsHost: two hosts of one group can have different pools, and the
// second one got a name from the pool of the first.
func TestSharedSNIComesFromThePoolOfItsHost(t *testing.T) {
	inbound := seedOverrideInbound(t, model.VLESS, tcpTLSStream,
		model.Host{GroupId: "g", Address: "a.example", SortOrder: 1, Snis: []string{"a1.sni", "a2.sni"}, SniSharedRandom: true})
	seedHost(t, &model.Host{InboundId: inbound.Id, GroupId: "g", Address: "b.example", SortOrder: 2, Snis: []string{"b1.sni", "b2.sni"}, SniSharedRandom: true})
	links := strings.Split(onlyRawLink(t), "\n")
	if len(links) != 2 {
		t.Fatalf("links = %q, want two", links)
	}
	for i, pool := range []string{"a", "b"} {
		if sni := linkQuery(t, links[i]).Get("sni"); !strings.HasPrefix(sni, pool) {
			t.Errorf("sni of host %s = %q, want one of its own pool", pool, sni)
		}
	}
}

var errHostRead = errors.New("host rules are unreadable")

// failReadsOf makes every read of one table fail until the test ends.
func failReadsOf(t *testing.T, table string) {
	t.Helper()
	db := database.GetDB()
	name := "test:fail-" + table
	if err := db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			_ = tx.AddError(errHostRead)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
}

// TestUnreadableHostRulesGiveNoOtherHosts: with its rules unreadable a client got the default hosts,
// the ones those rules keep from it. A failed fetch leaves the client app with what it has.
func TestUnreadableHostRulesGiveNoOtherHosts(t *testing.T) {
	for _, table := range []string{"client_groups", "host_group_client_groups", "hosts"} {
		t.Run(table, func(t *testing.T) {
			inbound := seedOverrideInbound(t, model.VLESS, tcpTLSStream, model.Host{GroupId: "default", Address: "default.example"})
			seedHost(t, &model.Host{InboundId: inbound.Id, GroupId: "vip", Address: "vip.example"})
			group := seedClientGroup(t, "VIP")
			setClientGroup(t, "ovr@e", group.Name)
			bindHostGroup(t, "vip", group.Id)
			failReadsOf(t, table)

			if links, _, _, _, err := NewSubService("").GetSubs("s1", "req.example.com"); !errors.Is(err, errHostRead) {
				t.Errorf("raw = %q, %v, want the read error", links, err)
			}
			if out, _, err := NewSubJsonService("", "", "", "", NewSubService("")).GetJson("s1", "req.example.com", false); !errors.Is(err, errHostRead) {
				t.Errorf("json = %s, %v, want the read error", out, err)
			}
			if out, _, err := NewSubClashService(false, "", false, NewSubService("")).GetClash("s1", "req.example.com"); !errors.Is(err, errHostRead) {
				t.Errorf("clash = %s, %v, want the read error", out, err)
			}
			client := &model.ClientRecord{Email: "ovr@e", SubID: "s1", UUID: overrideUUID, Group: group.Name, Enable: true}
			provider := NewLinkProvider()
			if links := provider.LinksForClientInbounds("req.example.com", []*model.Inbound{inbound}, client, nil); len(links) != 0 {
				t.Errorf("panel links = %q, want none", links)
			}
		})
	}
}

// TestBoundHostsAreReadOncePerRequest: each inbound of a client with host rules read the same rows again.
func TestBoundHostsAreReadOncePerRequest(t *testing.T) {
	first := seedOverrideInbound(t, model.VLESS, tcpTLSStream, model.Host{})
	db := database.GetDB()
	var client model.ClientRecord
	if err := db.Where("email = ?", "ovr@e").First(&client).Error; err != nil {
		t.Fatal(err)
	}
	for port := 4470; port < 4474; port++ {
		more := seedSubInbound(t, "s1", fmt.Sprint("more", port), port, 1, tcpTLSStream)
		more.Settings = first.Settings
		if err := db.Save(more).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: more.Id}).Error; err != nil {
			t.Fatal(err)
		}
	}
	const deletedHost = 9999
	if err := db.Create(&model.HostTombstone{HostId: deletedHost, InboundId: first.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&client).Update("client_host_rule_ids", model.EncodeClientHostRuleIds([]int{1, deletedHost})).Error; err != nil {
		t.Fatal(err)
	}

	reads := map[string]int{}
	const name = "test:count-host-reads"
	if err := db.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		if sql := tx.Statement.SQL.String(); strings.Contains(sql, "WHERE id IN") || strings.Contains(sql, "WHERE host_id IN") {
			reads[tx.Statement.Table]++
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
	if _, _, _, _, err := NewSubService("").GetSubs("s1", "req.example.com"); err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"hosts": 1, "host_tombstones": 1}; !maps.Equal(reads, want) {
		t.Errorf("reads = %v, want %v", reads, want)
	}
}
