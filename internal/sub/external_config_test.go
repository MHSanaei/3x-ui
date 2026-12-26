package sub

import (
	"encoding/base64"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-json"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestApplyRemarkToLinkRewritesFragment(t *testing.T) {
	link := "vless://uuid@example.com:443?security=reality&pbk=abc&sid=12#old-name"
	out := applyRemarkToLink(link, "DE-Provider")
	u, err := url.Parse(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if u.Fragment != "DE-Provider" {
		t.Fatalf("fragment = %q, want DE-Provider", u.Fragment)
	}
	// Everything before the fragment must be byte-for-byte preserved.
	if !strings.HasPrefix(out, "vless://uuid@example.com:443?security=reality&pbk=abc&sid=12#") {
		t.Fatalf("link body altered: %s", out)
	}
}

func TestApplyRemarkToLinkVmessSetsPs(t *testing.T) {
	payload := map[string]any{"v": "2", "ps": "old", "add": "1.2.3.4", "port": "443", "id": "uuid"}
	b, _ := json.Marshal(payload)
	link := "vmess://" + base64.StdEncoding.EncodeToString(b)

	out := applyRemarkToLink(link, "NL-Node")
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(out, "vmess://"))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["ps"] != "NL-Node" {
		t.Fatalf("ps = %v, want NL-Node", got["ps"])
	}
	if got["id"] != "uuid" {
		t.Fatalf("credentials lost: %v", got)
	}
}

func TestApplyRemarkEmptyKeepsLinkVerbatim(t *testing.T) {
	link := "trojan://pass@1.2.3.4:8443?security=tls#orig"
	if out := applyRemarkToLink(link, ""); out != link {
		t.Fatalf("empty remark altered link: %s", out)
	}
}

func TestParsedExternalOutboundTagsProxy(t *testing.T) {
	link := "vless://uuid@example.com:443?type=tcp&security=reality&pbk=abc&sid=12&fp=chrome#srv"
	data := parsedExternalOutbound(link)
	if data == nil {
		t.Fatal("expected an outbound, got nil")
	}
	var ob map[string]any
	if err := json.Unmarshal(data, &ob); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if ob["tag"] != "proxy" {
		t.Fatalf("tag = %v, want proxy", ob["tag"])
	}
	if ob["protocol"] != "vless" {
		t.Fatalf("protocol = %v, want vless", ob["protocol"])
	}
}

func TestDecodeSubscriptionBodyBase64(t *testing.T) {
	plain := "vless://uuid@a.com:443#one\ntrojan://pw@b.com:8443#two\n"
	body := []byte(base64.StdEncoding.EncodeToString([]byte(plain)))
	links := decodeSubscriptionBody(body)
	if len(links) != 2 || links[0] != "vless://uuid@a.com:443#one" || links[1] != "trojan://pw@b.com:8443#two" {
		t.Fatalf("decoded links = %#v", links)
	}
}

func TestDecodeSubscriptionBodyPlainSkipsComments(t *testing.T) {
	body := []byte("# header\nvmess://abc\n\nnot-a-link\nss://def#x\n")
	links := decodeSubscriptionBody(body)
	if len(links) != 2 || links[0] != "vmess://abc" || links[1] != "ss://def#x" {
		t.Fatalf("decoded links = %#v", links)
	}
}

func TestExpandEntryLinkAppliesRemark(t *testing.T) {
	got := expandEntry(externalLinkEntry{Kind: model.ExternalLinkKindLink, Value: "trojan://pw@b.com:8443#orig", Remark: "DE"})
	if len(got) != 1 || got[0].Name != "DE" {
		t.Fatalf("expandEntry = %#v", got)
	}
}

func TestExpandEntrySubscriptionAppliesNamePrefix(t *testing.T) {
	const subURL = "https://provider.example/sub-prefix"
	subscriptionCache.Lock()
	subscriptionCache.m[subURL] = subscriptionCacheEntry{
		links:     []string{"trojan://pw@b.com:8443#HK-01"},
		fetchedAt: time.Now(),
	}
	subscriptionCache.Unlock()
	t.Cleanup(func() {
		subscriptionCache.Lock()
		delete(subscriptionCache.m, subURL)
		subscriptionCache.Unlock()
	})

	got := expandEntry(externalLinkEntry{
		Kind:       model.ExternalLinkKindSubscription,
		Value:      subURL,
		NamePrefix: "[zjh] ",
		Email:      "zjh",
	})
	if len(got) != 1 || got[0].Name != "[zjh] HK-01" {
		t.Fatalf("expandEntry = %#v", got)
	}
}

