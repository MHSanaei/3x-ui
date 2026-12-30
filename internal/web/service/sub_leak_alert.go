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
// switch, or without an enabled notifier that selected the event. An error means neither.
func (s *SettingService) GetSubLeakAlertRule() (SubLeakAlertRule, bool, error) {
	on, err := s.GetSubLeakAlertEnable()
	if err != nil {
		return SubLeakAlertRule{}, false, err
	}
	if !on || !s.notifierListens(eventbus.EventSubLeakDetected) {
		return SubLeakAlertRule{}, false, nil
	}
	maxIPs, err := s.GetSubLeakAlertMaxIPs()
	if err != nil {
		return SubLeakAlertRule{}, false, err
	}
	hours, err := s.GetSubLeakAlertWindowHours()
	if err != nil {
		return SubLeakAlertRule{}, false, err
	}
	if maxIPs < subleak.MinLimit {
		maxIPs = subleak.DefaultLimit
	}
	if hours < subleak.MinWindowHours {
		hours = int(subleak.DefaultWindow.Hours())
	}
	return SubLeakAlertRule{
		MaxIPs:      min(maxIPs, subleak.MaxLimit),
		WindowHours: min(hours, subleak.MaxWindowHours),
	}, true, nil
}
