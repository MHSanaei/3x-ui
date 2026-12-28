package sub

import (
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestTsubasaShareLink(t *testing.T) {
	inbound := &model.Inbound{
		Enable: true, Listen: "198.51.100.1", Port: 15300, Protocol: model.Tsubasa, Remark: "Tsubasa",
		Settings: `{"tunnelAddress":"10.9.0.1/24","clients":[{"email":"laptop@x","enable":true,"password":"dummy secret+#@/12345","allowedIPs":["10.9.0.2/32"]},{"email":"phone@x","enable":true,"password":"another-client-secret","allowedIPs":["10.9.0.3/32"]},{"email":"off@x","enable":false,"password":"disabled-client-secret","allowedIPs":["10.9.0.4/32"]}]}`,
	}
	s := &SubService{}
	raw := s.GetLink(inbound, "laptop@x")
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || u.Scheme != "tsubasa" || u.Host != "198.51.100.1:15300" || u.User.Username() != "dummy secret+#@/12345" ||
		u.Query().Get("ip") != "10.9.0.2/24" || u.Query().Get("obfs") != "tls" || u.Fragment != "Tsubasa-laptop@x" {
		t.Fatal("invalid Tsubasa share link")
	}
	if !strings.Contains(raw, "dummy%20secret%2B%23%40%2F12345@") || strings.Contains(raw, "another-client-secret") {
		t.Fatal("incorrect password encoding or exposed second client")
	}
	for _, email := range []string{"", "unknown@x", "off@x"} {
		if s.GetLink(inbound, email) != "" {
			t.Fatal("ineligible client obtained Tsubasa link")
		}
	}
	for _, invalid := range []struct{ before, after string }{
		{"10.9.0.2/32", "10.9.0.2/24"},
		{"10.9.0.3/32", "10.9.0.2/32"},
		{"10.9.0.", "100.9.0."},
		{"10.9.0.2/32", "10.9.0.1/32"},
		{"10.9.0.2/32", "10.9.0.0/32"},
		{"10.9.0.2/32", "10.9.0.255/32"},
		{"10.9.0.2/32", "10.10.0.2/32"},
		{"another-client-secret", "dummy secret+#@/12345"},
		{"\"email\":\"laptop@x\"", "\"email\":\"laptop@x\",\"expiryTime\":1"},
	} {
		clone := *inbound
		clone.Settings = strings.Replace(clone.Settings, invalid.before, invalid.after, 1)
		if s.GetLink(&clone, "laptop@x") != "" {
			t.Fatalf("bad settings returned link: %s", invalid.after)
		}
	}
	clone := *inbound
	clone.ExpiryTime = time.Now().Add(-time.Minute).UnixMilli()
	if s.GetLink(&clone, "laptop@x") != "" {
		t.Fatal("expired inbound returned link")
	}
}

func TestTsubasaCarriedLinkAssignedOnly(t *testing.T) {
	inbound := &model.Inbound{
		Enable: true, Listen: "198.51.100.1", Port: 15300, Protocol: model.Tsubasa, Remark: "Tsubasa",
		Settings: `{"tunnelAddress":"10.9.0.1/24","carry":{"enabled":true,"port":15310,"password":"carry-secret-fixture-01"},"relay":{"enabled":true,"endpoint":"relay.example.net:15400","password":"first-hop-fixture-001","transport":"udp","clients":["assigned@test"]},"clients":[{"email":"assigned@test","enable":true,"password":"peer-fixture-secret-a","allowedIPs":["10.9.0.2/32"]},{"email":"other@test","enable":true,"password":"peer-fixture-secret-b","allowedIPs":["10.9.0.3/32"]}]}`,
	}
	s := &SubService{}
	links := splitLinkLines(s.GetLink(inbound, "assigned@test"))
	if len(links) != 2 {
		t.Fatal("assigned peer did not get separate direct and carried links")
	}
	direct, e1 := url.Parse(links[0])
	carried, e2 := url.Parse(links[1])
	if e1 != nil || e2 != nil || direct.User == nil || carried.User == nil ||
		direct.Host != "198.51.100.1:15300" || carried.Host != "relay.example.net:15400" ||
		direct.User.Username() != "peer-fixture-secret-a" || carried.User.Username() != "peer-fixture-secret-a" ||
		direct.Query().Get("via") != "" || carried.Query().Get("via") != "first-hop-fixture-001" ||
		carried.Query().Get("ip") != "10.9.0.2/24" || !strings.HasSuffix(carried.Fragment, " - Relay") {
		t.Fatal("direct/carried URI credentials, authority or addresses incorrect")
	}
	if strings.Contains(strings.Join(links, " "), "carry-secret-fixture") || strings.Contains(strings.Join(links, " "), "peer-fixture-secret-b") {
		t.Fatal("carried link leaked another credential")
	}
	other := splitLinkLines(s.GetLink(inbound, "other@test"))
	if len(other) != 1 || strings.Contains(other[0], "first-hop-fixture") {
		t.Fatal("unassigned peer obtained first-hop credentials")
	}
	disabled := *inbound
	disabled.Settings = strings.Replace(disabled.Settings, `"relay":{"enabled":true`, `"relay":{"enabled":false`, 1)
	if links := splitLinkLines(s.GetLink(&disabled, "assigned@test")); len(links) != 1 {
		t.Fatal("disabled relay share profile returned a carried link")
	}
	disabled.Settings = strings.Replace(inbound.Settings, `"carry":{"enabled":true`, `"carry":{"enabled":false`, 1)
	if s.GetLink(&disabled, "assigned@test") != "" {
		t.Fatal("enabled relay advertised without a carry listener")
	}
}

func TestTsubasaDualStackShareLink(t *testing.T) {
	inbound := &model.Inbound{
		Enable: true, Listen: "198.51.100.1", Port: 15300, Protocol: model.Tsubasa,
		Settings: `{"tunnelAddress":"10.9.0.1/24","tunnelAddressV6":"fd09::1/64","server":{"portEnd":15303},"clients":[{"email":"laptop@x","enable":true,"password":"dual-stack-test-secret","allowedIPs":["10.9.0.2/32","fd09:0:0:0:0:0:0:2/128"]},{"email":"off@x","enable":false,"password":"different-test-secret","allowedIPs":["10.9.0.3","fd09::3"]}]}`,
	}
	s := &SubService{}
	u, err := url.Parse(s.GetLink(inbound, "laptop@x"))
	if err != nil || u.Scheme != "tsubasa" || u.Port() != "15300" || u.Query().Get("ip") != "10.9.0.2/24,fd09::2/64" {
		t.Fatal("dual-stack URI must use first port and canonical ordered addresses")
	}
	for _, invalid := range []struct{ before, after string }{
		{"fd09:0:0:0:0:0:0:2/128", "fd09::1/128"},
		{"fd09:0:0:0:0:0:0:2/128", "fd0a::2/128"},
		{"fd09:0:0:0:0:0:0:2/128", "fd09::2/64"},
		{"fd09::3", "fd09::2"},
		{`,"fd09:0:0:0:0:0:0:2/128"`, ""},
	} {
		clone := *inbound
		clone.Settings = strings.Replace(clone.Settings, invalid.before, invalid.after, 1)
		if s.GetLink(&clone, "laptop@x") != "" {
			t.Fatal("invalid dual-stack roster produced a share link")
		}
	}
}

func TestTsubasaDualStackAuthorizationRechecksCurrentPeer(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "tsubasa_dual_auth.db"))
	service.InvalidateAllInboundMeta()
	db := database.GetDB()
	inbound := model.Inbound{
		Protocol: model.Tsubasa, Tag: "tsubasa-dual-auth", Enable: true, Port: 15300, Listen: "198.51.100.1",
		Settings: `{"tunnelAddress":"10.9.0.1/24","tunnelAddressV6":"fd09::1/64"}`,
	}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	record := model.ClientRecord{
		Email: "laptop@x", SubID: "dual-auth", Enable: true,
		Password: "dual-stack-test-secret", AllowedIPs: "10.9.0.2/32,fd09:0:0:0:0:0:0:2/128",
	}
	if err := db.Create(&record).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: record.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: record.Email, InboundId: inbound.Id, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	authorized := *record.ToClient()
	peer := tsubasa.Client{Password: record.Password, IP: "10.9.0.2", IPv6: "fd09::2"}
	s := NewLinkProvider().build("example.com")
	if !s.tsubasaClientStillAuthorized(inbound.Id, authorized, peer) {
		t.Fatal("authorized canonical dual-stack peer was rejected")
	}
	for _, replacement := range []string{"10.9.0.2/32,fd09::3/128", "10.9.0.2/32", "10.9.0.3/32,fd09::2/128"} {
		if err := db.Model(&model.ClientRecord{}).Where("id = ?", record.Id).
			Update("wg_allowed_ips", replacement).Error; err != nil {
			t.Fatal(err)
		}
		if s.tsubasaClientStillAuthorized(inbound.Id, authorized, peer) {
			t.Fatal("cached credentials authorized a stale fixed address")
		}
	}
}

