package sub

import (
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestGenTuicLinkBasic(t *testing.T) {
	inbound := &model.Inbound{
		Listen:   "198.51.100.1",
		Port:     8443,
		Protocol: model.TUIC,
		Remark:   "tuic-test",
		Settings: `{"server":{"certificate":"/path/cert","private_key":"/path/key"},"clients":[{"uuid":"11111111-1111-1111-1111-111111111111","password":"testpassword","email":"user@test"}]}`,
	}

	s := &SubService{}
	link := s.genTuicLink(inbound, "user@test")

	u, err := url.Parse(link)
	if err != nil {
		t.Fatalf("link does not parse: %v\ngot: %s", err, link)
	}
	if u.Scheme != "tuic" {
		t.Fatalf("scheme = %q, want tuic", u.Scheme)
	}
	if u.Host != "198.51.100.1:8443" {
		t.Fatalf("host = %q, want 198.51.100.1:8443", u.Host)
	}
	if u.User.Username() != "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("username = %q, want uuid", u.User.Username())
	}
	pass, ok := u.User.Password()
	if !ok || pass != "testpassword" {
		t.Fatalf("password = %q, want testpassword", pass)
	}
	q := u.Query()
	if q.Get("congestion_control") != "bbr" {
		t.Fatalf("congestion_control = %q, want bbr", q.Get("congestion_control"))
	}
	if q.Get("allow_insecure") != "0" {
		t.Fatalf("allow_insecure = %q, want 0", q.Get("allow_insecure"))
	}
	if q.Get("zero_rtt_handshake") != "1" {
		t.Fatalf("zero_rtt_handshake = %q, want 1 (default on)", q.Get("zero_rtt_handshake"))
	}
	if q.Get("alpn") != "h3,spdy/3.1" {
		t.Fatalf("alpn = %q, want h3,spdy/3.1", q.Get("alpn"))
	}
	if q.Get("udp_relay_mode") != "native" {
		t.Fatalf("udp_relay_mode = %q, want native", q.Get("udp_relay_mode"))
	}
	if u.Fragment != "tuic-test-user@test" {
		t.Fatalf("fragment = %q, want tuic-test-user@test", u.Fragment)
	}
}

func TestGenTuicLinkExplicitParams(t *testing.T) {
	inbound := &model.Inbound{
		Listen:   "198.51.100.1",
		Port:     8443,
		Protocol: model.TUIC,
		Remark:   "tuic-test",
		Settings: `{"server":{"certificate":"/path/cert","private_key":"/path/key","congestion_control":"cubic","alpn":["h3"],"sni":"tuic.example.com","udp_relay_mode":"quic","zero_rtt_handshake":false},"clients":[{"uuid":"11111111-1111-1111-1111-111111111111","password":"testpassword","email":"user@test"}]}`,
	}

	s := &SubService{}
	link := s.genTuicLink(inbound, "user@test")

	u, err := url.Parse(link)
	if err != nil {
		t.Fatalf("link does not parse: %v\ngot: %s", err, link)
	}
	q := u.Query()
	if q.Get("congestion_control") != "cubic" {
		t.Fatalf("congestion_control = %q, want cubic", q.Get("congestion_control"))
	}
	if q.Get("alpn") != "h3" {
		t.Fatalf("alpn = %q, want h3", q.Get("alpn"))
	}
	if q.Get("sni") != "tuic.example.com" {
		t.Fatalf("sni = %q, want tuic.example.com", q.Get("sni"))
	}
	if q.Get("udp_relay_mode") != "quic" {
		t.Fatalf("udp_relay_mode = %q, want quic", q.Get("udp_relay_mode"))
	}
	if q.Get("zero_rtt_handshake") != "0" {
		t.Fatalf("zero_rtt_handshake = %q, want 0", q.Get("zero_rtt_handshake"))
	}
}

