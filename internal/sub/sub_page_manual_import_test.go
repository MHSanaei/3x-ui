package sub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgkern"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	pageVlessUUID    = "11111111-2222-4333-8444-555555555555"
	pageExternalLink = "trojan://external-secret@ext.example.com:443#External"
)

var pageConfigMarkers = []string{pageVlessUUID, "external-secret", "tg://proxy", "wireguard://", "vpn://"}

func loadPageClient(t *testing.T, subID string) model.ClientRecord {
	t.Helper()
	var client model.ClientRecord
	if err := database.GetDB().Where("sub_id = ?", subID).First(&client).Error; err != nil {
		t.Fatalf("load client: %v", err)
	}
	return client
}

func attachPageInbound(t *testing.T, client model.ClientRecord, ib *model.Inbound) {
	t.Helper()
	ib.UserId, ib.Enable = 1, true
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatalf("seed %s: %v", ib.Tag, err)
	}
	if err := database.GetDB().Create(&model.ClientInbound{ClientId: client.Id, InboundId: ib.Id}).Error; err != nil {
		t.Fatalf("attach %s: %v", ib.Tag, err)
	}
}

func pageMtprotoInbound() *model.Inbound {
	return &model.Inbound{Tag: "page-mtproto", Port: 8443, Protocol: model.MTProto, Settings: `{"fakeTlsDomain":"www.cloudflare.com","clients":[]}`}
}

// addHandImportInbounds gives the hwid router's client MTProto, WireGuard and AmneziaWG
// inbounds and an external link, next to its VLESS inbound.
func addHandImportInbounds(t *testing.T, subID string) {
	t.Helper()
	client := loadPageClient(t, subID)
	if err := database.GetDB().Model(&client).UpdateColumn("secret", mtprotoTestSecret).Error; err != nil {
		t.Fatalf("set mtproto secret: %v", err)
	}
	wgServer, _ := mustWireguardKeypair(t)
	awgServer, awgServerPublic := mustWireguardKeypair(t)
	wgPeer, _ := mustWireguardKeypair(t)
	awgPeer, _ := mustWireguardKeypair(t)
	peer := `"clients":[{"email":%q,"privateKey":%q,"allowedIPs":["10.0.0.2/32"],"enable":true}]`
	attachPageInbound(t, client, pageMtprotoInbound())
	attachPageInbound(t, client, &model.Inbound{Tag: "page-wireguard", Port: 51820, Protocol: model.WireGuard, Settings: fmt.Sprintf(`{"secretKey":%q,`+peer+`}`, wgServer, client.Email, wgPeer)})
	attachPageInbound(t, client, &model.Inbound{Tag: "page-amneziawg", Port: 51821, Protocol: model.AmneziaWG, Settings: fmt.Sprintf(`{"server":{"privateKey":%q,"publicKey":%q,"mtu":1420},`+peer+`}`, awgServer, awgServerPublic, client.Email, awgPeer)})
	if err := database.GetDB().Create(&model.ClientExternalLink{ClientId: client.Id, Kind: model.ExternalLinkKindLink, Value: pageExternalLink, SortIndex: 1}).Error; err != nil {
		t.Fatalf("seed external link: %v", err)
	}
}

func setPageSetting(t *testing.T, key, value string) {
	t.Helper()
	if err := database.GetDB().Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
}

// seedPageHostsFirst puts a Host record in front of the VLESS inbound's own link.
func seedPageHostsFirst(t *testing.T, _ string) {
	t.Helper()
	var vless model.Inbound
	if err := database.GetDB().Where("tag = ?", "hwid-sub").First(&vless).Error; err != nil {
		t.Fatalf("load vless inbound: %v", err)
	}
	seedHost(t, &model.Host{InboundId: vless.Id, Remark: "Host", Address: "host.example.com", Port: 8443})
	setHostSortMode(t, "hosts-first")
}

func suspendPageClient(t *testing.T, subID string) {
	t.Helper()
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("sub_id = ?", subID).UpdateColumn("enable", false).Error; err != nil {
		t.Fatalf("suspend client: %v", err)
	}
}

func linkSchemes(links []string) []string {
	var schemes []string
	for _, link := range links {
		scheme, _, _ := strings.Cut(link, "://")
		schemes = append(schemes, scheme)
	}
	return schemes
}

