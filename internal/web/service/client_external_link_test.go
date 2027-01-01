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

// A refused row is named by its position: the value holds what opens the link, and errors are logged.
func TestSetExternalLinksNamesARefusedRowByPosition(t *testing.T) {
	good := ExternalLinkInput{Kind: model.ExternalLinkKindLink, Value: "trojan://pw@example.com:443#good"}
	for _, tc := range []struct {
		name string
		row  ExternalLinkInput
		want string
	}{
		{
			"negative expiry",
			ExternalLinkInput{Kind: model.ExternalLinkKindLink, Value: "trojan://pw@example.com:443#neg", ExpiryTime: -86400000},
			"external link #2: expiryTime must be 0 (never) or a future unix millisecond timestamp",
		},
		{
			"subscription without a web address",
			ExternalLinkInput{Kind: model.ExternalLinkKindSubscription, Value: "ftp://user:pw@example.com/sub"},
			"external subscription #2 must be an http(s) URL",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			svc := &ClientService{}
			rec := model.ClientRecord{Email: "refused@example.com", SubID: "sub-refused", UUID: "uuid", Enable: true}
			if err := database.GetDB().Create(&rec).Error; err != nil {
				t.Fatal(err)
			}

			err := svc.SetExternalLinksForRecord(rec.Id, []ExternalLinkInput{good, tc.row})
			if err == nil || strings.TrimSpace(err.Error()) != tc.want {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if rows, err := svc.GetExternalLinksForRecord(rec.Id); err != nil || len(rows) != 0 {
				t.Errorf("rows = %+v, %v; want the refused save to store nothing", rows, err)
			}
		})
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
