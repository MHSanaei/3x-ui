package tgbot

import (
	"fmt"
	"html"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// reportHeader opens the report: the schedule it ran on and when.
func (t *Tgbot) reportHeader(runTime string) string {
	msg := ""
	if runTime != "" {
		msg += t.I18nBot("tgbot.messages.report", "RunTime=="+runTime)
	}
	msg += t.I18nBot("tgbot.messages.datetime", "DateTime=="+time.Now().Format("2006-01-02 15:04:05"))
	return msg
}

// SendReport sends the periodic report as ONE message per admin: a report that
// arrived as a pile left every part but the last one undismissable.
func (t *Tgbot) SendReport() {
	if !t.IsRunning() {
		return
	}
	runTime, err := t.settingService.GetTgbotRuntime()
	if err != nil {
		runTime = ""
	}
	body := t.reportHeader(runTime)
	body += t.prepareServerUsageInfo()
	if deplete := t.depleteReport(); deplete != "" {
		body += "\r\n\r\n" + deplete
	}
	for _, adminID := range adminSnapshot() {
		t.sendReport(adminID, body)
	}

	// Per-client alerts stay their own dismissable messages, one live card per
	// client, rather than being folded into the report.
	t.notifyExhausted()

	backupEnable, err := t.settingService.GetTgBotBackup()
	if err == nil && backupEnable {
		t.SendBackupToAdmins()
	}
}

// reportPrev tracks each chat's last report message, so a new run replaces it.
var reportPrev = struct {
	mu  sync.Mutex
	msg map[int64]int
}{msg: map[int64]int{}}

func reportPrevGet(chatID int64) (int, bool) {
	reportPrev.mu.Lock()
	defer reportPrev.mu.Unlock()
	id, ok := reportPrev.msg[chatID]
	return id, ok
}

func reportPrevSet(chatID int64, id int) {
	reportPrev.mu.Lock()
	defer reportPrev.mu.Unlock()
	reportPrev.msg[chatID] = id
}

// sendReport posts the report paged and dismissable, replacing the previous run's.
func (t *Tgbot) sendReport(chatID int64, body string) {
	if body == "" {
		return
	}
	if prev, ok := reportPrevGet(chatID); ok {
		t.deleteOwnMessage(chatID, prev)
	}
	last := 0
	for _, chunk := range pageMessage(body, telegramPageLimit) {
		id := t.sendNoticeReturningID(chatID, chunk)
		if id != 0 {
			last = id
		}
	}
	if last != 0 {
		reportPrevSet(chatID, last)
	}
}

// backupSummary is the caption that travels with a scheduled backup.
func (t *Tgbot) backupSummary() string {
	summary := t.I18nBot("tgbot.messages.hostname", "Hostname=="+hostname)
	summary += t.I18nBot("tgbot.messages.backupTime", "Time=="+time.Now().Format("2006-01-02 15:04:05"))
	return trimCaption(summary+"\n\n"+t.depleteReport(), botCaptionLimit)
}

// SendBackupToAdmins sends the database and, when it exists, the generated Xray
// config to admin chats. A failed DB read is reported, not sent silently.
func (t *Tgbot) SendBackupToAdmins() {
	if !t.IsRunning() {
		return
	}
	dbData, err := t.serverService.GetDb()
	if err != nil {
		logger.Error("Error in getting db backup: ", err)
	}
	dbFilename := t.serverService.BackupFilename("")
	config, configErr := os.ReadFile(xray.GetConfigPath())
	if configErr != nil {
		logger.Warning("Cannot read the Xray config for the backup: ", configErr)
	}
	admins := adminSnapshot()
	for i, adminId := range admins {
		if dbData == nil {
			t.sendNotice(adminId, t.I18nBot("tgbot.messages.backupFailed"))
		} else {
			t.sendBackupFile(adminId, dbData, dbFilename, t.backupSummary())
			time.Sleep(500 * time.Millisecond)
			if configErr == nil {
				t.sendBackupFile(adminId, config, "config.json", "")
			}
		}
		// Add delay between sends to avoid Telegram rate limits
		if i < len(admins)-1 {
			time.Sleep(1 * time.Second)
		}
	}
}

// xrayVersionLabel translates the placeholder reported when the Xray version is not known.
func (t *Tgbot) xrayVersionLabel(version string) string {
	if version == "Unknown" {
		return t.I18nBot("tgbot.unknown")
	}
	return version
}

// xrayStateLabel translates an Xray process state with the dashboard's own labels.
func (t *Tgbot) xrayStateLabel(state service.ProcessState) string {
	switch state {
	case service.Running:
		return t.I18nBot("pages.index.xrayStatusRunning")
	case service.Stop:
		return t.I18nBot("pages.index.xrayStatusStop")
	case service.Error:
		return t.I18nBot("pages.index.xrayStatusError")
	default:
		return t.I18nBot("pages.index.xrayStatusUnknown")
	}
}

// prepareServerUsageInfo prepares the server usage information string.
func (t *Tgbot) prepareServerUsageInfo() string {
	// Check if we have cached data first
	if cachedStats, found := t.getCachedServerStats(); found {
		return cachedStats
	}

	info, ipv4, ipv6 := "", "", ""

	// get latest status of server with caching
	if cachedStatus, found := t.getCachedStatus(); found {
		t.lastStatus = cachedStatus
	} else {
		t.lastStatus = t.serverService.GetStatus(t.lastStatus)
		t.setCachedStatus(t.lastStatus)
	}
	onlines := t.inboundService.GetOnlineClients()

	info += t.I18nBot("tgbot.messages.hostname", "Hostname=="+hostname)
	info += t.I18nBot("tgbot.messages.version", "Version=="+config.GetPanelVersion())
	info += t.I18nBot("tgbot.messages.xrayVersion", "XrayVersion=="+t.xrayVersionLabel(t.lastStatus.Xray.Version))

	// get ip address
	netInterfaces, err := net.Interfaces()
	if err != nil {
		logger.Error("net.Interfaces failed, err: ", err.Error())
		info += t.I18nBot("tgbot.messages.ip", "IP=="+t.I18nBot("tgbot.unknown"))
		info += "\r\n"
	} else {
		for i := range netInterfaces {
			if (netInterfaces[i].Flags & net.FlagUp) != 0 {
				addrs, _ := netInterfaces[i].Addrs()

				for _, address := range addrs {
					if ipnet, ok := address.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
						if ipnet.IP.To4() != nil {
							ipv4 += ipnet.IP.String() + " "
						} else if ipnet.IP.To16() != nil && !ipnet.IP.IsLinkLocalUnicast() {
							ipv6 += ipnet.IP.String() + " "
						}
					}
				}
			}
		}

		info += t.I18nBot("tgbot.messages.ipv4", "IPv4=="+ipv4)
		info += t.I18nBot("tgbot.messages.ipv6", "IPv6=="+ipv6)
	}

	uptime, uptimeUnit := "—", ""
	if t.lastStatus.MetricAvailable("uptime") {
		uptime = strconv.FormatUint(t.lastStatus.Uptime/86400, 10)
		uptimeUnit = t.I18nBot("tgbot.days")
	}
	info += t.I18nBot("tgbot.messages.serverUpTime", "UpTime=="+uptime, "Unit=="+uptimeUnit)
	info += t.I18nBot("tgbot.messages.serverLoad", "Load1=="+strconv.FormatFloat(t.lastStatus.Loads[0], 'f', 2, 64), "Load2=="+strconv.FormatFloat(t.lastStatus.Loads[1], 'f', 2, 64), "Load3=="+strconv.FormatFloat(t.lastStatus.Loads[2], 'f', 2, 64))
	info += t.I18nBot("tgbot.messages.serverMemory", "Current=="+common.FormatTraffic(int64(t.lastStatus.Mem.Current)), "Total=="+common.FormatTraffic(int64(t.lastStatus.Mem.Total)))
	info += t.I18nBot("tgbot.messages.onlinesCount", "Count=="+fmt.Sprint(len(onlines)))
	info += t.I18nBot("tgbot.messages.tcpCount", "Count=="+strconv.Itoa(t.lastStatus.TcpCount))
	info += t.I18nBot("tgbot.messages.udpCount", "Count=="+strconv.Itoa(t.lastStatus.UdpCount))
	if t.lastStatus.MetricAvailable("netTraffic") {
		info += t.I18nBot("tgbot.messages.traffic", "Total=="+common.FormatTraffic(int64(t.lastStatus.NetTraffic.Sent+t.lastStatus.NetTraffic.Recv)), "Upload=="+common.FormatTraffic(int64(t.lastStatus.NetTraffic.Sent)), "Download=="+common.FormatTraffic(int64(t.lastStatus.NetTraffic.Recv)))
	} else {
		info += t.I18nBot("pages.settings.networkTrafficUnavailable") + "\r\n"
	}
	info += t.I18nBot("tgbot.messages.xrayStatus", "State=="+t.xrayStateLabel(t.lastStatus.Xray.State))

	// Cache the complete server stats
	t.setCachedServerStats(info)

	return info
}