// pageConfigsIn names the configs a response carries, whatever channel they took.
func pageConfigsIn(body string) []string {
	var found []string
	for _, marker := range pageConfigMarkers {
		if strings.Contains(body, marker) {
			found = append(found, marker)
		}
	}
	return found
}

// By default a device-limited page lists no config at all, as 0d8364ff made it; the
// opt-in setting keeps only the configs people usually import by hand (#6725).
func TestSubPageHandImportedConfigsUnderDeviceLimit(t *testing.T) {
	everything := pageConfigMarkers
	handImported := []string{"tg://proxy", "wireguard://", "vpn://"}
	for _, tc := range []struct {
		name         string
		limit        int
		manualImport bool
		excludeTag   string
		setup        func(t *testing.T, subID string)
		wantSchemes  []string
		wantConfigs  []string
		wantApp      []string
	}{
		{name: "no limit", wantSchemes: []string{"vless", "tg", "wireguard", "vpn", "trojan"}, wantConfigs: everything},
		{name: "no limit, setting on", manualImport: true, wantSchemes: []string{"vless", "tg", "wireguard", "vpn", "trojan"}, wantConfigs: everything},
		{name: "limit, setting off", limit: 1},
		{name: "limit, setting on", limit: 1, manualImport: true, wantSchemes: []string{"tg", "wireguard", "vpn"}, wantConfigs: handImported},
		{name: "limit, setting on, MTProto excluded", limit: 1, manualImport: true, excludeTag: "page-mtproto", wantSchemes: []string{"wireguard", "vpn"}, wantConfigs: handImported[1:]},
		{name: "limit, setting on, hosts first", limit: 1, manualImport: true, setup: seedPageHostsFirst, wantSchemes: []string{"tg", "wireguard", "vpn"}, wantConfigs: handImported},
		{name: "limit, setting on, suspended", limit: 1, manualImport: true, setup: suspendPageClient, wantSchemes: []string{"tg", "wireguard", "vpn"}, wantConfigs: handImported, wantApp: []string{pageVlessUUID, "tg://proxy", "wireguard://", "vpn://"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, subID := initHwidSubRouter(t, tc.limit, WithSUBEncryption(false))
			addHandImportInbounds(t, subID)
			if tc.manualImport {
				setPageSetting(t, "subHwidManualImportOnPage", "true")
			}
			wantApp := everything
			if tc.excludeTag != "" {
				if err := database.GetDB().Model(&model.Inbound{}).Where("tag = ?", tc.excludeTag).UpdateColumn("exclude_from_sub", true).Error; err != nil {
					t.Fatalf("exclude %s: %v", tc.excludeTag, err)
				}
				wantApp = []string{pageVlessUUID, "external-secret", "wireguard://", "vpn://"}
			}
			if tc.setup != nil {
				tc.setup(t, subID)
			}
			if tc.wantApp != nil {
				wantApp = tc.wantApp
			}

			rec := requestSub(t, router, http.MethodGet, "/sub/"+subID, "", "text/html")
			data := readInjectedSubPageData(t, rec)
			if got := linkSchemes(data.Links); !reflect.DeepEqual(got, tc.wantSchemes) {
				t.Fatalf("page configs = %q, want schemes %q", data.Links, tc.wantSchemes)
			}
			if got := pageConfigsIn(rec.Body.String()); !reflect.DeepEqual(got, tc.wantConfigs) {
				t.Fatalf("page HTML carries %q, want %q", got, tc.wantConfigs)
			}
			if !reflect.DeepEqual(dedupeEmails(data.Emails), []string{"route@example.com"}) {
				t.Fatalf("page lost the client's email: %q", data.Emails)
			}

			theme := t.TempDir()
			if err := os.WriteFile(filepath.Join(theme, "index.html"), []byte(`{{range .links}}[{{.}}]{{end}}`), 0o644); err != nil {
				t.Fatalf("write theme: %v", err)
			}
			setPageSetting(t, "subThemeDir", theme)
			custom := requestSub(t, router, http.MethodGet, "/sub/"+subID, "", "text/html")
			if got := pageConfigsIn(custom.Body.String()); custom.Code != http.StatusOK || !reflect.DeepEqual(got, tc.wantConfigs) {
				t.Fatalf("custom theme = %d carrying %q, want %q", custom.Code, got, tc.wantConfigs)
			}

			app := requestSub(t, router, http.MethodGet, "/sub/"+subID, "device-one", "")
			if got := pageConfigsIn(app.Body.String()); app.Code != http.StatusOK || !reflect.DeepEqual(got, wantApp) {
				t.Fatalf("app fetch = %d carrying %q, want %q", app.Code, got, wantApp)
			}
		})
	}
}

