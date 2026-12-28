package tgbot

import (
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func limitDevices(t *testing.T, email string, limit int) {
	t.Helper()
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).UpdateColumn("limit_hwid", limit).Error; err != nil {
		t.Fatalf("set device limit: %v", err)
	}
}

// addMTProtoInbound attaches an MTProto inbound, a config people import into Telegram by hand.
func addMTProtoInbound(t *testing.T, email string) {
	t.Helper()
	db := database.GetDB()
	var rec model.ClientRecord
	if err := db.Where("email = ?", email).First(&rec).Error; err != nil {
		t.Fatalf("load client: %v", err)
	}
	const secret = "ee8196fe6ed8b637d001f91d6952cfcdf07777772e636c6f7564666c6172652e636f6d"
	if err := db.Model(&rec).UpdateColumn("secret", secret).Error; err != nil {
		t.Fatalf("set mtproto secret: %v", err)
	}
	ib := &model.Inbound{UserId: 1, Tag: "hand-mtproto", Enable: true, Port: 8443, Protocol: model.MTProto, Settings: `{"fakeTlsDomain":"www.cloudflare.com","clients":[]}`}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("seed mtproto inbound: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: ib.Id}).Error; err != nil {
		t.Fatalf("attach mtproto inbound: %v", err)
	}
}

// Opted in, the bot gives a device-limited customer the configs the subscription page keeps:
// those imported by hand, never one an app fetches through the device check.
func TestCustomerGetsHandImportedConfigsUnderDeviceLimitWhenOptedIn(t *testing.T) {
	for _, tc := range []struct {
		name         string
		manualImport string
		wantMTProto  bool
	}{
		{name: "setting off", manualImport: "false", wantMTProto: false},
		{name: "setting on", manualImport: "true", wantMTProto: true},
		// A setting that cannot be read sends nothing rather than every config.
		{name: "setting unreadable", manualImport: "not-a-bool", wantMTProto: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := recordingBotServer(t)
			tb := initReportDB(t)
			setTestAdmins(t)
			seedLinkedClient(t, 4242, "lim@x", "Alpha")
			addMTProtoInbound(t, "lim@x")
			limitDevices(t, "lim@x", 2)
			if err := database.GetDB().Create(&model.Setting{Key: "subHwidManualImportOnPage", Value: tc.manualImport}).Error; err != nil {
				t.Fatalf("set subHwidManualImportOnPage: %v", err)
			}

			tb.screenIndividualLinks(4242, "lim@x")

			got := strings.Join(sent(), "\n")
			if len(sent()) != 1 || strings.Contains(got, "vless://") || strings.Contains(got, "tg://proxy") != tc.wantMTProto {
				t.Fatalf("bot sent %q, want MTProto = %v and no VLESS", got, tc.wantMTProto)
			}
		})
	}
}

// changeDuringBuild runs change once, while the bot reads the clients' traffic to build their links.
func changeDuringBuild(t *testing.T, change func(db *gorm.DB) error) {
	t.Helper()
	var once sync.Once
	const callback = "test:change_access_during_build"
	err := database.GetDB().Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table != "client_traffics" || !strings.Contains(tx.Statement.SQL.String(), "email IN") {
			return
		}
		once.Do(func() {
			if err := change(database.GetDB()); err != nil {
				t.Errorf("change access during build: %v", err)
			}
		})
	})
	if err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = database.GetDB().Callback().Query().Remove(callback) })
}

// Access is decided again once the links are built, as on the sub page: a reply in flight
// sends nothing the operator has just withheld.
func TestIndividualLinksRecheckAccessAfterBuilding(t *testing.T) {
	for _, tc := range []struct {
		name         string
		limit        int
		manualImport string
		change       func(db *gorm.DB) error
	}{
		{
			name: "setting turned off", limit: 2, manualImport: "true",
			change: func(db *gorm.DB) error {
				return db.Model(&model.Setting{}).Where("key = ?", "subHwidManualImportOnPage").Update("value", "false").Error
			},
		},
		{
			name: "device limit added", manualImport: "true",
			change: func(db *gorm.DB) error {
				return db.Model(&model.ClientRecord{}).Where("email = ?", "lim@x").UpdateColumn("limit_hwid", 2).Error
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := recordingBotServer(t)
			tb := initReportDB(t)
			setTestAdmins(t)
			seedLinkedClient(t, 4242, "lim@x", "Alpha")
			addMTProtoInbound(t, "lim@x")
			limitDevices(t, "lim@x", tc.limit)
			if err := database.GetDB().Create(&model.Setting{Key: "subHwidManualImportOnPage", Value: tc.manualImport}).Error; err != nil {
				t.Fatalf("set subHwidManualImportOnPage: %v", err)
			}
			changed := false
			changeDuringBuild(t, func(db *gorm.DB) error {
				changed = true
				return tc.change(db)
			})

			tb.screenIndividualLinks(4242, "lim@x")

			got := strings.Join(sent(), "\n")
			if !changed {
				t.Fatal("access did not change while the links were built")
			}
			if strings.Contains(got, "tg://proxy") || strings.Contains(got, "vless://") {
				t.Fatalf("bot sent %q after access was withdrawn", got)
			}
		})
	}
}

