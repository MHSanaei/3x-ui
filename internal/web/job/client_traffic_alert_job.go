package job

import (
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/trafficalert"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// ClientTrafficAlertPeriod is how often the job must run: the detector reads
// a longer pause between two checks as a missed one.
const ClientTrafficAlertPeriod = time.Minute

// clientTrafficAlertListed caps the clients one alert names, so a limit set
// too low still yields one short message per check.
const clientTrafficAlertListed = 10

// ClientTrafficAlertJob publishes client.traffic.high for clients whose
// committed usage inside the configured window crosses the configured limit.
type ClientTrafficAlertJob struct {
	settingService service.SettingService
	inboundService service.InboundService
	detector       *trafficalert.Detector
	minutes        int
	now            func() time.Time
}

// NewClientTrafficAlertJob creates the job with an empty window.
func NewClientTrafficAlertJob() *ClientTrafficAlertJob {
	return &ClientTrafficAlertJob{now: time.Now}
}

// Run takes one snapshot of the usage counters. While the rule is off it reads
// nothing and keeps nothing, so usage from that time is never reported later.
func (j *ClientTrafficAlertJob) Run() {
	rule, on := j.settingService.GetClientTrafficAlertRule()
	if !on {
		j.detector = nil
		return
	}
	if j.detector == nil || j.minutes != rule.Minutes {
		j.detector = trafficalert.New(time.Duration(rule.Minutes)*time.Minute, ClientTrafficAlertPeriod)
		j.minutes = rule.Minutes
	}
	counters, err := j.inboundService.ClientTrafficCounters()
	if err != nil {
		logger.Warning("client traffic alert: read usage counters failed:", err)
		return
	}
	over := j.detector.Observe(j.now(), int64(rule.LimitMB)<<20, counters)
	if len(over) == 0 || EventBus == nil {
		return
	}

	listed := over[:min(len(over), clientTrafficAlertListed)]
	ids := make([]int, len(listed))
	for i, o := range listed {
		ids[i] = o.ID
	}
	emails, err := j.inboundService.ClientEmailsByTrafficID(ids)
	if err != nil {
		logger.Warning("client traffic alert: resolve client emails failed:", err)
		return
	}
	data := &eventbus.ClientTrafficData{More: len(over) - len(listed), LimitMB: rule.LimitMB, Minutes: rule.Minutes}
	for _, o := range listed {
		if email, found := emails[o.ID]; found {
			data.Clients = append(data.Clients, eventbus.ClientTrafficUsage{Email: email, Bytes: o.Bytes})
		}
	}
	if len(data.Clients) == 0 {
		return
	}
	// Source names the heaviest client so the notifiers' per-source throttles
	// do not swallow the next check's alert as a repeat of this one.
	EventBus.Publish(eventbus.Event{Type: eventbus.EventClientTrafficHigh, Source: data.Clients[0].Email, Data: data})
}