// Owners of left-out configs keep the summary: each once, after the listed links,
// and online status counts them, for distinct clients sharing one subId.
func TestSubPageHandImportKeepsSharedSubscriptionOwners(t *testing.T) {
	router, subID := initHwidSubRouter(t, 1, WithSUBEncryption(false))
	setPageSetting(t, "subHwidManualImportOnPage", "true")
	route := loadPageClient(t, subID)
	if err := database.GetDB().Model(&route).UpdateColumn("secret", mtprotoTestSecret).Error; err != nil {
		t.Fatalf("set mtproto secret: %v", err)
	}
	attachPageInbound(t, route, pageMtprotoInbound())
	other := model.ClientRecord{Email: "other@example.com", SubID: subID, UUID: "22222222-3333-4444-8555-666666666666", Enable: true}
	if err := database.GetDB().Create(&other).Error; err != nil {
		t.Fatalf("seed second client: %v", err)
	}
	var vless model.Inbound
	if err := database.GetDB().Where("tag = ?", "hwid-sub").First(&vless).Error; err != nil {
		t.Fatalf("load vless inbound: %v", err)
	}
	if err := database.GetDB().Create(&model.ClientInbound{ClientId: other.Id, InboundId: vless.Id}).Error; err != nil {
		t.Fatalf("attach second client: %v", err)
	}
	const iface = "sub-page-owner-test"
	collector := amneziawgkern.GetCollector()
	collector.SetEmails(iface, map[string]string{"owner-key": other.Email})
	collector.ObserveHandshakes(iface, []amneziawgkern.PeerStat{{PublicKey: "owner-key", LatestHandshake: time.Now().Unix()}})
	t.Cleanup(func() { collector.Forget(iface) })

	rec := requestSub(t, router, http.MethodGet, "/sub/"+subID, "", "text/html")
	data := readInjectedSubPageData(t, rec)
	if got := linkSchemes(data.Links); !reflect.DeepEqual(got, []string{"tg"}) || strings.Contains(rec.Body.String(), other.UUID) {
		t.Fatalf("page configs = %q, want the MTProto one only", data.Links)
	}
	if !reflect.DeepEqual(data.Emails, []string{route.Email, other.Email}) {
		t.Fatalf("page emails = %q, want each owner once after the listed link", data.Emails)
	}
	if !strings.Contains(rec.Body.String(), `"isOnline":true`) {
		t.Fatal("page lost the online status of a left-out config's owner")
	}
}

// The page re-reads the limit once its data is built: a limit set meanwhile, with the
// setting off or on, leaves the page without configs.
func TestSubPageDropsConfigsWhenLimitArrivesDuringRender(t *testing.T) {
	for _, manualImport := range []bool{false, true} {
		t.Run(fmt.Sprintf("setting on=%v", manualImport), func(t *testing.T) {
			router, subID := initHwidSubRouter(t, 0, WithSUBEncryption(false))
			addHandImportInbounds(t, subID)
			if manualImport {
				setPageSetting(t, "subHwidManualImportOnPage", "true")
			}
			var limitSet sync.Once
			const callback = "test:set_device_limit_during_render"
			// Usage is aggregated after the links are built, before the page's last check.
			err := database.GetDB().Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
				if tx.Statement.Table != "client_traffics" {
					return
				}
				limitSet.Do(func() {
					if err := database.GetDB().Model(&model.ClientRecord{}).Where("sub_id = ?", subID).UpdateColumn("limit_hwid", 1).Error; err != nil {
						t.Errorf("set device limit: %v", err)
					}
				})
			})
			if err != nil {
				t.Fatalf("register callback: %v", err)
			}
			t.Cleanup(func() { _ = database.GetDB().Callback().Query().Remove(callback) })

			rec := requestSub(t, router, http.MethodGet, "/sub/"+subID, "", "text/html")
			data := readInjectedSubPageData(t, rec)
			if limitHwid := loadPageClient(t, subID).LimitHwid; limitHwid != 1 {
				t.Fatalf("limit was not set during render: %d", limitHwid)
			}
			if got := pageConfigsIn(rec.Body.String()); len(data.Links) != 0 || len(got) != 0 {
				t.Fatalf("page kept configs built before the limit: %q, %q", data.Links, got)
			}
		})
	}
}