const (
	loginFailAlertWindow = 1 * time.Minute
	// Distinct source addresses alerted per window; the address is the caller's
	// to vary, so this ceiling keeps a broad flood below the notifier queue size.
	loginFailAlertMaxSources = 10
)

var loginFailAlerts = &loginFailAlertGate{}

// loginFailAlertGate throttles failed-login alerts before they reach the bus: the
// notifiers exempt login events from their cooldown, so a flood crowds out every other alert.
type loginFailAlertGate struct {
	mu          sync.Mutex
	windowStart time.Time
	sources     map[string]struct{}
}

// allow passes the first failure of each source address in a window.
func (g *loginFailAlertGate) allow(ip string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Sub(g.windowStart) >= loginFailAlertWindow {
		g.windowStart = now
		g.sources = make(map[string]struct{}, loginFailAlertMaxSources)
	}
	if _, seen := g.sources[ip]; seen || len(g.sources) >= loginFailAlertMaxSources {
		return false
	}
	g.sources[ip] = struct{}{}
	return true
}

// UserLoginNotify publishes a login event to the event bus. Successful logins
// are always published; failed ones are throttled by loginFailAlerts.
func (t *Tgbot) UserLoginNotify(attempt LoginAttempt) {
	if attempt.Username == "" || attempt.IP == "" || attempt.Time == "" {
		logger.Warning("UserLoginNotify failed, invalid info!")
		return
	}

	if EventBus == nil {
		return
	}

	status := "fail"
	if attempt.Status == LoginSuccess {
		status = "success"
	} else if !loginFailAlerts.allow(attempt.IP, time.Now()) {
		return
	}

	EventBus.Publish(eventbus.Event{
		Type:   eventbus.EventLoginAttempt,
		Source: attempt.IP,
		Data: &eventbus.LoginEventData{
			Username: attempt.Username,
			IP:       attempt.IP,
			Time:     attempt.Time,
			Status:   status,
			Reason:   attempt.Reason,
		},
	})
}