func TestTsubasaAlternateEndpointShareLink(t *testing.T) {
	inbound := &model.Inbound{
		Enable: true, Listen: "198.51.100.1", Port: 15300, Protocol: model.Tsubasa,
		Settings: `{"tunnelAddress":"10.9.0.1/24","server":{"transport":"auto"},"link":{"also":["1.1.1.1","[2606:4700:0:0:0:0:0:1111]:15301"]},"clients":[{"email":"laptop@x","enable":true,"password":"alternate-route-secret","allowedIPs":["10.9.0.2/32"]}]}`,
	}
	s := &SubService{}
	u, err := url.Parse(s.GetLink(inbound, "laptop@x"))
	if err != nil || u.Scheme != "tsubasa" || u.Port() != "15300" ||
		u.Query().Get("also") != "1.1.1.1,[2606:4700::1111]:15301" ||
		u.Query().Get("obfs") != "tls" || u.Query().Get("transport") != "faketcp-auto" {
		t.Fatal("alternate UDP paths were not advertised in the official link format")
	}
	invalid := *inbound
	invalid.Settings = strings.Replace(invalid.Settings, `"auto"`, `"faketcp"`, 1)
	if s.GetLink(&invalid, "laptop@x") != "" {
		t.Fatal("FakeTCP-only profile advertised UDP alternate endpoints")
	}
}