// The last check reads the setting too: turned off while a limited page is built, it
// leaves the page without the hand-imported configs it was about to keep.
func TestSubPageDropsConfigsWhenSettingTurnsOffDuringRender(t *testing.T) {
	router, subID := initHwidSubRouter(t, 1, WithSUBEncryption(false))
	addHandImportInbounds(t, subID)
	setPageSetting(t, "subHwidManualImportOnPage", "true")
	var settingOff sync.Once
	const callback = "test:turn_manual_import_off_during_render"
	err := database.GetDB().Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table != "client_traffics" {
			return
		}
		settingOff.Do(func() {
			if err := database.GetDB().Model(&model.Setting{}).Where("key = ?", "subHwidManualImportOnPage").Update("value", "false").Error; err != nil {
				t.Errorf("turn the setting off: %v", err)
			}
		})
	})
	if err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = database.GetDB().Callback().Query().Remove(callback) })

	rec := requestSub(t, router, http.MethodGet, "/sub/"+subID, "", "text/html")
	data := readInjectedSubPageData(t, rec)
	var setting model.Setting
	if err := database.GetDB().Where("key = ?", "subHwidManualImportOnPage").First(&setting).Error; err != nil || setting.Value != "false" {
		t.Fatalf("setting was not turned off during render: %+v, %v", setting, err)
	}
	if got := pageConfigsIn(rec.Body.String()); len(data.Links) != 0 || len(got) != 0 {
		t.Fatalf("page kept configs after the setting was turned off: %q, %q", data.Links, got)
	}
}

// ?format=info keeps the summary under the exception and never registers a device
// or touches one already registered; neither does the page.
func TestSubPageInfoUnderHandImportException(t *testing.T) {
	router, subID := initHwidSubRouter(t, 1, WithSUBEncryption(false))
	addHandImportInbounds(t, subID)
	setPageSetting(t, "subHwidManualImportOnPage", "true")
	if app := requestSub(t, router, http.MethodGet, "/sub/"+subID, "device-one", ""); app.Code != http.StatusOK {
		t.Fatalf("register device = %d", app.Code)
	}
	var before []model.ClientHwid
	if err := database.GetDB().Order("id").Find(&before).Error; err != nil || len(before) != 1 {
		t.Fatalf("registered devices = %d, %v", len(before), err)
	}

	info := requestSub(t, router, http.MethodGet, "/sub/"+subID+"?format=info", "", "")
	var summary map[string]any
	if err := json.Unmarshal(info.Body.Bytes(), &summary); info.Code != http.StatusOK || err != nil {
		t.Fatalf("info = %d: %v", info.Code, err)
	}
	_, hasLinks := summary["links"]
	_, hasRemarks := summary["linkRemarks"]
	if !reflect.DeepEqual(summary["emails"], []any{"route@example.com"}) || summary["sId"] != subID || hasLinks || hasRemarks || len(pageConfigsIn(info.Body.String())) != 0 {
		t.Fatalf("info = %s, want the summary without configs", info.Body)
	}
	if page := requestSub(t, router, http.MethodGet, "/sub/"+subID, "", "text/html"); page.Code != http.StatusOK {
		t.Fatalf("page = %d", page.Code)
	}

	var after []model.ClientHwid
	if err := database.GetDB().Order("id").Find(&after).Error; err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("devices changed by info and page: before %+v, after %+v (%v)", before, after, err)
	}
}

// A per-request copy starts without the page filter and omitted owners of the service it copies.
func TestPrepareForRequestClearsLinkFilter(t *testing.T) {
	initHwidSubRouter(t, 0, WithSUBEncryption(false))
	base := NewSubService("")
	base.linkFilter = handImportLinkFilter()
	base.omittedOwners = []string{"a@example.com"}

	req := base.ForRequest("example.com")
	if req.linkFilter != nil || len(req.omittedOwners) != 0 {
		t.Fatalf("request copy kept the filter %v and owners %q", req.linkFilter, req.omittedOwners)
	}
}
