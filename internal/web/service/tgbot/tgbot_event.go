package tgbot

import (
	"fmt"
	"html"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

var cachedHostname string

func getHostname() string {
	if cachedHostname != "" {
		return cachedHostname
	}
	h, err := os.Hostname()
	if err != nil {
		cachedHostname = "unknown"
	} else {
		cachedHostname = h
	}
	return cachedHostname
}

// HandleEvent is the eventbus subscriber callback: one kind of event keeps ONE
// live card per admin chat, so a repeat edits it instead of a wall of messages.
func (t *Tgbot) HandleEvent(e eventbus.Event) {
	if !t.isEventEnabled(e.Type) {
		return
	}
	msg := t.formatEventMessage(e)
	if msg == "" {
		return
	}
	kind := t.eventNoticeKind(e)
	for _, adminID := range adminSnapshot() {
		t.liveNotice(adminID, kind, msg)
	}
}

// eventNoticeKind is the live card a repeat of this event edits. A login success
// must not fold into the failure card from the same IP: outcome is part of the key.
func (t *Tgbot) eventNoticeKind(e eventbus.Event) string {
	if e.Type == eventbus.EventLoginAttempt {
		if data, ok := e.Data.(*eventbus.LoginEventData); ok {
			return string(e.Type) + ":" + e.Source + ":" + data.Status
		}
	}
	return string(e.Type) + ":" + e.NotificationSource()
}

func (t *Tgbot) isEventEnabled(eventType eventbus.EventType) bool {
	events, err := t.settingService.GetTgEnabledEvents()
	if err != nil || events == "" {
		return false
	}
	for e := range strings.SplitSeq(events, ",") {
		if strings.TrimSpace(e) == string(eventType) {
			return true
		}
	}
	return false
}

// oneLine keeps a value the panel did not write itself on its own line of an
// alert: control characters and Unicode line separators become spaces.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, s)
}