// notifyExhausted sends notifications for exhausted clients.
func (t *Tgbot) notifyExhausted() {
	trDiff := int64(0)
	exDiff := int64(0)
	now := time.Now().Unix() * 1000

	TrafficThreshold, err := t.settingService.GetTrafficDiff()
	if err == nil && TrafficThreshold > 0 {
		trDiff = int64(TrafficThreshold) * 1073741824
	}
	ExpireThreshold, err := t.settingService.GetExpireDiff()
	if err == nil && ExpireThreshold > 0 {
		exDiff = int64(ExpireThreshold) * 86400000
	}
	inbounds, err := t.inboundService.GetAllInbounds()
	if err != nil {
		logger.Warning("Unable to load Inbounds", err)
	}

	chatIDsDone := make(map[int64]struct{})
	for _, inbound := range inbounds {
		if inbound.Enable {
			if len(inbound.ClientStats) > 0 {
				clients, err := t.inboundService.ListClientsForInbound(inbound.Id)
				if err == nil {
					for _, client := range clients {
						if client.TgID != 0 {
							chatID := client.TgID
							if _, done := chatIDsDone[chatID]; !done && !checkAdmin(chatID) {
								chatIDsDone[chatID] = struct{}{}
								var disabledClients []xray.ClientTraffic
								var exhaustedClients []xray.ClientTraffic
								traffics, err := t.inboundService.GetClientTrafficTgBot(client.TgID)
								if err != nil {
									logger.Warningf("Unable to load Telegram client traffic for %d: %v", chatID, err)
								}
								if err == nil && len(traffics) > 0 {
									var output strings.Builder
									output.WriteString(t.I18nBot("tgbot.messages.exhaustedCount", "Type=="+t.I18nBot("tgbot.clients")))
									for _, traffic := range traffics {
										if traffic.Enable {
											if (traffic.ExpiryTime > 0 && (traffic.ExpiryTime-now < exDiff)) ||
												(traffic.Total > 0 && (traffic.Total-(traffic.Up+traffic.Down) < trDiff)) {
												exhaustedClients = append(exhaustedClients, *traffic)
											}
										} else {
											disabledClients = append(disabledClients, *traffic)
										}
									}
									if len(exhaustedClients) > 0 {
										output.WriteString(t.I18nBot("tgbot.messages.disabled", "Disabled=="+strconv.Itoa(len(disabledClients))))
										if len(disabledClients) > 0 {
											output.WriteString(t.I18nBot("tgbot.clients"))
											output.WriteString(":\r\n")
											for _, traffic := range disabledClients {
												output.WriteString(" ")
												output.WriteString(html.EscapeString(traffic.Email))
											}
											output.WriteString("\r\n")
										}
										output.WriteString("\r\n")
										output.WriteString(t.I18nBot("tgbot.messages.depleteSoon", "Deplete=="+strconv.Itoa(len(exhaustedClients))))
										for _, traffic := range exhaustedClients {
											output.WriteString(t.clientInfoMsg(&traffic, true, false, false, true, true, false))
											output.WriteString("\r\n")
										}
										// The alert is routine and daily: give it the same dismiss the
										// rest of the bot uses instead of a message a client cannot clear.
										t.sendNotice(chatID, output.String())
									}
								}
							}
						}
					}
				}
			}
		}
	}
}
