package job

import (
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/subleak"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// SubLeakAlertPeriod is how often the subscriptions that crossed the limit are reported.
const SubLeakAlertPeriod = time.Minute

// subLeakAlertListed caps the subscriptions one alert names, so a limit set too low still
// yields one short message per check.
const subLeakAlertListed = 10

// SubLeakAlertJob publishes sub.leak.detected for the subscriptions fetched from more distinct
// addresses than the configured limit since its last check.
type SubLeakAlertJob struct {
	settingService service.SettingService
}

func NewSubLeakAlertJob() *SubLeakAlertJob { return &SubLeakAlertJob{} }

// Run reports once per check. While the rule is off, or nobody listens, nothing is recorded,
// so fetches from that time are never reported later.
func (j *SubLeakAlertJob) Run() {
	rule, on := j.settingService.GetSubLeakAlertRule()
	if !on {
		subleak.Disable()
		return
	}
	detector := subleak.Use(rule.MaxIPs, time.Duration(rule.WindowHours)*time.Hour)
	reports := detector.Drain()
	if len(reports) == 0 || EventBus == nil {
		return
	}

	listed := reports[:min(len(reports), subLeakAlertListed)]
	data := &eventbus.SubLeakData{
		More:        len(reports) - len(listed),
		LimitIPs:    detector.Limit(),
		WindowHours: detector.WindowHours(),
	}
	for _, report := range listed {
		data.Subscriptions = append(data.Subscriptions, eventbus.SubLeak{
			Label:                 report.Label,
			Emails:                report.Labels.Emails,
			MoreEmails:            report.Labels.More,
			MoreEmailsApprox:      report.Labels.MoreApprox,
			DistinctIPs:           report.DistinctIPs,
			DistinctIPsLowerBound: report.LowerBound,
			SampleIPs:             report.SampleIPs,
		})
	}
	// Source names the first subscription so the notifiers' per-source throttles
	// do not swallow the next check's alert as a repeat of this one.
	EventBus.Publish(eventbus.Event{Type: eventbus.EventSubLeakDetected, Source: listed[0].Label, Data: data})
}