func TestTsubasaAdvancedShareLinkProfiles(t *testing.T) {
	inbound := &model.Inbound{
		Enable: true, Listen: "198.51.100.1", Port: 15300, Protocol: model.Tsubasa,
		Settings: `{"tunnelAddress":"10.9.0.1/24","clients":[{"email":"laptop@x","enable":true,"password":"dummy secret+#@/12345","allowedIPs":["10.9.0.2/32"]}]}`,
	}
	s := &SubService{}
	validQUIC := `"link":{"mode":"quic","hostname":"vpn.example.net","fallbackIPv4":"93.184.216.34"}`
	validTLS := `"link":{"mode":"tls","hostname":"vpn.example.net","fallbackIPv4":"93.184.216.34"}`
	for _, tc := range []struct {
		name, settingsSuffix, transport, look, obfs string
	}{
		{"default", "", "", "", "tls"},
		{"no obfuscation", `,"link":{"mode":"none"}`, "", "", "none"},
		{"explicit UDP", `,"server":{"transport":"udp"}`, "", "", "tls"},
		{"fake TCP", `,"server":{"transport":"faketcp"}`, "faketcp", "", "tls"},
		{"auto", `,"server":{"transport":"auto"}`, "faketcp-auto", "", "tls"},
		{"QUIC UDP", "," + validQUIC, "", "quic", ""},
		{"QUIC auto", `,"server":{"transport":"auto"},` + validQUIC, "faketcp-auto", "quic", ""},
		{"TLS look", `,"server":{"transport":"faketcp"},` + validTLS, "faketcp", "tls", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clone := *inbound
			clone.Settings = strings.TrimSuffix(clone.Settings, "}") + tc.settingsSuffix + "}"
			u, err := url.Parse(s.GetLink(&clone, "laptop@x"))
			if err != nil || u.User == nil || u.Scheme != "tsubasa" || u.User.Username() != "dummy secret+#@/12345" {
				t.Fatal("advanced profile did not produce the authenticated client URI")
			}
			q := u.Query()
			if q.Get("ip") != "10.9.0.2/24" || q.Get("transport") != tc.transport ||
				q.Get("look") != tc.look || q.Get("obfs") != tc.obfs {
				t.Fatal("incorrect advanced URI fields")
			}
			if tc.look != "" && (q.Get("hello") != "browser" || q.Get("sni") != "vpn.example.net") {
				t.Fatal("incorrect QUIC hostname or hello")
			}
			if tc.look == "" && (q.Get("hello") != "" || q.Get("sni") != "") {
				t.Fatal("non-look profile included look parameters")
			}
			if q.Get("fallbackIPv4") != "" || q.Get("fec") != "" {
				t.Fatal("unsupported client URI parameter exported")
			}
		})
	}
	for _, suffix := range []string{
		`,"server":{"transport":"faketcp"},` + validQUIC,
		"," + validTLS,
		`,"server":{"transport":"auto"},` + validTLS,
		`,"link":{"mode":"quic","hostname":"vpn.example.net","fallbackIPv4":"127.0.0.1"}`,
		`,"link":{"mode":"quic","hostname":"vpn.example.net"}`,
		`,"server":{"transport":"faketcp-auto"}`,
	} {
		clone := *inbound
		clone.Settings = strings.TrimSuffix(clone.Settings, "}") + suffix + "}"
		if s.GetLink(&clone, "laptop@x") != "" {
			t.Fatal("invalid advanced profile exported")
		}
	}
}