// A device-limited subscription hands its configs to registered devices only, so
// the bot keeps them from its customer; an admin is the operator and still reads them.
func TestIndividualLinksFollowDeviceLimit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		admins      []int64
		wantConfigs bool
	}{
		{name: "customer", wantConfigs: false},
		{name: "admin", admins: []int64{4242}, wantConfigs: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := recordingBotServer(t)
			tb := initReportDB(t)
			setTestAdmins(t, tc.admins...)
			seedLinkedClient(t, 4242, "lim@x", "Alpha", "Beta")
			limitDevices(t, "lim@x", 2)

			tb.screenIndividualLinks(4242, "lim@x")

			got := strings.Join(sent(), "\n")
			if len(sent()) != 1 || strings.Contains(got, "vless://") != tc.wantConfigs {
				t.Fatalf("bot sent %q, want configs = %v", got, tc.wantConfigs)
			}
		})
	}
}

// Opted in, a limited customer's screens offer configs only when a hand-imported one exists.
func TestCustomerScreensOfferHandImportedConfigsWhenOptedIn(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withMTProto bool
	}{
		{name: "with MTProto", withMTProto: true},
		{name: "without", withMTProto: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tb, _ := newScreenTgbot(t, false)
			initReportDB(t)
			setTestAdmins(t)
			seedLinkedClient(t, 4242, "lim@x", "Alpha", "Beta")
			limitDevices(t, "lim@x", 2)
			if tc.withMTProto {
				addMTProtoInbound(t, "lim@x")
			}
			if err := database.GetDB().Create(&model.Setting{Key: "subHwidManualImportOnPage", Value: "true"}).Error; err != nil {
				t.Fatalf("set subHwidManualImportOnPage: %v", err)
			}
			for name, draw := range map[string]func(){
				"home":  func() { tb.screenClientHome(4242, 4242) },
				"links": func() { tb.screenClientLinks(4242, "lim@x") },
				"qr":    func() { tb.screenClientQR(4242, "lim@x") },
			} {
				draw()
				markup := screenMarkup(t, tb, 4242)
				offered := strings.Contains(markup, "client_individual_links") || strings.Contains(markup, "client_one_link")
				want := tc.withMTProto && name != "home"
				if offered != want {
					t.Errorf("%s screen keyboard = %s, want config buttons %v", name, markup, want)
				}
			}
		})
	}
}

// A button that could only answer "no result" is not offered: the customer keeps
// the subscription URL and its QR, which the app registers a device with.
func TestCustomerScreensOfferNoConfigUnderDeviceLimit(t *testing.T) {
	tb, _ := newScreenTgbot(t, false)
	initReportDB(t)
	setTestAdmins(t)
	seedLinkedClient(t, 4242, "lim@x", "Alpha", "Beta")
	limitDevices(t, "lim@x", 2)

	for _, tc := range []struct {
		name string
		draw func()
		kept string
	}{
		{name: "home", draw: func() { tb.screenClientHome(4242, 4242) }, kept: "client_subscription lim@x"},
		{name: "links", draw: func() { tb.screenClientLinks(4242, "lim@x") }, kept: `"client_qr_links lim@x"`},
		{name: "qr", draw: func() { tb.screenClientQR(4242, "lim@x") }, kept: `"home"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.draw()
			markup := screenMarkup(t, tb, 4242)
			if strings.Contains(markup, "client_individual_links") || strings.Contains(markup, "client_one_link") || !strings.Contains(markup, tc.kept) {
				t.Fatalf("%s screen keyboard = %s, want %s and no config button", tc.name, markup, tc.kept)
			}
		})
	}
}
