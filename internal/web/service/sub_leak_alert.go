package service

import (
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/subleak"
)

// SubLeakAlertRule reports a subscription fetched from more than MaxIPs distinct addresses
// within WindowHours.
type SubLeakAlertRule struct {
	MaxIPs      int
	WindowHours int
}

// GetSubLeakAlertRule returns the rule and whether anything wants it: it is off without the
// switch, or without an enabled notifier that selected the event.
func (s *SettingService) GetSubLeakAlertRule() (SubLeakAlertRule, bool) {
	if on, err := s.GetSubLeakAlertEnable(); err != nil || !on {
		return SubLeakAlertRule{}, false
	}
	if !s.notifierListens(eventbus.EventSubLeakDetected) {
		return SubLeakAlertRule{}, false
	}
	maxIPs, err := s.GetSubLeakAlertMaxIPs()
	if err != nil || maxIPs < subleak.MinLimit {
		maxIPs = subleak.DefaultLimit
	}
	hours, err := s.GetSubLeakAlertWindowHours()
	if err != nil || hours < subleak.MinWindowHours {
		hours = int(subleak.DefaultWindow.Hours())
	}
	return SubLeakAlertRule{
		MaxIPs:      min(maxIPs, subleak.MaxLimit),
		WindowHours: min(hours, subleak.MaxWindowHours),
	}, true
}