func TestTsubasaSubscriptionUsesOnlyAuthorizedRosterClient(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Tsubasa requires Linux")
	}
	// No Tsubasa process is launched by the share-link handler. On minimal
	// Linux images the true applet may only exist through busybox.
	var binary string
	var fixtureErr error
	for _, path := range []string{"/usr/bin/true", "/bin/true", "/bin/busybox"} {
		binary, fixtureErr = tsubasa.ResolveTrustedBinary(path)
		if fixtureErr == nil {
			break
		}
	}
	if fixtureErr != nil {
		t.Fatalf("trusted subscription fixture executable unavailable: %v", fixtureErr)
	}
	t.Setenv("XUI_TSUBASA_BINARY", binary)
	if !service.TsubasaAvailable() {
		t.Fatal("subscription fixture did not satisfy Tsubasa availability")
	}
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "tsubasa_sub.db"))
	service.InvalidateAllInboundMeta()
	service.InvalidateSettingsCache()
	db := database.GetDB()
	inbound := model.Inbound{
		UserId: 1, Enable: true, Listen: "198.51.100.1", Port: 15300, Protocol: model.Tsubasa, Tag: "tsubasa-test", Remark: "Tsubasa",
		Settings: `{"tunnelAddress":"10.9.0.1/24","clients":[{"email":"laptop@x","enable":true,"password":"real-roster-secret-1","allowedIPs":["10.9.0.2/32"]},{"email":"phone@x","enable":true,"password":"real-roster-secret-2","allowedIPs":["10.9.0.3/32"]},{"email":"expired@x","enable":true,"expiryTime":1,"password":"expired-roster-secret","allowedIPs":["10.9.0.4/32"]}]}`,
	}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	for i, email := range []string{"laptop@x", "phone@x", "expired@x"} {
		rec := model.ClientRecord{
			Email:      email,
			Password:   []string{"rotated-secret-0001", "rotated-secret-0002", "expired-secret-0003"}[i],
			AllowedIPs: []string{"10.9.0.12/32", "10.9.0.13/32", "10.9.0.14/32"}[i],
			Enable:     true,
			SubID:      email,
		}
		if i == 2 {
			rec.ExpiryTime = 1
		}
		// each credential is a distinct subscription identity.
		rec.UUID = []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"}[i]
		if err := db.Create(&rec).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: inbound.Id}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&xray.ClientTraffic{Email: rec.Email, InboundId: inbound.Id, Enable: rec.Enable, ExpiryTime: rec.ExpiryTime}).Error; err != nil {
			t.Fatal(err)
		}
	}
	normalized, err := service.TsubasaNormalizedInbound(db, &inbound)
	if err != nil {
		t.Fatalf("normalized roster unavailable: %v", err)
	}
	peer, bits, ok := tsubasa.ActivePeer(tsubasa.InboundDraft{
		Enable: inbound.Enable, Port: inbound.Port, ListenIP: inbound.Listen, Settings: normalized.Settings,
	}, time.Now(), "laptop@x")
	if !ok || bits != 24 || peer.Password != "rotated-secret-0001" || peer.IP != "10.9.0.12" {
		t.Fatal("normalized roster did not contain the active rotated client")
	}
	provider := NewLinkProvider()
	direct := provider.build("example.com")
	if clients := direct.matchingClients(&inbound, "laptop@x"); len(clients) != 1 {
		t.Fatal("normalized subscription identity missing")
	}
	if direct.GetLink(&inbound, "laptop@x") == "" {
		t.Fatal("direct share-link eligibility failed for active normalized client")
	}
	links, err := provider.SubLinksForSubId("example.com", "laptop@x")
	if err != nil || len(links) != 1 {
		t.Fatalf("expected one authorized link, got %d: %v", len(links), err)
	}
	u, err := url.Parse(links[0])
	if err != nil || u.User == nil || u.User.Username() != "rotated-secret-0001" || strings.Contains(links[0], "rotated-secret-0002") || u.Query().Get("ip") != "10.9.0.12/24" {
		t.Fatal("subscription used a stale credential or tunnel address instead of the running roster")
	}
	// Quotas use the current persisted traffic row even for an existing
	// request that cached its authorized client. Equality exhausts the cap.
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "laptop@x").UpdateColumn("total_gb", 10).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "laptop@x").
		UpdateColumns(map[string]any{"total": 10, "up": 5, "down": 4}).Error; err != nil {
		t.Fatal(err)
	}
	if direct.GetLink(&inbound, "laptop@x") == "" {
		t.Fatal("one-byte-remaining quota lost direct link")
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "laptop@x").UpdateColumn("down", 5).Error; err != nil {
		t.Fatal(err)
	}
	if direct.GetLink(&inbound, "laptop@x") != "" {
		t.Fatal("cached request exported exhausted peer")
	}
	if got, err := provider.SubLinksForSubId("example.com", "laptop@x"); err != nil || len(got) != 0 {
		t.Fatal("exhausted peer obtained subscription")
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "laptop@x").
		UpdateColumns(map[string]any{"up": 0, "down": 0}).Error; err != nil {
		t.Fatal(err)
	}
	if direct.GetLink(&inbound, "laptop@x") == "" {
		t.Fatal("operator-enabled peer with available quota was not restored")
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
		UpdateColumns(map[string]any{"total": 10, "up": 10}).Error; err != nil {
		t.Fatal(err)
	}
	if direct.GetLink(&inbound, "laptop@x") != "" {
		t.Fatal("cached request exported link after inbound quota exhausted")
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
		UpdateColumns(map[string]any{"total": 0, "up": 0}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "laptop@x").UpdateColumn("total_gb", 0).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "laptop@x").UpdateColumn("total", 0).Error; err != nil {
		t.Fatal(err)
	}
	// Carry is an additional link only. Without a matching ready runtime
	// even its assigned peer obtains only the ordinary direct URI.
	carried := strings.TrimSuffix(inbound.Settings, "}") +
		`,"carry":{"enabled":true,"port":15310,"password":"carry-secret-fixture-01"},"relay":{"enabled":true,"endpoint":"relay.example.net:15400","password":"first-hop-fixture-001","transport":"udp","clients":["laptop@x"]}}`
	if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).UpdateColumn("settings", carried).Error; err != nil {
		t.Fatal(err)
	}
	for _, subID := range []string{"laptop@x", "phone@x"} {
		got, err := provider.SubLinksForSubId("example.com", subID)
		if err != nil || len(got) != 1 || strings.Contains(got[0], "first-hop-fixture") ||
			strings.Contains(got[0], "relay.example.net") || strings.Contains(got[0], "carry-secret-fixture") {
			t.Fatal("unready or unassigned carried profile leaked into subscription")
		}
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).UpdateColumn("settings", inbound.Settings).Error; err != nil {
		t.Fatal(err)
	}
	service.InvalidateSettingsCache()
	// A persisted advanced profile must not be advertised merely because
	// its binary exists. This fixture has no matching running controller.
	for _, suffix := range []string{
		`,"link":{"mode":"quic","hostname":"vpn.example.net","fallbackIPv4":"93.184.216.34"}`,
		`,"server":{"transport":"faketcp"}`,
		`,"server":{"transport":"auto"}`,
		`,"server":{"portEnd":15303}`,
	} {
		advanced := strings.TrimSuffix(inbound.Settings, "}") + suffix + "}"
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("settings", advanced).Error; err != nil {
			t.Fatal(err)
		}
		service.InvalidateSettingsCache()
		if links, err := provider.SubLinksForSubId("example.com", "laptop@x"); err != nil || len(links) != 0 {
			t.Fatal("advanced persisted profile exported without matching runtime")
		}
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("settings", inbound.Settings).Error; err != nil {
		t.Fatal(err)
	}
	service.InvalidateSettingsCache()
	if links, err := provider.SubLinksForSubId("example.com", "expired@x"); err != nil || len(links) != 0 {
		t.Fatal("expired roster client obtained subscription link")
	}
	if links, err := provider.HandImportSubLinksForSubId("example.com", "laptop@x"); err != nil || len(links) != 1 {
		t.Fatal("missing manual-import Tsubasa link")
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "laptop@x").Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "laptop@x").Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if links, err := provider.SubLinksForSubId("example.com", "laptop@x"); err != nil || len(links) != 0 {
		t.Fatal("disabled normalized client received roster link")
	}

	// Prime an old request's roster and authorization cache, then transfer the
	// subscription owner without changing the credential. It must not reissue
	// that credential to the old token, even from the cached snapshot.
	stale := provider.build("example.com")
	if clients := stale.matchingClients(&inbound, "phone@x"); len(clients) != 1 ||
		stale.GetLink(&inbound, "phone@x") == "" {
		t.Fatal("unable to prime an authorized subscription request")
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "phone@x").
		Update("sub_id", "reassigned-sub").Error; err != nil {
		t.Fatal(err)
	}
	if stale.GetLink(&inbound, "phone@x") != "" {
		t.Fatal("cached old owner received a reassigned subscription credential")
	}
	if links, err := provider.SubLinksForSubId("example.com", "phone@x"); err != nil || len(links) != 0 {
		t.Fatal("old subscription owner retained access")
	}
	if links, err := provider.SubLinksForSubId("example.com", "reassigned-sub"); err != nil || len(links) != 1 {
		t.Fatal("new subscription owner did not receive current credential")
	}
	// Even a request which already rendered a link may not emit stale
	// credentials after password/address rotation.
	rotating := provider.build("example.com")
	if clients := rotating.matchingClients(&inbound, "reassigned-sub"); len(clients) != 1 ||
		rotating.GetLink(&inbound, "phone@x") == "" {
		t.Fatal("unable to prime current owner's credential")
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "phone@x").
		Updates(map[string]any{"password": "fresh-rotated-secret", "wg_allowed_ips": "10.9.0.22/32"}).Error; err != nil {
		t.Fatal(err)
	}
	if rotating.GetLink(&inbound, "phone@x") != "" {
		t.Fatal("cached request emitted a stale rotated credential")
	}
	links, err = provider.SubLinksForSubId("example.com", "reassigned-sub")
	if err != nil || len(links) != 1 {
		t.Fatal("current owner did not receive rotated credential")
	}
	u, err = url.Parse(links[0])
	if err != nil || u.User == nil || u.User.Username() != "fresh-rotated-secret" ||
		u.Query().Get("ip") != "10.9.0.22/24" {
		t.Fatal("rotation was not reflected in the current subscription")
	}
	// Address-only rotation must also invalidate the old roster cache.
	addressChanging := provider.build("example.com")
	if clients := addressChanging.matchingClients(&inbound, "reassigned-sub"); len(clients) != 1 ||
		addressChanging.GetLink(&inbound, "phone@x") == "" {
		t.Fatal("unable to prime current address")
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "phone@x").
		Update("wg_allowed_ips", "10.9.0.23/32").Error; err != nil {
		t.Fatal(err)
	}
	if addressChanging.GetLink(&inbound, "phone@x") != "" {
		t.Fatal("cached request emitted a stale tunnel address")
	}
	// Detach the normalized identity while stale embedded settings remain.
	var phone model.ClientRecord
	if err := db.Where("email = ?", "phone@x").First(&phone).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("client_id = ? AND inbound_id = ?", phone.Id, inbound.Id).
		Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	if links, err := provider.SubLinksForSubId("example.com", "reassigned-sub"); err != nil || len(links) != 0 {
		t.Fatal("detached subscription owner received link")
	}
	if links := provider.LinksForClient("example.com", &inbound, "phone@x"); len(links) != 0 {
		t.Fatal("detached client received stale embedded link")
	}

	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "laptop@x").Update("enable", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "laptop@x").Update("enable", true).Error; err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_TSUBASA_BINARY", "")
	if links, err := provider.SubLinksForSubId("example.com", "laptop@x"); err != nil || len(links) != 0 {
		t.Fatal("unconfigured server exported credentials")
	}
}

func TestTsubasaUnsupportedExports(t *testing.T) {
	inbound := &model.Inbound{Enable: true, Protocol: model.Tsubasa, Port: 15300}
	client := model.Client{Email: "test@x", Enable: true}
	subReq := &SubService{}
	if out := (&SubJsonService{}).getConfig(subReq, inbound, client, "example.com"); len(out) != 0 {
		t.Fatal("unsupported Xray JSON outbound generated")
	}
	if out := (&SubClashService{}).buildProxy(subReq, inbound, client, nil, nil); out != nil {
		t.Fatal("unsupported Clash outbound generated")
	}
}
