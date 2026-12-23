package tgbot

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mymmrac/telego"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/sub"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

const (
	flowTestRealityStream = `{"network":"tcp","security":"reality"}`
	flowTestWSStream      = `{"network":"ws","security":"tls"}`
	flowTestWireGuardKey  = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
)

func newFlowWizard(t *testing.T) (*Tgbot, func() []apiCall) {
	t.Helper()
	localizeWithRealBundle(t)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	tb, calls := newScreenTgbot(t, false)
	setTestAdmins(t, 1)
	origRunning := isRunning
	t.Cleanup(func() {
		isRunning = origRunning
		addClientDrafts.resetAll()
		userStateMgr.reset()
	})
	isRunning = true
	return tb, calls
}

func seedFlowInbound(t *testing.T, tag, remark string, port int, protocol model.Protocol, stream, settings string) *model.Inbound {
	t.Helper()
	ib := &model.Inbound{
		UserId: 1, Tag: tag, Remark: remark, Listen: "203.0.113.5", Port: port,
		Protocol: protocol, Enable: true, StreamSettings: stream, Settings: settings,
	}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatalf("seed %s: %v", tag, err)
	}
	return ib
}

func seedRealityInbound(t *testing.T, tag, remark string, port int) *model.Inbound {
	t.Helper()
	return seedFlowInbound(t, tag, remark, port, model.VLESS, flowTestRealityStream, `{"clients":[],"decryption":"none"}`)
}

func seedWSInbound(t *testing.T, tag, remark string, port int) *model.Inbound {
	t.Helper()
	return seedFlowInbound(t, tag, remark, port, model.VLESS, flowTestWSStream, `{"clients":[],"decryption":"none"}`)
}

func tapFlowAdmin(tb *Tgbot, chatID, userID int64, data string) {
	tb.answerCallback(&telego.CallbackQuery{
		ID:      "q1",
		From:    telego.User{ID: userID},
		Data:    data,
		Message: &telego.Message{MessageID: 7, Chat: telego.Chat{ID: chatID}},
	}, true)
}

func draftFor(chatID, userID int64) *clientDraft {
	return addClientDrafts.forActor(chatUser{chatID: chatID, userID: userID})
}

func wizardScreen(t *testing.T, tb *Tgbot, chatID int64) *screen {
	t.Helper()
	sc, ok := tb.screens().get(chatID)
	if !ok || sc.kind != "wizard" {
		t.Fatalf("chat %d screen = %#v, want wizard", chatID, sc)
	}
	return sc
}

func screenHasCallback(sc *screen, data string) bool {
	if sc == nil || sc.markup == nil {
		return false
	}
	for _, row := range sc.markup.InlineKeyboard {
		for _, button := range row {
			if button.CallbackData == data {
				return true
			}
		}
	}
	return false
}

func lastCallbackAnswer(t *testing.T, calls []apiCall) string {
	t.Helper()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].Method == "answerCallbackQuery" {
			text, _ := calls[i].Payload["text"].(string)
			return text
		}
	}
	t.Fatal("no callback answer was sent")
	return ""
}

func clientFlowInInbound(t *testing.T, inboundID int, email string) (string, bool) {
	t.Helper()
	var ib model.Inbound
	if err := database.GetDB().First(&ib, inboundID).Error; err != nil {
		t.Fatalf("load inbound %d: %v", inboundID, err)
	}
	clients, err := (&service.InboundService{}).GetClients(&ib)
	if err != nil {
		t.Fatalf("parse inbound %d settings: %v", inboundID, err)
	}
	for _, client := range clients {
		if client.Email == email {
			return client.Flow, true
		}
	}
	return "", false
}

func TestAddClientFlowDraftStartsNoneAndResetsOnEntry(t *testing.T) {
	tb, _ := newFlowWizard(t)
	const (
		chatID = int64(8101)
		userID = int64(1)
	)
	reality := seedRealityInbound(t, "reset-reality", "Reality", 4443)
	ws := seedWSInbound(t, "reset-ws", "WS", 4444)

	tb.screenAddClientStart(chatID, userID)
	draft := draftFor(chatID, userID)
	if draft.flow != "" || len(draft.receiverInboundIDs) != 0 {
		t.Fatalf("fresh draft flow=%q ids=%v, want none", draft.flow, draft.receiverInboundIDs)
	}
	sc := wizardScreen(t, tb, chatID)
	if !strings.Contains(sc.text, tb.I18nBot("tgbot.messages.flow_label", "Flow=="+tb.I18nBot("tgbot.messages.flow_none"))) {
		t.Errorf("fresh draft card does not show default None Flow: %q", sc.text)
	}
	if !strings.Contains(sc.text, tb.I18nBot("tgbot.messages.flow_attach_hint")) {
		t.Errorf("fresh draft card lacks the attach hint: %q", sc.text)
	}
	if screenHasCallback(sc, cbAddClientFlow) {
		t.Error("fresh draft offers Flow before a capable inbound is attached")
	}

	tb.startAddClientForInbound(chatID, userID, reality.Id)
	draft = draftFor(chatID, userID)
	if draft.flow != "" || len(draft.receiverInboundIDs) != 1 || draft.receiverInboundIDs[0] != reality.Id {
		t.Fatalf("inbound-first draft flow=%q ids=%v, want empty and [%d]", draft.flow, draft.receiverInboundIDs, reality.Id)
	}
	tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVision)
	if draft.flow != draftFlowVision {
		t.Fatalf("selected Flow = %q, want %q", draft.flow, draftFlowVision)
	}

	// Starting the wizard on another inbound resets both the selection and Flow.
	tb.startAddClientForInbound(chatID, userID, ws.Id)
	draft = draftFor(chatID, userID)
	if draft.flow != "" || len(draft.receiverInboundIDs) != 1 || draft.receiverInboundIDs[0] != ws.Id {
		t.Fatalf("second inbound-first draft flow=%q ids=%v, want empty and [%d]", draft.flow, draft.receiverInboundIDs, ws.Id)
	}
}