func TestGenTuicLinkExternalProxyFanOut(t *testing.T) {
	inbound := &model.Inbound{
		Listen:         "0.0.0.0",
		Port:           8443,
		Protocol:       model.TUIC,
		Remark:         "tuic-base",
		Settings:       `{"server":{"certificate":"/path/cert","private_key":"/path/key"},"clients":[{"uuid":"11111111-1111-1111-1111-111111111111","password":"testpassword","email":"user@test"}]}`,
		StreamSettings: `{"externalProxy":[{"dest":"host1.example.com","port":9443,"remark":"US"},{"dest":"host2.example.com","port":10443,"remark":"EU","allowInsecure":true}]}`,
	}

	s := &SubService{}
	links := s.genTuicLink(inbound, "user@test")
	lines := strings.Split(strings.TrimSpace(links), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 links for externalProxy fan-out, got %d:\n%s", len(lines), links)
	}

	u1, err := url.Parse(lines[0])
	if err != nil {
		t.Fatalf("first link does not parse: %v", err)
	}
	if u1.Host != "host1.example.com:9443" {
		t.Fatalf("first host = %q, want host1.example.com:9443", u1.Host)
	}
	if !strings.Contains(u1.Fragment, "US") {
		t.Fatalf("first fragment = %q, want to contain US", u1.Fragment)
	}
	if u1.Query().Get("allow_insecure") != "0" {
		t.Fatalf("first allow_insecure = %q, want 0", u1.Query().Get("allow_insecure"))
	}
	if u1.Query().Has("allowInsecure") {
		t.Fatalf("first link should not have allowInsecure")
	}

	u2, err := url.Parse(lines[1])
	if err != nil {
		t.Fatalf("second link does not parse: %v", err)
	}
	if u2.Host != "host2.example.com:10443" {
		t.Fatalf("second host = %q, want host2.example.com:10443", u2.Host)
	}
	if !strings.Contains(u2.Fragment, "EU") {
		t.Fatalf("second fragment = %q, want to contain EU", u2.Fragment)
	}
	if u2.Query().Get("allow_insecure") != "1" {
		t.Fatalf("second allow_insecure = %q, want 1", u2.Query().Get("allow_insecure"))
	}
	if u2.Query().Has("allowInsecure") {
		t.Fatalf("second link should not have allowInsecure")
	}
}

func TestBuildTuicProxy_ExternalProxyOverrides(t *testing.T) {
	svc := &SubClashService{SubService: &SubService{address: "sub.example.com"}}
	inbound := &model.Inbound{
		Listen:   "198.51.100.1",
		Port:     8443,
		Protocol: model.TUIC,
		Remark:   "tuic-base",
		Settings: `{"server":{"certificate":"/path/cert","private_key":"/path/key","congestion_control":"new_reno","udp_relay_mode":"quic","sni":"base.example.com","alpn":["h3"]},"clients":[{"uuid":"11111111-1111-1111-1111-111111111111","password":"testpassword","email":"user@test"}]}`,
	}
	client := model.Client{Email: "user@test"}

	// 1. Without overrides from ep
	baseProxy := svc.buildTuicProxy(svc.SubService, inbound, client, nil)
	if baseProxy == nil {
		t.Fatal("baseProxy is nil")
	}
	if baseProxy["sni"] != "base.example.com" {
		t.Fatalf("base sni = %v, want base.example.com", baseProxy["sni"])
	}
	if !reflect.DeepEqual(baseProxy["alpn"], []string{"h3"}) {
		t.Fatalf("base alpn = %v, want [h3]", baseProxy["alpn"])
	}
	if baseProxy["congestion-controller"] != "new_reno" {
		t.Fatalf("base congestion controller = %v, want new_reno", baseProxy["congestion-controller"])
	}
	if baseProxy["udp-relay-mode"] != "quic" {
		t.Fatalf("base UDP relay mode = %v, want quic", baseProxy["udp-relay-mode"])
	}
	if _, ok := baseProxy["skip-cert-verify"]; ok {
		t.Fatalf("base skip-cert-verify should not be set")
	}

	// 2. With overrides from ep
	ep := map[string]any{
		"dest":          "custom.example.com",
		"port":          float64(9443),
		"remark":        "custom-node",
		"sni":           "custom.sni.com",
		"alpn":          "h3,spdy/3.1",
		"allowInsecure": true,
	}
	proxy := svc.buildTuicProxy(svc.SubService, inbound, client, ep)
	if proxy == nil {
		t.Fatal("proxy is nil")
	}
	if proxy["sni"] != "custom.sni.com" {
		t.Fatalf("sni = %v, want custom.sni.com", proxy["sni"])
	}
	if !reflect.DeepEqual(proxy["alpn"], []string{"h3", "spdy/3.1"}) {
		t.Fatalf("alpn = %v, want [h3 spdy/3.1]", proxy["alpn"])
	}
	if proxy["skip-cert-verify"] != true {
		t.Fatalf("skip-cert-verify = %v, want true", proxy["skip-cert-verify"])
	}
}

