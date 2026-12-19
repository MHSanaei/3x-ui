package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestSetExternalLinksPersistsEnableState(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	svc := &ClientService{}

	rec := model.ClientRecord{Email: "links@example.com", SubID: "sub-links", UUID: "uuid", Enable: true}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}

	if err := svc.SetExternalLinksForRecord(rec.Id, []ExternalLinkInput{
		{Kind: model.ExternalLinkKindLink, Value: "trojan://pw@example.com:443#on", Remark: "Primary", Enable: new(true), ExpiryTime: 1767225600000},
		{Kind: model.ExternalLinkKindSubscription, Value: "https://provider.example/sub", Remark: "Provider", Enable: new(false), NamePrefix: "[zjh] "},
		{Kind: model.ExternalLinkKindLink, Value: "trojan://pw@example.net:443#default"},
	}); err != nil {
		t.Fatalf("set external links: %v", err)
	}

	rows, err := svc.GetExternalLinksForRecord(rec.Id)
	if err != nil {
		t.Fatalf("get external links: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	if rows[0].Enable == nil || *rows[0].Enable != true {
		t.Fatalf("first row enable = %#v, want true", rows[0].Enable)
	}
	if rows[1].Enable == nil || *rows[1].Enable != false {
		t.Fatalf("second row enable = %#v, want false", rows[1].Enable)
	}
	if rows[2].Enable == nil || *rows[2].Enable != true {
		t.Fatalf("omitted enable should default true, got %#v", rows[2].Enable)
	}
	if rows[0].Remark != "Primary" || rows[0].ExpiryTime != 1767225600000 {
		t.Fatalf("first row fields not persisted: %#v", rows[0])
	}
	if rows[1].Remark != "Provider" || rows[1].NamePrefix != "[zjh] " {
		t.Fatalf("subscription fields not persisted: %#v", rows[1])
	}
}

func TestSetExternalLinksPreservesFetchStatus(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	svc := &ClientService{}

	rec := model.ClientRecord{Email: "status@example.com", SubID: "sub-status", UUID: "uuid", Enable: true}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	row := model.ClientExternalLink{
		ClientId:       rec.Id,
		Kind:           model.ExternalLinkKindSubscription,
		Value:          "https://provider.example/sub",
		Remark:         "old",
		LastFetchAt:    1767220000000,
		LastFetchError: "timeout",
		SortIndex:      0,
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatalf("create external link: %v", err)
	}

	if err := svc.SetExternalLinksForRecord(rec.Id, []ExternalLinkInput{
		{Kind: row.Kind, Value: row.Value, Remark: "new", Enable: new(true)},
	}); err != nil {
		t.Fatalf("set external links: %v", err)
	}

	rows, err := svc.GetExternalLinksForRecord(rec.Id)
	if err != nil {
		t.Fatalf("get external links: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if rows[0].LastFetchAt != row.LastFetchAt || rows[0].LastFetchError != row.LastFetchError {
		t.Fatalf("fetch status not preserved: %#v", rows[0])
	}
	if rows[0].Remark != "new" {
		t.Fatalf("editable fields not updated: %#v", rows[0])
	}
}

func TestSetExternalLinksRejectsNegativeExpiry(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	svc := &ClientService{}

	rec := model.ClientRecord{Email: "negative@example.com", SubID: "sub-negative", UUID: "uuid", Enable: true}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}

	err := svc.SetExternalLinksForRecord(rec.Id, []ExternalLinkInput{
		{Kind: model.ExternalLinkKindLink, Value: "trojan://pw@example.com:443#neg", ExpiryTime: -86400000},
	})
	want := "external link expiryTime must be 0 (never) or a future unix millisecond timestamp: trojan://pw@example.com:443#neg\n"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}

	rows, err := svc.GetExternalLinksForRecord(rec.Id)
	if err != nil {
		t.Fatalf("get external links: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows = %d, want the rejected save to persist nothing", len(rows))
	}
}

// A link with a known scheme but a broken body is refused before any saved row is replaced.
func TestSetExternalLinksRefusesABrokenLinkBeforeReplacingAny(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	svc := &ClientService{}

	rec := model.ClientRecord{Email: "broken@example.com", SubID: "sub-broken", UUID: "uuid", Enable: true}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	kept := model.ClientExternalLink{ClientId: rec.Id, Kind: model.ExternalLinkKindLink, Value: "trojan://pw@kept.example:443#kept"}
	if err := db.Create(&kept).Error; err != nil {
		t.Fatalf("create external link: %v", err)
	}

	err := svc.SetExternalLinksForRecord(rec.Id, []ExternalLinkInput{
		{Kind: model.ExternalLinkKindLink, Value: "trojan://pw@new.example:443#new"},
		{Kind: model.ExternalLinkKindLink, Value: "vless://secret-id@exa%zzmple.com:443"},
	})
	if err == nil || !strings.Contains(err.Error(), "share link #2") || strings.Contains(err.Error(), "secret-id") {
		t.Fatalf("err = %v, want the second link named by position only", err)
	}

	rows, err := svc.GetExternalLinksForRecord(rec.Id)
	if err != nil {
		t.Fatalf("get external links: %v", err)
	}
	if len(rows) != 1 || rows[0].Value != kept.Value {
		t.Fatalf("rows = %+v, want the saved link untouched", rows)
	}
}

