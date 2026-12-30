package tgbot

import (
	"errors"
	"fmt"
	"html"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"github.com/google/uuid"
	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"
)

func (t *Tgbot) buildClientDraftMessage(draft *clientDraft, snap draftFlowSnapshot) string {
	now := time.Now().UnixMilli()

	expiry := ""
	switch {
	case draft.expiryTime == 0:
		expiry = t.I18nBot("tgbot.unlimited")
	case draft.expiryTime < 0:
		expiry = fmt.Sprintf("%s %s", common.FirstUseDays(draft.expiryTime), t.I18nBot("tgbot.days"))
	default:
		diff := draft.expiryTime - now
		if diff > 172800000 {
			expiry = time.UnixMilli(draft.expiryTime).Format("2006-01-02 15:04:05")
		} else {
			expiry = fmt.Sprintf("%d %s", diff/3600000, t.I18nBot("tgbot.hours"))
		}
	}

	traffic := t.I18nBot("tgbot.unlimited")
	if draft.totalGB > 0 {
		traffic = common.FormatTraffic(draft.totalGB)
	}

	ipLimit := t.I18nBot("tgbot.unlimited")
	if draft.limitIP > 0 {
		ipLimit = fmt.Sprint(draft.limitIP)
	}

	attached := t.describeDraftInbounds(draft.receiverInboundIDs, snap)
	if attached == "" {
		attached = "—"
	}

	comment := draft.comment
	if comment == "" {
		comment = "—"
	}

	tgID := draft.tgID
	if tgID == "" {
		tgID = "—"
	}

	var b strings.Builder
	b.WriteString("📝 <b>Черновик нового клиента</b>\r\n")
	fmt.Fprintf(&b, "📧 Почта: <code>%s</code>\r\n", html.EscapeString(draft.email))
	fmt.Fprintf(&b, "🔗 Входящие: %s\r\n", html.EscapeString(attached))
	t.writeDraftFlow(&b, draft, snap)
	fmt.Fprintf(&b, "📊 Трафик: %s\r\n", traffic)
	fmt.Fprintf(&b, "📅 Окончание: %s\r\n", expiry)
	fmt.Fprintf(&b, "🔢 Лимит IP: %s\r\n", ipLimit)
	fmt.Fprintf(&b, "👤 Telegram ID: %s\r\n", html.EscapeString(tgID))
	fmt.Fprintf(&b, "💬 Комментарий: %s\r\n", html.EscapeString(comment))
	return b.String()
}