// Disabled TUIC clients must never receive a tuic:// link, and enabled clients
// must use the inbound-settings credentials the TUIC sidecar authenticates against.
func TestGenTuicLinkDisabledClientOmitted(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "tuic_disabled.db"))
	service.InvalidateAllInboundMeta()
	service.InvalidateSettingsCache()
	db := database.GetDB()
	provider := NewLinkProvider()
	service.RegisterSubLinkProvider(provider)

	enabledRec := model.ClientRecord{
		Email:    "enabled-tuic@x",
		UUID:     "11111111-1111-4111-8111-111111111111",
		Password: "table-password",
		SubID:    "tuic-enabled-sub",
		Enable:   true,
	}
	disabledRec := model.ClientRecord{
		Email:    "disabled-tuic@x",
		UUID:     "22222222-2222-4222-8222-222222222222",
		Password: "disabled-password",
		SubID:    "tuic-disabled-sub",
		Enable:   false,
	}
	if err := db.Create(&enabledRec).Error; err != nil {
		t.Fatalf("create enabled client: %v", err)
	}
	if err := db.Create(&disabledRec).Error; err != nil {
		t.Fatalf("create disabled client: %v", err)
	}

	inbound := model.Inbound{
		UserId:   1,
		Remark:   "tuic-elig",
		Enable:   true,
		Listen:   "198.51.100.1",
		Port:     8443,
		Protocol: model.TUIC,
		Tag:      "in-tuic-elig",
		Settings: `{"server":{"certificate":"/path/cert","private_key":"/path/key","congestion_control":"bbr","udp_relay_mode":"native","sni":"tuic.example.com","alpn":["h3"]},"clients":[{"uuid":"11111111-1111-4111-8111-111111111111","password":"sidecar-password","email":"enabled-tuic@x","enable":true},{"uuid":"22222222-2222-4222-8222-222222222222","password":"disabled-password","email":"disabled-tuic@x","enable":false}]}`,
	}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatalf("create tuic inbound: %v", err)
	}
	for _, cid := range []int{enabledRec.Id, disabledRec.Id} {
		if err := db.Create(&model.ClientInbound{ClientId: cid, InboundId: inbound.Id}).Error; err != nil {
			t.Fatalf("create link for client %d: %v", cid, err)
		}
	}

	// Raw subscription path must omit disabled TUIC clients and keep sidecar credentials.
	baseSub := NewSubService("")
	t.Cleanup(baseSub.enableSettingsCache())

	reqDisabled := baseSub.ForRequest("example.com")
	reqDisabled.subscriptionBody = true
	disabledSubLinks, _, _, _, err := reqDisabled.getSubs(disabledRec.SubID)
	if err != nil {
		t.Fatalf("getSubs(disabled): %v", err)
	}
	for _, raw := range disabledSubLinks {
		if strings.TrimSpace(raw) != "" {
			t.Fatalf("disabled TUIC client received raw sub link: %q", raw)
		}
	}
	if subLinks, err := provider.SubLinksForSubId("example.com", disabledRec.SubID); err != nil || len(subLinks) != 0 {
		t.Fatalf("SubLinksForSubId(disabled) = (%q, %v), want empty", subLinks, err)
	}

	reqEnabled := baseSub.ForRequest("example.com")
	reqEnabled.subscriptionBody = true
	enabledSubLinks, _, _, _, err := reqEnabled.getSubs(enabledRec.SubID)
	if err != nil {
		t.Fatalf("getSubs(enabled): %v", err)
	}
	if len(enabledSubLinks) != 1 {
		t.Fatalf("enabled TUIC raw sub links = %v, want 1 link", enabledSubLinks)
	}
	u, err := url.Parse(enabledSubLinks[0])
	if err != nil {
		t.Fatalf("parse enabled sub link %q: %v", enabledSubLinks[0], err)
	}
	if pw, ok := u.User.Password(); !ok || pw != "sidecar-password" {
		t.Fatalf("raw sub TUIC password = (%q, %v), want sidecar-password", pw, ok)
	}

	// Panel/Telegram link paths (LinksForClientInbounds and GetAllClientLinks) must match.
	if got := provider.LinksForClientInbounds("example.com", []*model.Inbound{&inbound}, &disabledRec, nil); len(got) != 0 {
		t.Fatalf("LinksForClientInbounds(disabled) = %v, want empty", got)
	}
	inboundSvc := &service.InboundService{}
	if got, err := inboundSvc.GetAllClientLinks("example.com", disabledRec.Email); err != nil || len(got) != 0 {
		t.Fatalf("GetAllClientLinks(disabled) = (%v, %v), want empty", got, err)
	}
	gotEnabled, err := inboundSvc.GetAllClientLinks("example.com", enabledRec.Email)
	if err != nil || len(gotEnabled) != 1 {
		t.Fatalf("GetAllClientLinks(enabled) = (%v, %v), want 1 link", gotEnabled, err)
	}
	u2, err := url.Parse(gotEnabled[0])
	if err != nil {
		t.Fatalf("parse GetAllClientLinks URL %q: %v", gotEnabled[0], err)
	}
	if pw, ok := u2.User.Password(); !ok || pw != "sidecar-password" {
		t.Fatalf("GetAllClientLinks TUIC password = (%q, %v), want sidecar-password", pw, ok)
	}
}
