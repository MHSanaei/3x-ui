package job

import (
	"time"
	"unicode/utf8"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/subleak"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// SubLeakAlertPeriod is how often the subscriptions that crossed the limit are reported.
const SubLeakAlertPeriod = time.Minute

// One alert names at most subLeakAlertListed subscriptions and subLeakAlertRunes of client text,
// which keeps it inside a single Telegram message (4096 characters) in every panel language.
const (
	subLeakAlertListed     = 10
	subLeakAlertRunes      = 2400
	subLeakAlertEntryRunes = 150
)

// SubLeakAlertJob publishes sub.leak.detected for the subscriptions fetched from more distinct
// addresses than the configured limit since its last check.
type SubLeakAlertJob struct {
	settingService service.SettingService
}

func NewSubLeakAlertJob() *SubLeakAlertJob { return &SubLeakAlertJob{} }

// Run reports once per check. While the rule is off, or nobody listens, nothing is recorded,
// so fetches from that time are never reported later.
func (j *SubLeakAlertJob) Run() {
	rule, on, err := j.settingService.GetSubLeakAlertRule()
	if err != nil {
		// A setting that could not be read is not a rule switched off: the window is kept.
		logger.Warning("sub sharing alert: read the rule failed:", err)
		return
	}
	if !on {
		subleak.Disable()
		return
	}
	detector := subleak.Use(rule.MaxIPs, time.Duration(rule.WindowHours)*time.Hour)
	if EventBus == nil {
		return
	}

	data := &eventbus.SubLeakData{LimitIPs: detector.Limit(), WindowHours: detector.WindowHours()}
	runes := 0
	// What does not fit this alert stays with the detector and is named by the next check.
	detector.Drain(func(report subleak.Report) bool {
		entry := eventbus.SubLeak{
			Label:                 report.Label,
			Emails:                report.Labels.Emails,
			MoreEmails:            report.Labels.More,
			MoreEmailsApprox:      report.Labels.MoreApprox,
			DistinctIPs:           report.DistinctIPs,
			DistinctIPsLowerBound: report.LowerBound,
			SampleIPs:             report.SampleIPs,
		}
		size := subLeakAlertEntryRunes + utf8.RuneCountInString(entry.Clients()) + utf8.RuneCountInString(entry.Addresses())
		listed := len(data.Subscriptions)
		if listed == subLeakAlertListed || (listed > 0 && runes+size > subLeakAlertRunes) {
			return false
		}
		runes += size
		data.Subscriptions = append(data.Subscriptions, entry)
		return true
	})
	if len(data.Subscriptions) == 0 {
		return
	}
	// Source names the first subscription so the notifiers' per-source throttles
	// do not swallow the next check's alert as a repeat of this one.
	EventBus.Publish(eventbus.Event{Type: eventbus.EventSubLeakDetected, Source: data.Subscriptions[0].Label, Data: data})
}