func TestSetExternalLinksAcceptsValidCustomSchemes(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	svc := &ClientService{}

	rec := model.ClientRecord{Email: "custom@example.com", SubID: "sub-custom", UUID: "uuid", Enable: true}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}

	inputs := []ExternalLinkInput{
		{Kind: model.ExternalLinkKindLink, Value: "dnst://payload?k=v#dns-node", Remark: "DNS Tunnel"},
		{Kind: model.ExternalLinkKindLink, Value: "tuic://uuid:pass@example.com:443?alpn=h3#tuic-node", Remark: "TUIC"},
		{Kind: model.ExternalLinkKindLink, Value: "anytls://pass@example.com:443#anytls-node", Remark: "AnyTLS"},
		{Kind: model.ExternalLinkKindLink, Value: "custom+v2://host.example:8443/path?a=1#c2"},
		{Kind: model.ExternalLinkKindLink, Value: "my-proto.1://token@example.com:443"},
	}
	if err := svc.SetExternalLinksForRecord(rec.Id, inputs); err != nil {
		t.Fatalf("set custom external links: %v", err)
	}

	rows, err := svc.GetExternalLinksForRecord(rec.Id)
	if err != nil {
		t.Fatalf("get external links: %v", err)
	}
	if len(rows) != len(inputs) {
		t.Fatalf("rows = %d, want %d", len(rows), len(inputs))
	}
	for i, in := range inputs {
		if rows[i].Value != in.Value || rows[i].Kind != model.ExternalLinkKindLink {
			t.Fatalf("row[%d] = %+v, want value %q", i, rows[i], in.Value)
		}
	}
}

func TestNormalizeExternalLinksRejectsBrokenKnownSchemes(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"broken vless escape", "vless://id@exa%zzmple.com:443"},
		{"broken vless ipv6", "vless://[::1"},
		{"broken vmess base64", "vmess://not-base64"},
		{"broken trojan escape", "trojan://pw@exa%zzmple.com:443"},
		{"broken ss legacy", "ss://not-valid-base64"},
		{"broken hy2 escape", "hy2://pw@exa%zzmple.com:443"},
		{"broken wg escape", "wg://key@exa%zzmple.com:51820"},
		{"uppercase vless", "VLESS://id@example.com:443"},
		{"mixed-case vmess", "VMess://not-base64"},
		{"mixed-case trojan", "Trojan://pw@example.com:443"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := normalizeExternalLinks([]ExternalLinkInput{
				{Kind: model.ExternalLinkKindLink, Value: tc.value},
			}); err == nil {
				t.Fatalf("normalizeExternalLinks(%q) succeeded, want error", tc.value)
			}
		})
	}
}

func TestNormalizeExternalLinksRejectsInvalidOrDangerousCustomSchemes(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"http as pasted link", "http://example.com/sub"},
		{"https as pasted link", "https://example.com/sub"},
		{"uppercase https", "HTTPS://example.com/sub"},
		{"javascript", "javascript://alert(1)"},
		{"mixed-case javascript", "JavaScript://alert(1)"},
		{"data", "data://text/plain;base64,SGVsbG8="},
		{"file", "file:///etc/passwd"},
		{"mailto", "mailto://user@example.com"},
		{"ftp", "ftp://example.com/file"},
		{"blob", "blob://example.com/id"},
		{"about", "about://blank"},
		{"missing separator", "dnst:payload"},
		{"plain text", "not-a-link"},
		{"empty body", "dnst://"},
		{"leading digit scheme", "123://host:443"},
		{"underscore in scheme", "bad_scheme://host:443"},
		{"leading plus scheme", "+custom://host:443"},
		{"contains space", "dnst://host example:443"},
		{"contains crlf", "dnst://host\r\nvless://id@example.com:443"},
		{"contains newline", "dnst://host\nfoo"},
		{"contains tab", "dnst://host\tfoo"},
		{"contains control nul", "dnst://host\x00foo"},
		{"contains control del", "dnst://host\x7ffoo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := normalizeExternalLinks([]ExternalLinkInput{
				{Kind: model.ExternalLinkKindLink, Value: tc.value},
			}); err == nil {
				t.Fatalf("normalizeExternalLinks(%q) succeeded, want error", tc.value)
			}
		})
	}
}
