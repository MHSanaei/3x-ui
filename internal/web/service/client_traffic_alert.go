package service

import (
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/trafficalert"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// ClientTrafficAlertRule reports a client that uses more than LimitMB within Minutes.
type ClientTrafficAlertRule struct {
	LimitMB int
	Minutes int
}

// GetClientTrafficAlertRule returns the rule and whether anything wants it:
// it is off without a limit, a window, or an enabled notifier that selected the event.
func (s *SettingService) GetClientTrafficAlertRule() (ClientTrafficAlertRule, bool) {
	limitMB, err := s.getInt("clientTrafficAlertMB")
	if err != nil || limitMB <= 0 {
		return ClientTrafficAlertRule{}, false
	}
	minutes, err := s.getInt("clientTrafficAlertMinutes")
	if err != nil || minutes <= 0 {
		return ClientTrafficAlertRule{}, false
	}
	if !s.notifierListens(eventbus.EventClientTrafficHigh) {
		return ClientTrafficAlertRule{}, false
	}
	return ClientTrafficAlertRule{LimitMB: limitMB, Minutes: minutes}, true
}

func (s *SettingService) notifierListens(event eventbus.EventType) bool {
	for _, notifier := range []struct {
		enabled func() (bool, error)
		events  func() (string, error)
	}{
		{s.GetTgbotEnabled, s.GetTgEnabledEvents},
		{s.GetSmtpEnable, s.GetSmtpEnabledEvents},
		{s.GetDiscordBotEnable, s.GetDiscordEnabledEvents},
		{s.GetWechatEnable, s.GetWechatEnabledEvents},
	} {
		if on, err := notifier.enabled(); err != nil || !on {
			continue
		}
		events, err := notifier.events()
		if err != nil {
			continue
		}
		for selected := range strings.SplitSeq(events, ",") {
			if strings.TrimSpace(selected) == string(event) {
				return true
			}
		}
	}
	return false
}

// ClientTrafficCounters returns the committed lifetime usage of every client,
// whichever core or node carried it.
func (s *InboundService) ClientTrafficCounters() ([]trafficalert.Counter, error) {
	rows, err := database.GetDB().Model(&xray.ClientTraffic{}).Select("id", "up", "down").Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var counters []trafficalert.Counter
	for rows.Next() {
		var (
			id       int
			up, down int64
		)
		if err := rows.Scan(&id, &up, &down); err != nil {
			return nil, err
		}
		counters = append(counters, trafficalert.Counter{ID: id, Used: up + down})
	}
	return counters, rows.Err()
}

// ClientEmailsByTrafficID resolves client_traffics row ids to client emails.
func (s *InboundService) ClientEmailsByTrafficID(ids []int) (map[int]string, error) {
	var rows []xray.ClientTraffic
	if err := database.GetDB().Model(&xray.ClientTraffic{}).Select("id", "email").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	emails := make(map[int]string, len(rows))
	for _, row := range rows {
		emails[row.Id] = row.Email
	}
	return emails, nil
}