func TestExpandEntryLinkFallsBackToOriginalName(t *testing.T) {
	got := expandEntry(externalLinkEntry{Kind: model.ExternalLinkKindLink, Value: "trojan://pw@b.com:8443#orig", Remark: ""})
	if len(got) != 1 || got[0].Name != "orig" {
		t.Fatalf("expandEntry empty remark = %#v, want Name=orig", got)
	}
}

func TestLinkDisplayName(t *testing.T) {
	payload := map[string]any{"v": "2", "ps": "NL-Node", "add": "1.2.3.4", "port": "443", "id": "uuid"}
	b, _ := json.Marshal(payload)
	vmess := "vmess://" + base64.StdEncoding.EncodeToString(b)

	cases := []struct {
		link string
		want string
	}{
		{"vless://uuid@a.com:443#one", "one"},
		{"trojan://pw@b.com:8443#" + url.PathEscape("DE Node"), "DE Node"},
		{vmess, "NL-Node"},
		{"ss://def", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := linkDisplayName(c.link); got != c.want {
			t.Errorf("linkDisplayName(%q) = %q, want %q", c.link, got, c.want)
		}
	}
}

func TestClashProxyFromExternalTrojanReality(t *testing.T) {
	link := "trojan://provider-pass@37.27.201.56:8443?type=tcp&security=reality&sni=aws.amazon.com&pbk=PBK&sid=298b44&fp=chrome#srv"
	svc := NewSubClashService(false, "", false, NewSubService(""))
	proxy := svc.clashProxyFromExternal(link, "DE-Provider")
	if proxy == nil {
		t.Fatal("expected a clash proxy, got nil")
	}
	if proxy["type"] != "trojan" {
		t.Fatalf("type = %v, want trojan", proxy["type"])
	}
	if proxy["server"] != "37.27.201.56" {
		t.Fatalf("server = %v", proxy["server"])
	}
	if proxy["password"] != "provider-pass" {
		t.Fatalf("password = %v", proxy["password"])
	}
	if proxy["name"] != "DE-Provider" {
		t.Fatalf("name = %v", proxy["name"])
	}
	if proxy["tls"] != true {
		t.Fatalf("expected reality→tls true, got %v", proxy["tls"])
	}
}

// Only server links pass: an app deeplink or a plain URL from the provider would reach the
// subscriber's app as a directive (a routing profile, an import) the operator never chose.
func TestDecodeSubscriptionBodyKeepsOnlyServerShareLinks(t *testing.T) {
	body := []byte("VLESS://u@a:1#a\nincy://autorouting/onadd/https://p.example/r.json\nhttps://p.example/page\n" +
		"happ://routing/add/x\nvpn://payload\ntuic://u:p@a:1#t\nhy2://p@a:1#h\nmasque://a:1?type=masque#m\nnot a link://x\n")
	got := decodeSubscriptionBody(body)
	want := []string{"VLESS://u@a:1#a", "vpn://payload", "tuic://u:p@a:1#t", "hy2://p@a:1#h", "masque://a:1?type=masque#m"}
	if !slices.Equal(got, want) {
		t.Fatalf("decoded links = %q, want %q", got, want)
	}
}

func TestCustomExternalLinkIncludedInRawAndSkippedInJsonAndClash(t *testing.T) {
	initSubDB(t)
	db := database.GetDB()

	rec := &model.ClientRecord{Email: "custom@x", SubID: "custom-mixed", UUID: "custom-uuid", Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("seed client: %v", err)
	}
	vlessLink := "vless://11111111-1111-1111-1111-111111111111@example.com:443?type=tcp&security=reality&pbk=abc&sid=12&fp=chrome#orig"
	dnstLink := "dnst://payload?domain=tun.example&mtu=1280#old-dns"
	anytlsLink := "anytls://secret@example.net:443?sni=example.net"
	if err := (&service.ClientService{}).SetExternalLinksForRecord(rec.Id, []service.ExternalLinkInput{
		{Kind: model.ExternalLinkKindLink, Value: vlessLink, Remark: "Standard-VLESS"},
		{Kind: model.ExternalLinkKindLink, Value: dnstLink, Remark: "Custom DNS"},
		{Kind: model.ExternalLinkKindLink, Value: anytlsLink, Remark: "AnyTLS-Node"},
	}); err != nil {
		t.Fatalf("set external links: %v", err)
	}

	base := NewSubService("")

	// Raw/base64 subscription must include all links with properly rewritten #remarks.
	links, _, _, _, err := base.ForRequest("sub.example.com").GetSubs("custom-mixed", "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs err = %v", err)
	}
	if len(links) != 3 {
		t.Fatalf("GetSubs count = %d, want 3: %#v", len(links), links)
	}
	if want := "dnst://payload?domain=tun.example&mtu=1280#Custom%20DNS"; links[1] != want {
		t.Fatalf("custom dnst link = %q, want %q", links[1], want)
	}
	if want := "anytls://secret@example.net:443?sni=example.net#AnyTLS-Node"; links[2] != want {
		t.Fatalf("custom anytls link = %q, want %q", links[2], want)
	}

	// JSON subscription must skip custom schemes cleanly and still render the standard link.
	jsonOut, _, err := NewSubJsonService("", "", "", "", base).GetJson("custom-mixed", "sub.example.com", true)
	if err != nil {
		t.Fatalf("GetJson err = %v", err)
	}
	var configs []map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &configs); err != nil {
		t.Fatalf("unmarshal GetJson: %v; body=%s", err, jsonOut)
	}
	if len(configs) != 1 || configs[0]["remarks"] != "Standard-VLESS" {
		t.Fatalf("GetJson configs = %#v, want only Standard-VLESS", configs)
	}

	// Clash YAML must skip custom schemes cleanly and still render the standard proxy.
	clashOut, _, err := NewSubClashService(false, "", false, base).GetClash("custom-mixed", "sub.example.com")
	if err != nil {
		t.Fatalf("GetClash err = %v", err)
	}
	if !strings.Contains(clashOut, "Standard-VLESS") {
		t.Fatalf("GetClash missing Standard-VLESS: %s", clashOut)
	}
	if strings.Contains(clashOut, "Custom DNS") || strings.Contains(clashOut, "AnyTLS-Node") {
		t.Fatalf("GetClash should skip custom schemes: %s", clashOut)
	}
}