func TestAddClientFlowCallbacksAreAdminOnlyAndShort(t *testing.T) {
	for _, data := range []string{cbAddClientFlow, cbAddClientFlowNone, cbAddClientFlowVision, cbAddClientFlowVisionUDP443} {
		if len(data) >= 64 {
			t.Errorf("callback %q is %d bytes, must stay under 64", data, len(data))
		}
		if !isAddClientStep(data) {
			t.Errorf("callback %q is not recognized as an add-client step", data)
		}
		if isClientSelfCallback(data) {
			t.Errorf("callback %q must stay admin-only", data)
		}
	}

	tb, _ := newFlowWizard(t)
	const (
		chatID = int64(8201)
		userID = int64(7)
	)
	reality := seedRealityInbound(t, "auth-reality", "Reality", 4445)
	tb.startAddClientForInbound(chatID, userID, reality.Id)
	draft := draftFor(chatID, userID)

	for _, data := range []string{cbAddClientFlowVision, cbAddClientFlowVisionUDP443, cbAddClientFlow} {
		tb.answerCallback(&telego.CallbackQuery{
			ID: "q1", From: telego.User{ID: userID}, Data: data,
			Message: &telego.Message{MessageID: 7, Chat: telego.Chat{ID: chatID}},
		}, false)
		if draft.flow != "" {
			t.Fatalf("non-admin callback %q changed draft Flow to %q", data, draft.flow)
		}
	}
	sc := wizardScreen(t, tb, chatID)
	if screenHasCallback(sc, cbAddClientFlowNone) || screenHasCallback(sc, cbAddClientFlowVision) {
		t.Error("non-admin callback opened the Flow picker")
	}
}

