package tgbot

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func limitDevices(t *testing.T, email string, limit int) {
	t.Helper()
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).UpdateColumn("limit_hwid", limit).Error; err != nil {
		t.Fatalf("set device limit: %v", err)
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
		{name: "home", draw: func() { tb.screenClientHome(4242, 4242) }, kept: `"client_sub_links"`},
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