func (t *Tgbot) formatEventMessage(e eventbus.Event) string {
	host := getHostname()
	header := fmt.Sprintf("<b>📡 %s</b>\n", host)

	switch e.Type {
	case eventbus.EventOutboundDown:
		msg := header + t.I18nBot("tgbot.messages.eventOutboundDown",
			"Tag=="+e.Source)
		if data, ok := e.Data.(*eventbus.OutboundHealthData); ok {
			if data.Error != "" {
				msg += "\n" + t.I18nBot("tgbot.messages.eventErrorDetail",
					"Error=="+data.Error)
			}
			if data.Delay > 0 {
				msg += "\n" + t.I18nBot("tgbot.messages.eventDelayDetail",
					"Delay=="+fmt.Sprintf("%d", data.Delay))
			}
		}
		return msg

	case eventbus.EventOutboundUp:
		msg := header + t.I18nBot("tgbot.messages.eventOutboundUp",
			"Tag=="+e.Source)
		if data, ok := e.Data.(*eventbus.OutboundHealthData); ok && data.Delay > 0 {
			msg += "\n" + t.I18nBot("tgbot.messages.eventDelayDetail",
				"Delay=="+fmt.Sprintf("%d", data.Delay))
		}
		return msg

	case eventbus.EventXrayCrash:
		errStr := ""
		if e.Data != nil {
			errStr = fmt.Sprint(e.Data)
		}
		msg := header + "🔥 " + t.I18nBot("tgbot.messages.eventXrayCrash")
		if errStr != "" {
			msg += "\n" + t.I18nBot("tgbot.messages.eventXrayCrashError", "Error=="+errStr)
		}
		return msg

	case eventbus.EventNodeDown:
		msg := header + "🔴 " + t.I18nBot("tgbot.messages.eventNodeDown", "Name=="+e.Source)
		if data, ok := e.Data.(*eventbus.NodeHealthData); ok && data.XrayError != "" {
			msg += "\n" + t.I18nBot("tgbot.messages.eventErrorDetail", "Error=="+data.XrayError)
		}
		return msg

	case eventbus.EventNodeUp:
		msg := header + "🟢 " + t.I18nBot("tgbot.messages.eventNodeUp", "Name=="+e.Source)
		if data, ok := e.Data.(*eventbus.NodeHealthData); ok && data.LatencyMs > 0 {
			msg += "\n" + t.I18nBot("tgbot.messages.eventDelayDetail", "Delay=="+fmt.Sprintf("%d", data.LatencyMs))
		}
		return msg

	case eventbus.EventNodeTrafficFailed, eventbus.EventNodeTrafficRecovered:
		icon := "🔴 "
		if e.Type == eventbus.EventNodeTrafficRecovered {
			icon = "🟢 "
		}
		return header + icon + service.NodeTrafficTitle(e, t.I18nBot) + "\n" + html.EscapeString(oneLine(e.NotificationSource()))

	case eventbus.EventCPUHigh:
		if data, ok := e.Data.(*eventbus.SystemMetricData); ok {
			tgCpu, err := t.settingService.GetTgCpu()
			if err != nil || tgCpu <= 0 || data.Percent <= float64(tgCpu) {
				return ""
			}
			return header + "🔴 " + t.I18nBot("tgbot.messages.cpuThreshold",
				"Percent=="+strconv.FormatFloat(data.Percent, 'f', 2, 64),
				"Threshold=="+strconv.Itoa(tgCpu))
		}
		return ""

	case eventbus.EventMemoryHigh:
		if data, ok := e.Data.(*eventbus.SystemMetricData); ok {
			tgMemory, err := t.settingService.GetTgMemory()
			if err != nil || tgMemory <= 0 || data.Percent <= float64(tgMemory) {
				return ""
			}
			return header + "🔴 " + t.I18nBot("tgbot.messages.memoryThreshold",
				"Percent=="+strconv.FormatFloat(data.Percent, 'f', 2, 64),
				"Threshold=="+strconv.Itoa(tgMemory))
		}
		return ""

	case eventbus.EventClientTrafficHigh:
		data, ok := e.Data.(*eventbus.ClientTrafficData)
		if !ok {
			return ""
		}
		msg := header + "🚦 " + t.I18nBot("tgbot.messages.clientTrafficHigh",
			"Limit=="+strconv.Itoa(data.LimitMB), "Minutes=="+strconv.Itoa(data.Minutes))
		for _, client := range data.Clients {
			msg += "\n" + html.EscapeString(client.Email) + " — " + common.FormatTraffic(client.Bytes)
		}
		if data.More > 0 {
			msg += "\n" + t.I18nBot("tgbot.messages.clientTrafficMore", "Count=="+strconv.Itoa(data.More))
		}
		return msg

	case eventbus.EventSubLeakDetected:
		data, ok := e.Data.(*eventbus.SubLeakData)
		if !ok {
			return ""
		}
		msg := header + "⚠️ " + t.I18nBot("tgbot.messages.subLeakDetected",
			"Count=="+data.DistinctIPsLabel(),
			"Limit=="+strconv.Itoa(data.LimitIPs),
			"Hours=="+strconv.Itoa(data.WindowHours))
		msg += "\nFingerprint: <code>" + html.EscapeString(oneLine(eventbus.CleanSubLeakLabel(data.Fingerprint))) + "</code>"
		if len(data.Emails) > 0 {
			escaped := make([]string, len(data.Emails))
			for i, email := range data.Emails {
				escaped[i] = html.EscapeString(oneLine(eventbus.CleanSubLeakLabel(email)))
			}
			msg += "\n👤 " + strings.Join(escaped, ", ")
			if more := data.MoreEmailsLabel(); more != "" {
				msg += " (+" + more + ")"
			}
		}
		if len(data.SampleIPs) > 0 {
			ips := make([]string, len(data.SampleIPs))
			for i, ip := range data.SampleIPs {
				ips[i] = html.EscapeString(oneLine(eventbus.CleanSubLeakLabel(ip)))
			}
			msg += "\nIPs: " + strings.Join(ips, ", ")
		}
		return msg

	case eventbus.EventLoginAttempt:
		if data, ok := e.Data.(*eventbus.LoginEventData); ok {
			if data.Status == "success" {
				msg := t.I18nBot("tgbot.messages.loginSuccess")
				msg += t.I18nBot("tgbot.messages.hostname", "Hostname=="+host)
				msg += t.I18nBot("tgbot.messages.username", "Username=="+oneLine(data.Username))
				msg += t.I18nBot("tgbot.messages.ip", "IP=="+data.IP)
				msg += t.I18nBot("tgbot.messages.time", "Time=="+data.Time)
				return msg
			}
			msg := t.I18nBot("tgbot.messages.loginFailed")
			msg += t.I18nBot("tgbot.messages.hostname", "Hostname=="+host)
			if data.Reason != "" {
				msg += t.I18nBot("tgbot.messages.reason", "Reason=="+data.Reason)
			}
			msg += t.I18nBot("tgbot.messages.username", "Username=="+oneLine(data.Username))
			msg += t.I18nBot("tgbot.messages.ip", "IP=="+data.IP)
			msg += t.I18nBot("tgbot.messages.time", "Time=="+data.Time)
			return msg
		}
		return header + t.I18nBot("tgbot.messages.eventLoginFallback", "Source=="+e.Source)
	}

	return ""
}