func TestAddClientFlowSelectorLifecycleAndMixedInboundSubmission(t *testing.T) {
	tb, calls := newFlowWizard(t)
	const (
		chatID = int64(8301)
		userID = int64(1)
	)
	reality := seedRealityInbound(t, "mixed-reality", "Reality <x>&", 4446)
	ws := seedWSInbound(t, "mixed-ws", "WS", 4447)
	vmess := seedFlowInbound(t, "mixed-vmess", "VMess", 4448, model.VMESS, `{"network":"tcp","security":"tls"}`, `{"clients":[]}`)
	wg := seedFlowInbound(t, "mixed-wg", "WG", 4449, model.WireGuard, ``, `{"secretKey":"`+flowTestWireGuardKey+`","mtu":1420,"clients":[]}`)

	// Start on an incompatible inbound: None is effective, no selector appears.
	tb.startAddClientForInbound(chatID, userID, ws.Id)
	draft := draftFor(chatID, userID)
	sc := wizardScreen(t, tb, chatID)
	if screenHasCallback(sc, cbAddClientFlow) {
		t.Error("incompatible-only selection offered a Flow selector")
	}
	if !strings.Contains(sc.text, tb.I18nBot("tgbot.messages.flow_not_applicable")) {
		t.Errorf("incompatible-only card lacks not-applicable note: %q", sc.text)
	}

	tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVision)
	if draft.flow != "" {
		t.Fatalf("forged Vision on incompatible selection set Flow %q", draft.flow)
	}
	if got := lastCallbackAnswer(t, calls()); !strings.Contains(got, tb.I18nBot("tgbot.messages.flow_not_supported")) {
		t.Errorf("stale Vision answer = %q, want not-supported", got)
	}

	tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", reality.Id))
	draft = draftFor(chatID, userID)
	if len(draft.receiverInboundIDs) != 2 || draft.receiverInboundIDs[0] != ws.Id || draft.receiverInboundIDs[1] != reality.Id {
		t.Fatalf("selected inbounds = %v, want [%d %d]", draft.receiverInboundIDs, ws.Id, reality.Id)
	}
	sc = wizardScreen(t, tb, chatID)
	if !screenHasCallback(sc, cbAddClientFlow) {
		t.Error("mixed selection with a capable inbound lacks the Flow selector")
	}
	if !strings.Contains(sc.text, "Reality &lt;x&gt;&amp;") || strings.Contains(sc.text, "Reality <x>&") {
		t.Errorf("attached remark was not HTML-escaped in card: %q", sc.text)
	}

	tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", vmess.Id))
	tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", wg.Id))
	tapFlowAdmin(tb, chatID, userID, cbAddClientFlow)
	sc = wizardScreen(t, tb, chatID)
	for _, want := range []string{cbAddClientFlowNone, cbAddClientFlowVision, cbAddClientFlowVisionUDP443} {
		if !screenHasCallback(sc, want) {
			t.Errorf("Flow picker lacks %q", want)
		}
	}
	if draft.flow != "" {
		t.Fatalf("opening picker changed Flow to %q", draft.flow)
	}

	tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVisionUDP443)
	draft = draftFor(chatID, userID)
	if draft.flow != draftFlowVisionUDP443 {
		t.Fatalf("selected Flow = %q, want %q", draft.flow, draftFlowVisionUDP443)
	}
	sc = wizardScreen(t, tb, chatID)
	if !strings.Contains(sc.text, tb.I18nBot("tgbot.messages.flow_label", "Flow=="+draftFlowVisionUDP443)) {
		t.Errorf("card does not show selected udp443 Flow: %q", sc.text)
	}
	if !strings.Contains(sc.text, tb.I18nBot("tgbot.messages.flow_scope_note")) {
		t.Errorf("card lacks compatible-only Flow note: %q", sc.text)
	}
	if sends := countMethod(calls(), "sendPhoto") + countMethod(calls(), "sendMessage"); sends != 1 {
		t.Errorf("wizard message sends = %d, want 1: wizard must keep one message", sends)
	}

	email := draft.email
	tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")

	if sc, ok := tb.screens().get(chatID); !ok || sc.kind != "client" {
		t.Fatalf("after submit screen = %#v, want the client card", sc)
	}
	if got := lastCallbackAnswer(t, calls()); !strings.Contains(got, tb.I18nBot("tgbot.answers.successfulOperation")) {
		t.Errorf("successful submit answer = %q, want successfulOperation", got)
	}
	beforeSecondAnswers := countMethod(calls(), "answerCallbackQuery")
	tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")
	if got := countMethod(calls(), "answerCallbackQuery"); got != beforeSecondAnswers+1 {
		t.Errorf("sequential second submit answers = %d, want 1", got-beforeSecondAnswers)
	}
	if sc, ok := tb.screens().get(chatID); !ok || sc.kind != "client" {
		t.Errorf("second submit tap replaced the client card with %#v", sc)
	}
	var rec model.ClientRecord
	if err := database.GetDB().Where("email = ?", email).First(&rec).Error; err != nil {
		t.Fatalf("submitted client %q not found: %v", email, err)
	}
	gotEffective, err := (&service.ClientService{}).EffectiveFlow(nil, rec.Id)
	if err != nil {
		t.Fatal(err)
	}
	if gotEffective != draftFlowVisionUDP443 {
		t.Errorf("effective Flow = %q, want %q", gotEffective, draftFlowVisionUDP443)
	}
	for _, tc := range []struct {
		name string
		ib   *model.Inbound
		want string
	}{
		{"reality", reality, draftFlowVisionUDP443},
		{"ws", ws, ""},
		{"vmess", vmess, ""},
		{"wireguard", wg, ""},
	} {
		got, found := clientFlowInInbound(t, tc.ib.Id, email)
		if !found {
			t.Fatalf("client %q missing on %s inbound", email, tc.name)
		}
		if got != tc.want {
			t.Errorf("%s client Flow = %q, want %q", tc.name, got, tc.want)
		}
	}

	service.RegisterSubLinkProvider(sub.NewLinkProvider())
	t.Cleanup(func() { service.RegisterSubLinkProvider(nil) })
	links, err := (&service.InboundService{}).GetAllClientLinks("panel.test", email)
	if err != nil {
		t.Fatalf("GetAllClientLinks: %v", err)
	}
	flowByPort := map[string]string{}
	for _, link := range links {
		if strings.HasPrefix(link, "vmess://") {
			raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(link, "vmess://"))
			if err != nil {
				t.Fatalf("decode vmess link %q: %v", link, err)
			}
			var payload struct {
				Port json.Number `json:"port"`
				Flow string      `json:"flow"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("parse vmess link %q: %v", link, err)
			}
			flowByPort[payload.Port.String()] = payload.Flow
			continue
		}
		u, err := url.Parse(link)
		if err != nil {
			t.Fatalf("parse link %q: %v", link, err)
		}
		flowByPort[u.Port()] = u.Query().Get("flow")
	}
	for _, tc := range []struct {
		port int
		want string
	}{
		{4446, draftFlowVisionUDP443},
		{4447, ""},
		{4448, ""},
	} {
		got, ok := flowByPort[fmt.Sprint(tc.port)]
		if !ok {
			t.Errorf("no generated link for port %d (links %v)", tc.port, links)
			continue
		}
		if got != tc.want {
			t.Errorf("link port %d flow = %q, want %q", tc.port, got, tc.want)
		}
	}
}

func TestAddClientFlowClearedOnLastCapableRemovalDoesNotResurrect(t *testing.T) {
	tb, calls := newFlowWizard(t)
	const (
		chatID = int64(8401)
		userID = int64(1)
	)
	reality := seedRealityInbound(t, "remove-reality", "Reality", 4450)
	ws := seedWSInbound(t, "remove-ws", "WS", 4451)

	tb.startAddClientForInbound(chatID, userID, reality.Id)
	draft := draftFor(chatID, userID)
	tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVision)
	if draft.flow != draftFlowVision {
		t.Fatalf("setup Flow = %q", draft.flow)
	}
	tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", ws.Id))
	if draft.flow != draftFlowVision {
		t.Fatalf("attaching incompatible WS cleared Flow %q, want kept for Reality", draft.flow)
	}

	tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", reality.Id))
	if draft.flow != "" {
		t.Fatalf("removing last capable inbound left Flow %q, want cleared", draft.flow)
	}
	if len(draft.receiverInboundIDs) != 1 || draft.receiverInboundIDs[0] != ws.Id {
		t.Fatalf("after removing Reality ids=%v, want only WS", draft.receiverInboundIDs)
	}
	if got := lastCallbackAnswer(t, calls()); !strings.Contains(got, tb.I18nBot("tgbot.messages.flow_cleared")) {
		t.Errorf("removal answer = %q, want visible Flow-cleared feedback", got)
	}
	sc := wizardScreen(t, tb, chatID)
	if screenHasCallback(sc, cbAddClientFlow) {
		t.Error("Flow selector stayed visible with only incompatible WS attached")
	}

	tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", reality.Id))
	if draft.flow != "" {
		t.Fatalf("reattaching Reality resurrected Flow %q without a new choice", draft.flow)
	}
	sc = wizardScreen(t, tb, chatID)
	if !screenHasCallback(sc, cbAddClientFlow) {
		t.Error("Flow selector did not return after attaching a capable inbound")
	}

	// Removing every inbound and tapping Done must not implicitly reattach the last one.
	tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", ws.Id))
	tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", reality.Id))
	if len(draft.receiverInboundIDs) != 0 {
		t.Fatalf("ids after removing all = %v, want none", draft.receiverInboundIDs)
	}
	tapFlowAdmin(tb, chatID, userID, "add_client_attach_done")
	if len(draft.receiverInboundIDs) != 0 {
		t.Fatalf("attach done after detach resurrected %v", draft.receiverInboundIDs)
	}
	if got := lastCallbackAnswer(t, calls()); strings.TrimSpace(got) == "" {
		t.Error("attach done with no inbounds was not rejected")
	}
}

func TestAddClientFlowRejectsDeletedTargetAndLookupFailure(t *testing.T) {
	t.Run("deleted target", func(t *testing.T) {
		tb, calls := newFlowWizard(t)
		const (
			chatID = int64(8501)
			userID = int64(1)
		)
		reality := seedRealityInbound(t, "deleted-reality", "Reality", 4452)
		ws := seedWSInbound(t, "deleted-ws", "WS", 4453)
		tb.startAddClientForInbound(chatID, userID, reality.Id)
		tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", ws.Id))
		tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVision)
		draft := draftFor(chatID, userID)
		if draft.flow != draftFlowVision {
			t.Fatalf("setup Flow = %q", draft.flow)
		}
		email := draft.email
		gone := seedRealityInbound(t, "deleted-extra", "Gone", 4459)
		if err := database.GetDB().Delete(&model.Inbound{}, gone.Id).Error; err != nil {
			t.Fatal(err)
		}
		before := append([]int(nil), draft.receiverInboundIDs...)
		tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", gone.Id))
		if !slices.Equal(draft.receiverInboundIDs, before) {
			t.Fatalf("toggling deleted inbound changed selection to %v, want %v", draft.receiverInboundIDs, before)
		}
		if got := lastCallbackAnswer(t, calls()); !strings.Contains(got, tb.I18nBot("tgbot.answers.inboundUnavailable")) {
			t.Errorf("deleted target answer = %q, want inbound-unavailable", got)
		}
		if err := database.GetDB().Delete(&model.Inbound{}, reality.Id).Error; err != nil {
			t.Fatal(err)
		}

		tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")
		var count int64
		if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("submit with a deleted selected inbound created %d client(s)", count)
		}
		if draft.flow != draftFlowVision {
			t.Errorf("lookup/missing error silently changed Flow to %q", draft.flow)
		}
		sc := wizardScreen(t, tb, chatID)
		if !strings.Contains(sc.text, tb.I18nBot("tgbot.messages.flow_check_failed")) {
			t.Errorf("refreshed card lacks lookup failure warning: %q", sc.text)
		}
	})

	t.Run("lookup failure", func(t *testing.T) {
		tb, calls := newFlowWizard(t)
		const (
			chatID = int64(8502)
			userID = int64(1)
		)
		reality := seedRealityInbound(t, "lookup-reality", "Reality", 4454)
		tb.startAddClientForInbound(chatID, userID, reality.Id)
		tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVision)
		draft := draftFor(chatID, userID)
		if draft.flow != draftFlowVision {
			t.Fatalf("setup Flow = %q", draft.flow)
		}
		email := draft.email

		db := database.GetDB()
		if err := db.Exec("ALTER TABLE inbounds RENAME TO inbounds_offline").Error; err != nil {
			t.Fatal(err)
		}
		tapFlowAdmin(tb, chatID, userID, cbAddClientFlow)
		answer := lastCallbackAnswer(t, calls())
		if !strings.Contains(answer, tb.I18nBot("tgbot.answers.getInboundsFailed")) ||
			strings.Contains(answer, tb.I18nBot("tgbot.answers.inboundUnavailable")) {
			t.Errorf("lookup failure answer = %q, want failed-to-get-inbounds without unavailable claim", answer)
		}
		tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")
		if err := db.Exec("ALTER TABLE inbounds_offline RENAME TO inbounds").Error; err != nil {
			t.Fatal(err)
		}

		var count int64
		if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("submit during lookup failure created %d client(s)", count)
		}
		if draft.flow != draftFlowVision {
			t.Errorf("lookup failure silently changed Flow to %q, want kept", draft.flow)
		}
		sc := wizardScreen(t, tb, chatID)
		if !strings.Contains(sc.text, tb.I18nBot("tgbot.messages.flow_check_failed")) {
			t.Errorf("card lacks lookup failure warning: %q", sc.text)
		}
		tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")
		if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("retry after lookup recovered created %d clients, want 1", count)
		}
		if flow, found := clientFlowInInbound(t, reality.Id, email); !found || flow != draftFlowVision {
			t.Errorf("retried client flow = %q (found=%v), want %q", flow, found, draftFlowVision)
		}
	})
}

func TestAddClientFlowRejectsExternalCapabilityChangeOnSubmit(t *testing.T) {
	tb, calls := newFlowWizard(t)
	const (
		chatID = int64(8601)
		userID = int64(1)
	)
	reality := seedRealityInbound(t, "external-reality", "Reality", 4455)
	tb.startAddClientForInbound(chatID, userID, reality.Id)
	tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVision)
	draft := draftFor(chatID, userID)
	if draft.flow != draftFlowVision {
		t.Fatalf("setup Flow = %q", draft.flow)
	}
	email := draft.email

	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", reality.Id).
		Update("stream_settings", flowTestWSStream).Error; err != nil {
		t.Fatal(err)
	}
	tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")

	var count int64
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("submit after capability change silently created %d client(s) with None Flow", count)
	}
	if draft.flow != "" {
		t.Errorf("refused submit did not refresh Flow off stale %q", draft.flow)
	}
	sc := wizardScreen(t, tb, chatID)
	if !strings.Contains(sc.text, tb.I18nBot("tgbot.messages.flow_not_applicable")) {
		t.Errorf("refreshed card lacks not-applicable note: %q", sc.text)
	}
	if screenHasCallback(sc, cbAddClientFlow) {
		t.Error("selector stayed after external capability loss")
	}
	foundNotice := false
	for _, call := range calls() {
		if call.Method == "sendMessage" && strings.Contains(call.text(), tb.I18nBot("tgbot.messages.flow_cleared")) {
			foundNotice = true
		}
	}
	if !foundNotice {
		t.Error("rejected submit did not surface Flow-cleared feedback")
	}

	// The refreshed draft can be submitted explicitly with the now applicable None.
	tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("explicit resubmit created %d clients, want 1", count)
	}
	if flow, found := clientFlowInInbound(t, reality.Id, email); !found || flow != "" {
		t.Errorf("resubmitted client flow = %q (found=%v), want empty", flow, found)
	}
}

func TestAddClientFlowRejectsNewlyExcludedTarget(t *testing.T) {
	tb, calls := newFlowWizard(t)
	const (
		chatID = int64(8701)
		userID = int64(1)
	)
	reality := seedRealityInbound(t, "excluded-reality", "Reality", 4456)
	tb.startAddClientForInbound(chatID, userID, reality.Id)
	draft := draftFor(chatID, userID)
	email := draft.email

	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", reality.Id).
		Update("protocol", model.Mixed).Error; err != nil {
		t.Fatal(err)
	}
	mixed := seedFlowInbound(t, "excluded-extra", "Mixed", 4462, model.Mixed, ``, `{"clients":[]}`)
	for _, result := range tb.inboundResults("", "add") {
		if article, ok := result.(*telego.InlineQueryResultArticle); ok && article.ID == fmt.Sprintf("add:%d", mixed.Id) {
			t.Error("inline add list still offers an inbound protocol without clients")
		}
	}
	before := append([]int(nil), draft.receiverInboundIDs...)
	tapFlowAdmin(tb, chatID, userID, fmt.Sprintf("add_client_toggle_attach %d", mixed.Id))
	if !slices.Equal(draft.receiverInboundIDs, before) {
		t.Fatalf("toggling newly excluded inbound changed selection to %v, want %v", draft.receiverInboundIDs, before)
	}
	if got := lastCallbackAnswer(t, calls()); !strings.Contains(got, tb.I18nBot("tgbot.answers.inboundCannotHostClients")) {
		t.Errorf("excluded target answer = %q, want cannot-have-clients", got)
	}
	tapFlowAdmin(tb, chatID, userID, "add_client_attach_done")
	if got := lastCallbackAnswer(t, calls()); !strings.Contains(got, tb.I18nBot("tgbot.answers.inboundCannotHostClients")) {
		t.Errorf("attach done on newly excluded target answer = %q, want cannot-have-clients", got)
	}
	tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")
	var count int64
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("submit with newly excluded target created %d client(s)", count)
	}
}

func TestAddClientFlowIsolationPerAdminAndChat(t *testing.T) {
	tb, _ := newFlowWizard(t)
	const (
		groupChat = int64(-1009901)
		adminA    = int64(1201)
		adminB    = int64(1202)
		chatB     = int64(9902)
	)
	reality := seedRealityInbound(t, "isolation-reality", "Reality", 4457)

	tb.startAddClientForInbound(groupChat, adminA, reality.Id)
	tb.startAddClientForInbound(groupChat, adminB, reality.Id)
	tb.startAddClientForInbound(chatB, adminA, reality.Id)
	tapFlowAdmin(tb, groupChat, adminA, cbAddClientFlowVision)

	if got := draftFor(groupChat, adminA).flow; got != draftFlowVision {
		t.Fatalf("admin A Flow = %q, want %q", got, draftFlowVision)
	}
	if got := draftFor(groupChat, adminB).flow; got != "" {
		t.Errorf("admin B Flow = %q, leaked from admin A", got)
	}
	if got := draftFor(chatB, adminA).flow; got != "" {
		t.Errorf("chat B Flow = %q, leaked from group chat", got)
	}
}

func TestAddClientFlowRejectsForgedCallbackVariants(t *testing.T) {
	tb, calls := newFlowWizard(t)
	const (
		chatID = int64(8801)
		userID = int64(1)
	)
	reality := seedRealityInbound(t, "forged-reality", "Reality", 4458)
	tb.startAddClientForInbound(chatID, userID, reality.Id)
	draft := draftFor(chatID, userID)

	for _, data := range []string{"add_client_flow_unknown", "add_client_flow_vision extra"} {
		tapFlowAdmin(tb, chatID, userID, data)
		if draft.flow != "" {
			t.Fatalf("forged callback %q set Flow %q", data, draft.flow)
		}
		if got := lastCallbackAnswer(t, calls()); got != tb.I18nBot("tgbot.answers.errorOperation") {
			t.Errorf("forged callback %q answer = %q, want errorOperation", data, got)
		}
	}
}

func TestAddClientFlowSubmitNoneVisionAndDisabled(t *testing.T) {
	for i, tc := range []struct {
		name     string
		flow     string
		disabled bool
	}{
		{name: "none", flow: ""},
		{name: "vision", flow: draftFlowVision},
		{name: "vision disabled", flow: draftFlowVision, disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tb, calls := newFlowWizard(t)
			chatID := int64(8900 + i)
			userID := int64(1)
			reality := seedRealityInbound(t, fmt.Sprintf("submit-%d", i), "Reality", 4463+i)
			tb.startAddClientForInbound(chatID, userID, reality.Id)
			draft := draftFor(chatID, userID)
			if tc.flow != "" {
				tapFlowAdmin(tb, chatID, userID, cbAddClientFlow)
				tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVision)
			}
			if draft.flow != tc.flow {
				t.Fatalf("draft Flow = %q, want %q", draft.flow, tc.flow)
			}
			email := draft.email
			submit := "add_client_submit_enable"
			if tc.disabled {
				submit = "add_client_submit_disable"
			}
			tapFlowAdmin(tb, chatID, userID, submit)
			if got := lastCallbackAnswer(t, calls()); !strings.Contains(got, tb.I18nBot("tgbot.answers.successfulOperation")) {
				t.Errorf("submit answer = %q, want successfulOperation", got)
			}

			var rec model.ClientRecord
			if err := database.GetDB().Where("email = ?", email).First(&rec).Error; err != nil {
				t.Fatalf("submitted client %q missing: %v", email, err)
			}
			if rec.Enable != !tc.disabled {
				t.Errorf("client Enable = %v, want %v", rec.Enable, !tc.disabled)
			}
			if got, found := clientFlowInInbound(t, reality.Id, email); !found || got != tc.flow {
				t.Errorf("stored client Flow = %q (found=%v), want %q", got, found, tc.flow)
			}

			service.RegisterSubLinkProvider(sub.NewLinkProvider())
			t.Cleanup(func() { service.RegisterSubLinkProvider(nil) })
			links, err := (&service.InboundService{}).GetAllClientLinks("panel.test", email)
			if err != nil || len(links) != 1 {
				t.Fatalf("client links = %v, err = %v, want one link", links, err)
			}
			u, err := url.Parse(links[0])
			if err != nil {
				t.Fatalf("parse link %q: %v", links[0], err)
			}
			if got := u.Query().Get("flow"); got != tc.flow {
				t.Errorf("generated link flow = %q, want %q", got, tc.flow)
			}
		})
	}
}

func TestAddClientFlowPostCreateMismatchWarnsAfterWriteGate(t *testing.T) {
	tb, calls := newFlowWizard(t)
	const (
		chatID = int64(9001)
		userID = int64(1)
	)
	reality := seedRealityInbound(t, "stale-write", "Reality", 4470)
	tb.startAddClientForInbound(chatID, userID, reality.Id)
	tapFlowAdmin(tb, chatID, userID, cbAddClientFlow)
	tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVision)
	draft := draftFor(chatID, userID)
	email := draft.email
	snap := tb.resolveDraftFlow(draft.receiverInboundIDs)
	if !snap.hasCapable() {
		t.Fatal("setup snapshot lacks a capable inbound")
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", reality.Id).
		Update("disable_flow", true).Error; err != nil {
		t.Fatal(err)
	}
	beforeAnswers := countMethod(calls(), "answerCallbackQuery")
	actor := chatUser{chatID: chatID, userID: userID}
	q := &telego.CallbackQuery{
		ID: "q-submit", From: telego.User{ID: userID}, Data: "add_client_submit_enable",
		Message: &telego.Message{MessageID: 7, Chat: telego.Chat{ID: chatID}},
	}
	draft.Lock()
	tb.handleDraftSubmit(q, actor, draft, snap)
	draft.Unlock()

	var rec model.ClientRecord
	if err := database.GetDB().Where("email = ?", email).First(&rec).Error; err != nil {
		t.Fatalf("client was not saved: %v", err)
	}
	actual, err := (&service.ClientService{}).EffectiveFlow(nil, rec.Id)
	if err != nil {
		t.Fatal(err)
	}
	if actual != "" {
		t.Errorf("EffectiveFlow = %q, want empty from Create write gate", actual)
	}
	if flow, found := clientFlowInInbound(t, reality.Id, email); !found || flow != "" {
		t.Errorf("stored client Flow = %q (found=%v), want empty", flow, found)
	}
	service.RegisterSubLinkProvider(sub.NewLinkProvider())
	t.Cleanup(func() { service.RegisterSubLinkProvider(nil) })
	links, err := (&service.InboundService{}).GetAllClientLinks("panel.test", email)
	if err != nil || len(links) != 1 {
		t.Fatalf("links = %v, err = %v, want one", links, err)
	}
	u, err := url.Parse(links[0])
	if err != nil {
		t.Fatalf("parse link %q: %v", links[0], err)
	}
	if got := u.Query().Get("flow"); got != "" {
		t.Errorf("link flow = %q, want empty after write gate", got)
	}

	want := tb.I18nBot("tgbot.messages.flow_saved_mismatch",
		"ClientEmail=="+email,
		"Requested=="+draftFlowVision,
		"Actual=="+tb.I18nBot("tgbot.messages.flow_none"))
	noticeFound := false
	for _, call := range calls() {
		if call.Method == "sendMessage" && call.text() == want {
			noticeFound = true
		}
	}
	if !noticeFound {
		t.Errorf("missing saved-but-changed notice %q", want)
	}
	if got := lastCallbackAnswer(t, calls()); got != want {
		t.Errorf("callback answer = %q, want warning %q", got, want)
	}
	if got := countMethod(calls(), "answerCallbackQuery"); got != beforeAnswers+1 {
		t.Errorf("answers = %d, want %d (one callback answer)", got, beforeAnswers+1)
	}
	if sc, ok := tb.screens().get(chatID); !ok || sc.kind != "client" {
		t.Errorf("screen after saved-but-changed = %#v, want client card", sc)
	}
	if addClientDrafts.isCurrent(actor, draft) {
		t.Error("draft remained current after successful create")
	}
}

func TestAddClientFlowVerificationFailureWarnsSaved(t *testing.T) {
	tb, calls := newFlowWizard(t)
	const (
		chatID = int64(9002)
		userID = int64(1)
	)
	reality := seedRealityInbound(t, "verify-fail", "Reality", 4471)
	tb.startAddClientForInbound(chatID, userID, reality.Id)
	tapFlowAdmin(tb, chatID, userID, cbAddClientFlow)
	tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVision)
	draft := draftFor(chatID, userID)
	email := draft.email
	actor := chatUser{chatID: chatID, userID: userID}

	bomb := errors.New("verification read failed")
	const hook = "test:fail_tgbot_flow_verification"
	if err := database.GetDB().Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table != "client_inbounds" {
			return
		}
		if _, ok := tx.Statement.Dest.(*[]string); ok {
			_ = tx.AddError(bomb)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.GetDB().Callback().Query().Remove(hook) })
	beforeAnswers := countMethod(calls(), "answerCallbackQuery")
	tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")
	_ = database.GetDB().Callback().Query().Remove(hook)

	want := tb.I18nBot("tgbot.messages.flow_verify_failed", "ClientEmail=="+email, "Error=="+bomb.Error())
	noticeFound := false
	for _, call := range calls() {
		if call.Method == "sendMessage" && call.text() == want {
			noticeFound = true
		}
	}
	if !noticeFound {
		t.Errorf("missing verification-failed notice %q", want)
	}
	if got := lastCallbackAnswer(t, calls()); got != want {
		t.Errorf("callback answer = %q, want warning %q", got, want)
	}
	if got := countMethod(calls(), "answerCallbackQuery"); got != beforeAnswers+1 {
		t.Errorf("answers = %d, want %d", got, beforeAnswers+1)
	}
	if sc, ok := tb.screens().get(chatID); !ok || sc.kind != "client" {
		t.Errorf("screen after verification failure = %#v, want client card", sc)
	}
	if addClientDrafts.isCurrent(actor, draft) {
		t.Error("draft remained current after successful create")
	}
	var rec model.ClientRecord
	if err := database.GetDB().Where("email = ?", email).First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if actual, err := (&service.ClientService{}).EffectiveFlow(nil, rec.Id); err != nil || actual != draftFlowVision {
		t.Errorf("EffectiveFlow = %q, err=%v; want persisted %q", actual, err, draftFlowVision)
	}
}

func waitForMutexBlock(t *testing.T, marker string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		for _, block := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(block, marker) && strings.Contains(block, "sync.(*Mutex).Lock") {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutine %s did not block on the draft lock", marker)
		}
		runtime.Gosched()
	}
}

func waitChannel(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestAddClientFlowQueuedSubmitStopsAfterDraftReset(t *testing.T) {
	tb, calls := newFlowWizard(t)
	const (
		chatID = int64(9003)
		userID = int64(1)
	)
	reality := seedRealityInbound(t, "queued-submit", "Reality", 4472)
	tb.startAddClientForInbound(chatID, userID, reality.Id)
	tapFlowAdmin(tb, chatID, userID, cbAddClientFlow)
	tapFlowAdmin(tb, chatID, userID, cbAddClientFlowVision)
	draft := draftFor(chatID, userID)
	email := draft.email
	db := database.GetDB()

	var creates atomic.Int32
	createEntered := make(chan struct{})
	releaseCreate := make(chan struct{})
	var releaseCreateOnce sync.Once
	releaseCreateFn := func() { releaseCreateOnce.Do(func() { close(releaseCreate) }) }
	t.Cleanup(releaseCreateFn)
	const createHook = "test:block_tgbot_flow_submit_create"
	if err := db.Callback().Create().Before("gorm:create").Register(createHook, func(tx *gorm.DB) {
		if tx.Statement.Table != "clients" {
			return
		}
		if creates.Add(1) == 1 {
			close(createEntered)
			<-releaseCreate
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Create().Remove(createHook) })

	verifyStarted := make(chan struct{})
	releaseVerify := make(chan struct{})
	var releaseVerifyOnce sync.Once
	releaseVerifyFn := func() { releaseVerifyOnce.Do(func() { close(releaseVerify) }) }
	t.Cleanup(releaseVerifyFn)
	var verifyHookOnce sync.Once
	const verifyHook = "test:block_tgbot_flow_verify"
	if err := db.Callback().Query().After("gorm:query").Register(verifyHook, func(tx *gorm.DB) {
		if tx.Error != nil || tx.Statement == nil || tx.Statement.Table != "client_inbounds" {
			return
		}
		if _, ok := tx.Statement.Dest.(*[]string); !ok {
			return
		}
		verifyHookOnce.Do(func() {
			close(verifyStarted)
			<-releaseVerify
		})
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(verifyHook) })

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")
	}()
	waitChannel(t, createEntered, "first submit create")

	secondTap := func() {
		tapFlowAdmin(tb, chatID, userID, "add_client_submit_enable")
	}
	marker := runtime.FuncForPC(reflect.ValueOf(secondTap).Pointer()).Name()
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		secondTap()
	}()
	waitForMutexBlock(t, marker)
	releaseCreateFn()

	waitChannel(t, verifyStarted, "post-create verification")
	if err := db.Exec("ALTER TABLE inbounds RENAME TO inbounds_offline").Error; err != nil {
		t.Fatal(err)
	}
	releaseVerifyFn()
	waitChannel(t, firstDone, "first submit completion")
	waitChannel(t, secondDone, "queued submit completion")
	if err := db.Exec("ALTER TABLE inbounds_offline RENAME TO inbounds").Error; err != nil {
		t.Fatal(err)
	}

	if got := creates.Load(); got != 1 {
		t.Fatalf("client create attempts = %d, want 1", got)
	}
	var clients int64
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Count(&clients).Error; err != nil {
		t.Fatal(err)
	}
	if clients != 1 {
		t.Fatalf("saved clients = %d, want 1", clients)
	}
	if sc, ok := tb.screens().get(chatID); !ok || sc.kind != "client" {
		t.Fatalf("screen = %#v, want the saved client card preserved", sc)
	}
	if got := countMethod(calls(), "sendMessage"); got != 0 {
		t.Errorf("queued stale submit posted %d notice(s), want none", got)
	}
}