// describeDraftInbounds formats the selected inbound remarks from one snapshot.
func (t *Tgbot) describeDraftInbounds(ids []int, snap draftFlowSnapshot) string {
	if len(ids) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		label := ""
		if target, err := snap.target(id); err == nil {
			label = target.Remark
		}
		if label == "" {
			label = fmt.Sprintf("#%d", id)
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

func (t *Tgbot) writeDraftFlow(b *strings.Builder, draft *clientDraft, snap draftFlowSnapshot) {
	if snap.hasErrors() {
		flow := draft.flow
		if !validDraftFlow(flow) {
			flow = draftFlowNone
		}
		b.WriteString(t.I18nBot("tgbot.messages.flow_label", "Flow=="+t.draftFlowLabel(flow)) + "\r\n")
		b.WriteString(t.I18nBot("tgbot.messages.flow_check_failed") + "\r\n")
		return
	}
	if !snap.hasCapable() {
		b.WriteString(t.I18nBot("tgbot.messages.flow_label", "Flow=="+t.draftFlowLabel(draftFlowNone)) + "\r\n")
		if len(snap.ids) == 0 {
			b.WriteString(t.I18nBot("tgbot.messages.flow_attach_hint") + "\r\n")
		} else {
			b.WriteString(t.I18nBot("tgbot.messages.flow_not_applicable") + "\r\n")
		}
		return
	}
	flow := draft.flow
	if !validDraftFlow(flow) {
		flow = draftFlowNone
	}
	b.WriteString(t.I18nBot("tgbot.messages.flow_label", "Flow=="+t.draftFlowLabel(flow)) + "\r\n")
	b.WriteString(t.I18nBot("tgbot.messages.flow_scope_note") + "\r\n")
}

// describeAttachedInbounds returns a short "remark1, remark2" list for the given
// inbound ids, falling back to "#id" when an inbound can't be loaded.
func (t *Tgbot) describeAttachedInbounds(ids []int) string {
	if len(ids) == 0 {
		return ""
	}
	remarks, _ := t.inboundService.GetInboundRemarks(ids)
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		label := remarks[id]
		if label == "" {
			label = fmt.Sprintf("#%d", id)
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

type draftSubmitValidationError struct {
	err error
}

func (e draftSubmitValidationError) Error() string { return e.err.Error() }

func (e draftSubmitValidationError) Unwrap() error { return e.err }

func isDraftSubmitValidationError(err error) bool {
	var validationErr draftSubmitValidationError
	return errors.As(err, &validationErr)
}

// submitAddClient sends the client once; preflight is not atomic against a
// simultaneous inbound edit, and Create remains the write-time Flow gate.
func (t *Tgbot) submitAddClient(draft *clientDraft, snap draftFlowSnapshot) (bool, error) {
	if err := t.validateDraftInbounds(draft, snap); err != nil {
		return false, draftSubmitValidationError{err: err}
	}
	if !validDraftFlow(draft.flow) {
		draft.flow = draftFlowNone
		return false, draftSubmitValidationError{err: errors.New(t.I18nBot("tgbot.messages.flow_not_supported"))}
	}
	if draft.flow != draftFlowNone && !snap.hasCapable() {
		draft.flow = draftFlowNone
		return false, draftSubmitValidationError{err: errors.New(t.I18nBot("tgbot.messages.flow_cleared"))}
	}

	inboundIDs := slices.Clone(draft.receiverInboundIDs)
	tgIDInt, _ := strconv.ParseInt(draft.tgID, 10, 64)
	client := model.Client{
		Email:      draft.email,
		Enable:     draft.enable,
		LimitIP:    draft.limitIP,
		TotalGB:    draft.totalGB,
		ExpiryTime: draft.expiryTime,
		SubID:      draft.subID,
		Comment:    draft.comment,
		Reset:      draft.reset,
		TgID:       tgIDInt,
		Flow:       draft.flow,
	}

	return t.clientService.Create(&t.inboundService, &service.ClientCreatePayload{
		Client:     client,
		InboundIds: inboundIDs,
	})
}

func validSubscriptionBase(raw, subID string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return false
	}
	return validSubscriptionHost(u.Hostname(), subID)
}

func looksLikeUUID(value string) bool {
	_, err := uuid.Parse(strings.TrimSpace(value))
	return err == nil
}

func (t *Tgbot) handleDraftSubmit(q *telego.CallbackQuery, actor chatUser, draft *clientDraft, snap draftFlowSnapshot) {
	chatID := q.Message.GetChat().ID
	draft.enable = q.Data == "add_client_submit_enable"
	requested := draft.flow
	email := draft.email
	if _, err := t.submitAddClient(draft, snap); err != nil {
		t.sendNotice(chatID, t.I18nBot("tgbot.messages.error_add_client", "error=="+err.Error()))
		t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.answers.errorOperation"))
		if len(draft.receiverInboundIDs) > 0 && isDraftSubmitValidationError(err) {
			t.addClientWithSnapshot(chatID, draft, "", snap, q.Message.GetMessageID())
		}
		return
	}
	addClientDrafts.reset(actor)
	warning := ""
	if requested != draftFlowNone {
		warning = t.verifyDraftFlow(email, requested)
	}
	t.searchClientScreen(chatID, email)
	if warning != "" {
		t.sendNotice(chatID, warning)
		t.sendCallbackAnswerTgBot(q.ID, warning)
		return
	}
	t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.answers.successfulOperation"))
}

func (t *Tgbot) verifyDraftFlow(email, requested string) string {
	rec, err := t.clientService.GetRecordByEmail(nil, email)
	if err == nil && rec != nil {
		var actual string
		actual, err = t.clientService.EffectiveFlow(nil, rec.Id)
		if err == nil {
			if actual == requested {
				return ""
			}
			return t.I18nBot("tgbot.messages.flow_saved_mismatch",
				"ClientEmail=="+email,
				"Requested=="+t.draftFlowLabel(requested),
				"Actual=="+t.draftFlowLabel(actual))
		}
	}
	if err == nil {
		err = errors.New("client record not found")
	}
	return t.I18nBot("tgbot.messages.flow_verify_failed", "ClientEmail=="+email, "Error=="+err.Error())
}

// buildSubscriptionURLs builds the subscription page URL and JSON subscription
// URL the same way the panel's Client Information page does.
func (t *Tgbot) buildSubscriptionURLs(email string) (string, string, error) {
	_, client, err := t.inboundService.GetClientByEmail(email)
	if err != nil || client == nil {
		return "", "", errors.New("client not found")
	}

	subURI, _ := t.settingService.GetSubURI()
	subJsonURI, _ := t.settingService.GetSubJsonURI()
	subJsonEnable, _ := t.settingService.GetSubJsonEnable()
	subPath, _ := t.settingService.GetSubPath()
	subJsonPath, _ := t.settingService.GetSubJsonPath()

	if !validSubscriptionBase(subURI, client.SubID) {
		subURI = ""
	}
	if !validSubscriptionBase(subJsonURI, client.SubID) {
		subJsonURI = ""
	}

	scheme, host := t.subscriptionBase(client.SubID)
	subURL := ""
	if subURI != "" {
		if !strings.HasSuffix(subURI, "/") {
			subURI += "/"
		}
		subURL = subURI + client.SubID
	} else {
		subURL = fmt.Sprintf("%s://%s%s%s", scheme, host, normalizedSubPath(subPath), client.SubID)
	}

	subJsonURL := ""
	if subJsonEnable {
		switch {
		case subJsonURI != "":
			if !strings.HasSuffix(subJsonURI, "/") {
				subJsonURI += "/"
			}
			subJsonURL = subJsonURI + client.SubID
		default:
			jsonBase := scheme + "://" + host
			if base := baseFromURI(subURI); base != "" {
				jsonBase = base
			}
			subJsonURL = fmt.Sprintf("%s%s%s", jsonBase, normalizedSubPath(subJsonPath), client.SubID)
		}
	}
	return subURL, subJsonURL, nil
}

// subscriptionBase resolves the reachable host and scheme for a subscription
// link. The configured sub domain wins, then the host the panel was opened on.
func (t *Tgbot) subscriptionBase(subID string) (string, string) {
	subPort, _ := t.settingService.GetSubPort()
	subDomain, _ := t.settingService.GetSubDomain()
	webDomain, _ := t.settingService.GetWebDomain()
	subKeyFile, _ := t.settingService.GetSubKeyFile()
	subCertFile, _ := t.settingService.GetSubCertFile()

	tls := subKeyFile != "" && subCertFile != ""
	scheme := "http"
	if tls {
		scheme = "https"
	}

	domain := ""
	for _, candidate := range []string{subDomain, webDomain, service.PanelHost(), hostname} {
		if host := hostFromRaw(candidate); validSubscriptionHost(host, subID) {
			domain = host
			break
		}
	}
	if domain == "" {
		domain = "localhost"
	}
	omitPort := subPort <= 0 || (subPort == 443 && tls) || (subPort == 80 && !tls)
	return scheme, common.FormatAuthority(domain, subPort, !omitPort)
}

func validSubscriptionHost(host, subID string) bool {
	if host == "" || strings.EqualFold(host, "localhost") || looksLikeUUID(host) || strings.EqualFold(host, subID) {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return false
	}
	return true
}

// hostFromRaw keeps only the host part of a configured domain, with or without
// its port, so a stored "domain:port" cannot grow a second port.
func hostFromRaw(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil {
			return u.Hostname()
		}
		return ""
	}
	if ip := net.ParseIP(strings.Trim(raw, "[]")); ip != nil {
		return ip.String()
	}
	if u, err := url.Parse("//" + raw); err == nil {
		return u.Hostname()
	}
	return ""
}

func normalizedSubPath(path string) string {
	if path == "" {
		return "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if !strings.HasSuffix(path, "/") {
		path += "/"
	}
	return path
}

func baseFromURI(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// clientSubLinks builds the subscription's links in-process for the host subURL
// names; fetching subURL instead fails whenever that host does not resolve here.
func (t *Tgbot) clientSubLinks(chatID int64, email, subURL string) ([]string, error) {
	u, err := url.Parse(subURL)
	if err != nil {
		return nil, err
	}
	_, client, err := t.inboundService.GetClientByEmail(email)
	if err != nil || client == nil {
		return nil, errors.New("client not found")
	}
	access := t.configAccessFor(chatID, client.SubID)
	var links []string
	switch {
	case access == service.SubConfigsNone:
		return nil, nil
	case access == service.SubConfigsHandImport:
		links, err = t.inboundService.GetHandImportSubLinks(u.Hostname(), client.SubID)
	case strings.TrimSpace(client.SubID) == "":
		// A client stored without a subId has no subscription to look up; build
		// its own links by email, as the panel's client page does.
		links, err = t.inboundService.GetAllClientLinks(u.Hostname(), email)
	default:
		links, err = t.inboundService.GetSubLinks(u.Hostname(), client.SubID)
	}
	if err != nil {
		return nil, err
	}
	// The setting or the limit can change while the links are built; the sub page checks again too.
	final := t.configAccessFor(chatID, client.SubID)
	if final == service.SubConfigsNone || (final == service.SubConfigsHandImport && access != final) {
		return nil, nil
	}
	return links, nil
}

// configAccessFor gives an admin every config and a customer what its sub page lists,
// since the bot is not a registered device either.
func (t *Tgbot) configAccessFor(chatID int64, subID string) service.SubConfigAccess {
	if checkAdmin(chatID) {
		return service.SubConfigsAll
	}
	access, err := t.clientService.ConfigAccessWithoutDevice(subID)
	if err != nil {
		logger.Warning("decide which configs the bot may send failed:", err)
	}
	return access
}

// configsWithheldFrom lets a screen leave out the buttons clientSubLinks would answer with nothing.
func (t *Tgbot) configsWithheldFrom(chatID int64, email string) bool {
	_, client, err := t.inboundService.GetClientByEmail(email)
	if err != nil || client == nil {
		return false
	}
	switch t.configAccessFor(chatID, client.SubID) {
	case service.SubConfigsNone:
		return true
	case service.SubConfigsHandImport:
		links, err := t.individualLinks(chatID, email)
		if err != nil {
			logger.Warning("build the bot's hand-imported links failed:", err)
		}
		return err != nil || len(links) == 0
	}
	return false
}

// clientInfoMsg formats client information message based on traffic and flags.
func (t *Tgbot) clientInfoMsg(
	traffic *xray.ClientTraffic,
	printEnabled bool,
	printOnline bool,
	printActive bool,
	printDate bool,
	printTraffic bool,
	printRefreshed bool,
) string {
	now := time.Now().Unix()
	expiryTime := ""
	flag := false
	diff := traffic.ExpiryTime/1000 - now
	if traffic.ExpiryTime == 0 {
		expiryTime = t.I18nBot("tgbot.unlimited")
	} else if traffic.ExpiryTime < 0 {
		// A negative expiry counts days from first use, not a date; the disabled
		// branch below would otherwise render it as a 1969 timestamp.
		expiryTime = fmt.Sprintf("%s %s", common.FirstUseDays(traffic.ExpiryTime), t.I18nBot("tgbot.days"))
		flag = true
	} else if diff > 172800 || !traffic.Enable {
		expiryTime = time.Unix((traffic.ExpiryTime / 1000), 0).Format("2006-01-02 15:04:05")
		if diff > 0 {
			days := diff / 86400
			hours := (diff % 86400) / 3600
			minutes := (diff % 3600) / 60
			remainingTime := ""
			if days > 0 {
				remainingTime += fmt.Sprintf("%d %s ", days, t.I18nBot("tgbot.days"))
			}
			if hours > 0 {
				remainingTime += fmt.Sprintf("%d %s ", hours, t.I18nBot("tgbot.hours"))
			}
			if minutes > 0 {
				remainingTime += fmt.Sprintf("%d %s", minutes, t.I18nBot("tgbot.minutes"))
			}
			expiryTime += fmt.Sprintf(" (%s)", remainingTime)
		}
	} else {
		expiryTime = fmt.Sprintf("%d %s", diff/3600, t.I18nBot("tgbot.hours"))
		flag = true
	}

	total := ""
	if traffic.Total == 0 {
		total = t.I18nBot("tgbot.unlimited")
	} else {
		total = common.FormatTraffic(traffic.Total)
	}

	enabled := ""
	isEnabled, err := t.clientService.CheckIsEnabledByEmail(&t.inboundService, traffic.Email)
	if err != nil {
		logger.Warning(err)
		enabled = t.I18nBot("tgbot.wentWrong")
	} else if isEnabled {
		enabled = t.I18nBot("tgbot.messages.yes")
	} else {
		enabled = t.I18nBot("tgbot.messages.no")
	}

	active := ""
	if traffic.Enable {
		active = t.I18nBot("tgbot.messages.yes")
	} else {
		active = t.I18nBot("tgbot.messages.no")
	}

	status := t.I18nBot("tgbot.offline")
	isOnline := false
	if slices.Contains(t.inboundService.GetOnlineClients(), traffic.Email) {
		status = t.I18nBot("tgbot.online")
		isOnline = true
	}

	output := ""
	output += t.I18nBot("tgbot.messages.email", "Email=="+traffic.Email)
	if attachIds, err := t.clientService.GetInboundIdsForEmail(nil, traffic.Email); err == nil && len(attachIds) > 0 {
		output += fmt.Sprintf("🔗 Входящие: %s\r\n", html.EscapeString(t.describeAttachedInbounds(attachIds)))
	}
	if printEnabled {
		output += t.I18nBot("tgbot.messages.enabled", "Enable=="+enabled)
	}
	if printOnline {
		output += t.I18nBot("tgbot.messages.online", "Status=="+status)
		if !isOnline && traffic.LastOnline > 0 {
			output += t.I18nBot("tgbot.messages.lastOnline", "Time=="+time.UnixMilli(traffic.LastOnline).Format("2006-01-02 15:04:05"))
		}
	}
	if printActive {
		output += t.I18nBot("tgbot.messages.active", "Enable=="+active)
	}
	if printDate {
		if flag {
			output += t.I18nBot("tgbot.messages.expireIn", "Time=="+expiryTime)
		} else {
			output += t.I18nBot("tgbot.messages.expire", "Time=="+expiryTime)
		}
	}
	if printTraffic {
		output += t.I18nBot("tgbot.messages.upload", "Upload=="+common.FormatTraffic(traffic.Up))
		output += t.I18nBot("tgbot.messages.download", "Download=="+common.FormatTraffic(traffic.Down))
		output += t.I18nBot("tgbot.messages.total", "UpDown=="+common.FormatTraffic((traffic.Up+traffic.Down)), "Total=="+total)
	}
	if printRefreshed {
		output += t.I18nBot("tgbot.messages.refreshedOn", "Time=="+time.Now().Format("2006-01-02 15:04:05"))
	}

	return output
}

// clientOwnedByTgUser reports whether email belongs to a client bound to this
// Telegram account, the same list the self-service usage command reads.
func (t *Tgbot) clientOwnedByTgUser(tgUserID int64, email string) bool {
	traffics, err := t.inboundService.GetClientTrafficTgBot(tgUserID)
	if err != nil {
		return false
	}
	for _, traffic := range traffics {
		if traffic.Email == email {
			return true
		}
	}
	return false
}

// getClientUsage retrieves and sends client usage information to the chat.
func (t *Tgbot) getClientUsage(chatId int64, tgUserID int64, delivery screenDelivery, email ...string) {
	traffics, err := t.inboundService.GetClientTrafficTgBot(tgUserID)
	if err != nil {
		logger.Warning(err)
		msg := t.I18nBot("tgbot.wentWrong")
		t.SendMsgToTgbot(chatId, msg)
		return
	}

	if len(traffics) == 0 {
		t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.answers.askToAddUserId", "TgUserID=="+strconv.FormatInt(tgUserID, 10)))
		return
	}

	// A client sees only its own card, and never the admin keyboard: every button
	// on it (reset traffic, limits, IP limit, enable/disable) acts on an account.
	if t.levelOf(tgUserID) != levelAdmin {
		t.screenClientHome(chatId, tgUserID, delivery)
		return
	}

	output := ""

	if len(traffics) > 0 {
		if len(email) > 0 {
			for _, traffic := range traffics {
				if traffic.Email == email[0] {
					output := t.clientInfoMsg(traffic, true, true, true, true, true, false)
					t.SendMsgToTgbot(chatId, output)
					return
				}
			}
			msg := t.I18nBot("tgbot.noResult")
			t.SendMsgToTgbot(chatId, msg)
			return
		} else {
			for _, traffic := range traffics {
				output += t.clientInfoMsg(traffic, true, true, true, true, true, false)
				output += "\r\n"
			}
		}
	}

	output += t.I18nBot("tgbot.messages.refreshedOn", "Time=="+time.Now().Format("2006-01-02 15:04:05"))
	rows := [][]telego.InlineKeyboardButton{}
	if len(email) > 0 {
		rows = t.clientRows(email[0])
	} else if len(traffics) > 0 {
		rows = t.clientRows(traffics[0].Email)
	}
	t.renderScreen(chatId, t.newScreen("client", output, rows...), delivery)
}

// getCommonClientButtonsWithSnapshot returns the draft keyboard, showing Flow
// only when a selected inbound supports it.
func (t *Tgbot) getCommonClientButtonsWithSnapshot(draft *clientDraft, snap draftFlowSnapshot) [][]telego.InlineKeyboardButton {
	attachLabel := t.I18nBot("tgbot.buttons.attachInbound",
		"Count=="+strconv.Itoa(len(draft.receiverInboundIDs)))
	rows := [][]telego.InlineKeyboardButton{
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.change_email")).WithCallbackData("add_client_ch_default_email"),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.change_comment")).WithCallbackData("add_client_ch_default_comment"),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.limitTraffic")).WithCallbackData("add_client_ch_default_traffic"),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.resetExpire")).WithCallbackData("add_client_ch_default_exp"),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.ipLimit")).WithCallbackData("add_client_ch_default_ip_limit"),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.setTGUser")).WithCallbackData("add_client_ch_default_tg_id"),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(attachLabel).WithCallbackData("add_client_attach_more"),
		),
	}
	if snap.hasCapable() {
		flow := draft.flow
		if !validDraftFlow(flow) {
			flow = draftFlowNone
		}
		rows = append(rows, tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.messages.flow_label", "Flow=="+t.draftFlowLabel(flow))).WithCallbackData(cbAddClientFlow),
		))
	}
	rows = append(rows,
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.submitDisable")).WithCallbackData("add_client_submit_disable"),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.submitEnable")).WithCallbackData("add_client_submit_enable"),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData("add_client_cancel"),
		),
	)
	return rows
}

// addClient renders the draft as the chat's screen: the wizard keeps ONE
// message, and a value picker can edit it without losing the card.
func (t *Tgbot) addClient(chatId int64, draft *clientDraft, msg string, messageID ...int) {
	snap := t.resolveDraftFlow(draft.receiverInboundIDs)
	t.addClientWithSnapshot(chatId, draft, msg, snap, messageID...)
}

func (t *Tgbot) addClientWithSnapshot(chatId int64, draft *clientDraft, msg string, snap draftFlowSnapshot, messageID ...int) {
	if len(messageID) > 0 {
		t.adoptScreen(chatId, messageID[0])
	}
	body := msg
	if body == "" {
		body = t.buildClientDraftMessage(draft, snap)
	}
	t.renderScreen(chatId, t.newScreen("wizard", body, t.getCommonClientButtonsWithSnapshot(draft, snap)...))
}