func TestCustomOnlyExternalLinkSubDoesNotErrorInJsonOrClash(t *testing.T) {
	initSubDB(t)
	db := database.GetDB()

	rec := &model.ClientRecord{Email: "custom-only@x", SubID: "custom-only", UUID: "custom-only-uuid", Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("seed client: %v", err)
	}
	if err := (&service.ClientService{}).SetExternalLinksForRecord(rec.Id, []service.ExternalLinkInput{
		{
			Kind:   model.ExternalLinkKindLink,
			Value:  "tuic://uuid:pass@example.com:443?alpn=h3#orig",
			Remark: "TUIC-Only",
		},
	}); err != nil {
		t.Fatalf("set external links: %v", err)
	}

	base := NewSubService("")

	links, _, _, _, err := base.ForRequest("sub.example.com").GetSubs("custom-only", "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs err = %v", err)
	}
	if len(links) != 1 || links[0] != "tuic://uuid:pass@example.com:443?alpn=h3#TUIC-Only" {
		t.Fatalf("GetSubs = %#v", links)
	}

	if jsonOut, _, err := NewSubJsonService("", "", "", "", base).GetJson("custom-only", "sub.example.com", true); err != nil || jsonOut != "" {
		t.Fatalf("GetJson = (%q, %v), want empty without error", jsonOut, err)
	}
	if clashOut, _, err := NewSubClashService(false, "", false, base).GetClash("custom-only", "sub.example.com"); err != nil || clashOut != "" {
		t.Fatalf("GetClash = (%q, %v), want empty without error", clashOut, err)
	}
}

func TestCustomExternalLinkRespectsDisabledAndExpiredOwner(t *testing.T) {
	initSubDB(t)
	db := database.GetDB()

	disabled := &model.ClientRecord{Email: "disabled-custom@x", SubID: "sub-disabled-custom", UUID: "u-dis", Enable: true}
	expired := &model.ClientRecord{Email: "expired-custom@x", SubID: "sub-expired-custom", UUID: "u-exp", Enable: true, ExpiryTime: time.Now().Add(-time.Hour).UnixMilli()}
	for _, rec := range []*model.ClientRecord{disabled, expired} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("seed client %s: %v", rec.Email, err)
		}
		if err := (&service.ClientService{}).SetExternalLinksForRecord(rec.Id, []service.ExternalLinkInput{
			{Kind: model.ExternalLinkKindLink, Value: "dnst://payload?k=v", Remark: "Custom"},
		}); err != nil {
			t.Fatalf("set custom link for %s: %v", rec.Email, err)
		}
	}
	if err := db.Model(disabled).Update("enable", false).Error; err != nil {
		t.Fatalf("disable client: %v", err)
	}

	base := NewSubService("")
	for _, subID := range []string{disabled.SubID, expired.SubID} {
		links, _, _, _, err := base.ForRequest("sub.example.com").GetSubs(subID, "sub.example.com")
		if err != nil {
			t.Fatalf("GetSubs(%s) err = %v", subID, err)
		}
		if len(links) != 0 {
			t.Fatalf("GetSubs(%s) = %#v, want empty for inactive owner", subID, links)
		}
	}
}
