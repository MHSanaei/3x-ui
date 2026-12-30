package job

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

const (
	// periodicResetConcurrency bounds how many inbounds one run resets at once: each waits on its node,
	// so one at a time a few hanging nodes stretched a run for hours.
	periodicResetConcurrency = 8
	// TrafficResetStep is how often the job has to run: in no time zone does a period begin in between.
	TrafficResetStep = 15 * time.Minute
	// clockIsRightAfter is how long the clock has to stay behind the last run to be believed.
	clockIsRightAfter = time.Hour
)

var trafficResetPeriods = []string{"hourly", "daily", "weekly", "monthly"}

// PeriodicTrafficResetJob resets the inbounds and the clients whose reset period began since its last run, also
// when that was before the panel was started.
type PeriodicTrafficResetJob struct {
	inboundService service.InboundService
	clientService  service.ClientService
	xrayService    service.XrayService
	location       *time.Location

	running sync.Mutex
	// clockBehindSince is when the clock was first seen behind the last run.
	clockBehindSince time.Time
}

// NewPeriodicTrafficResetJob creates the job of a panel whose schedules follow location.
func NewPeriodicTrafficResetJob(location *time.Location) *PeriodicTrafficResetJob {
	return &PeriodicTrafficResetJob{location: location}
}

// periodNumber counts the periods up to at, by the clock at shows. A day whose midnight the clocks skip is
// counted like any other.
func periodNumber(period string, resetDay int, at time.Time) int64 {
	_, offset := at.Zone()
	switch period {
	case "hourly":
		return (at.Unix() + int64(offset%3600)) / 3600
	case "monthly":
		month := int64(at.Year())*12 + int64(at.Month())
		lastDay := time.Date(at.Year(), at.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
		if at.Day() < min(max(resetDay, 1), lastDay) {
			month--
		}
		return month
	}
	days := (at.Unix() + int64(offset)) / 86400
	if period == "weekly" {
		// The first day of 1970 was a Thursday, and a week begins on Sunday.
		return (days + 4) / 7
	}
	return days
}

// resetWindow is the time a run of the job answers for.
type resetWindow struct {
	since, now time.Time
	// missed: a period that began in it may have begun a while ago.
	missed bool
	own    *time.Location
	zones  map[string]*time.Location
}

func newResetWindow(since, now time.Time, own *time.Location) *resetWindow {
	step := now.Truncate(TrafficResetStep)
	return &resetWindow{
		since: since, now: now, own: own, zones: map[string]*time.Location{"": own},
		missed: now.Sub(step) > service.ScheduledResetWindow || since.Before(step.Add(-TrafficResetStep)),
	}
}

func (w *resetWindow) reason() service.ResetReason {
	if w.missed {
		return service.ResetMissed
	}
	return service.ResetOnSchedule
}

// location reads a zone. One this server does not know is left to its own clock.
func (w *resetWindow) location(zone string) *time.Location {
	loc, known := w.zones[zone]
	if !known {
		var err error
		if loc, err = service.ResetZoneLocation(zone); err != nil {
			logger.Warningf("traffic reset: unknown time zone %q, using this server's: %v", zone, err)
			loc = w.own
		}
		w.zones[zone] = loc
	}
	return loc
}

// begins reports whether a period began in the window. lastReset only counts for a missed one: a build that
// kept no record of its runs has made that reset already.
func (w *resetWindow) begins(period string, resetDay int, zone string, lastReset int64) bool {
	since, loc := w.since, w.location(zone)
	if made := time.UnixMilli(lastReset); w.missed && made.After(since) && !made.After(w.now) {
		since = made
	}
	return periodNumber(period, resetDay, since.In(loc)) < periodNumber(period, resetDay, w.now.In(loc))
}

func forEachResetBounded(n int, reset func(i int)) {
	sem := make(chan struct{}, periodicResetConcurrency)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		common.GoRecover("periodic-traffic-reset", func() {
			defer wg.Done()
			defer func() { <-sem }()
			reset(i)
		})
	}
	wg.Wait()
}

// Run resets the inbounds whose period began, then the clients carrying a period on their own (#5497).
func (j *PeriodicTrafficResetJob) Run() {
	j.runAt(time.Now())
}

func (j *PeriodicTrafficResetJob) runAt(now time.Time) {
	j.running.Lock()
	defer j.running.Unlock()

	since, owed, err := service.LastTrafficResets()
	if err != nil {
		logger.Warning("Failed to read when the traffic resets last ran:", err)
		return
	}
	if since.IsZero() || j.clockWasAhead(since, now) {
		since = now
	}
	if now.Before(since) {
		return
	}
	window := newResetWindow(since, now, j.location)
	// Both lists before the first reset, which stamps the inbounds the second one is judged by.
	inbounds, err := j.dueInbounds(window, owed)
	if err != nil {
		logger.Warning("Failed to get inbounds for traffic reset:", err)
		return
	}
	clients, owedClients, err := j.dueClients(window, owed.Clients)
	if err != nil {
		logger.Warning("Failed to get clients for traffic reset:", err)
		return
	}
	var failed service.OwedTrafficResets
	needRestart := j.resetInbounds(inbounds, &failed)
	needRestart = j.resetClients(clients, window.reason(), &failed) || needRestart
	needRestart = j.resetClients(owedClients, service.ResetMissed, &failed) || needRestart
	// Dropping this leaves a re-enabled client absent from the running core until something unrelated restarts it.
	if needRestart {
		j.xrayService.SetToNeedRestart()
	}
	if err := service.SaveTrafficResets(now, failed); err != nil {
		logger.Warning("Failed to store when the traffic resets ran:", err)
	}
}

// clockWasAhead tells a clock that has been put right since the last run from one that has yet to be set after
// a boot, for which the last run has to be kept.
func (j *PeriodicTrafficResetJob) clockWasAhead(since, now time.Time) bool {
	if !now.Before(since) {
		j.clockBehindSince = time.Time{}
		return false
	}
	if j.clockBehindSince.IsZero() {
		j.clockBehindSince = now
	}
	return now.Sub(j.clockBehindSince) >= clockIsRightAfter
}

// inboundReset is what is to be reset of an inbound.
type inboundReset struct {
	id                int
	counters, clients bool
	reason            service.ResetReason
}

// dueInbounds lists the inbounds whose period began, and what the owed ones still lack.
func (j *PeriodicTrafficResetJob) dueInbounds(window *resetWindow, owed service.OwedTrafficResets) ([]inboundReset, error) {
	inbounds, err := j.inboundService.GetInboundResetSchedules()
	if err != nil {
		return nil, err
	}
	var due []inboundReset
	for _, ib := range inbounds {
		reset := inboundReset{id: ib.Id, counters: true, clients: true, reason: window.reason()}
		if !window.begins(ib.TrafficReset, ib.TrafficResetDay, ib.TrafficResetZone, ib.LastTrafficResetTime) {
			reset.counters, reset.clients = slices.Contains(owed.Inbounds, ib.Id), slices.Contains(owed.InboundClients, ib.Id)
			reset.reason = service.ResetMissed
		}
		reset.clients = reset.clients && !ib.PreservesClientTraffic()
		if reset.counters || reset.clients {
			due = append(due, reset)
		}
	}
	return due, nil
}

// dueClients lists the clients whose own period began, and apart from them those of the owed ones that still
// have a period.
func (j *PeriodicTrafficResetJob) dueClients(window *resetWindow, owed []string) (due, late []string, err error) {
	zones, err := j.inboundService.GetResetZones()
	if err != nil {
		return nil, nil, err
	}
	for _, period := range trafficResetPeriods {
		anyDay := period
		if period == "monthly" {
			anyDay = "daily"
		}
		if len(owed) == 0 && !slices.ContainsFunc(zones, func(zone string) bool { return window.begins(anyDay, 0, zone, 0) }) {
			continue
		}
		cycles, err := j.clientService.GetClientsByTrafficReset(period)
		if err != nil {
			return nil, nil, err
		}
		for _, c := range cycles {
			switch {
			// A reset re-enables, which is right for a client the quota switched off
			// and wrong for one an operator switched off by hand.
			case !c.Enable && !c.Depleted():
			case window.begins(period, c.TrafficResetDay, c.Zone, c.InboundResetAt):
				due = append(due, c.Email)
			case slices.Contains(owed, c.Email):
				late = append(late, c.Email)
			}
		}
	}
	return due, late, nil
}

// resetInbounds adds to failed what could not be reset.
func (j *PeriodicTrafficResetJob) resetInbounds(inbounds []inboundReset, failed *service.OwedTrafficResets) bool {
	if len(inbounds) == 0 {
		return false
	}
	logger.Infof("Running periodic traffic reset job (%d matching inbounds)", len(inbounds))

	var needRestart atomic.Bool
	var mu sync.Mutex
	owe := func(list *[]int, id int) {
		mu.Lock()
		defer mu.Unlock()
		*list = append(*list, id)
	}
	forEachResetBounded(len(inbounds), func(i int) {
		inbound := inbounds[i]
		if inbound.counters {
			restart, err := j.inboundService.ResetInboundTrafficFor(inbound.id, inbound.reason)
			if err != nil {
				logger.Warning("Failed to reset traffic for inbound", inbound.id, ":", err)
				owe(&failed.Inbounds, inbound.id)
			}
			if restart {
				needRestart.Store(true)
			}
		}
		if inbound.clients {
			restart, err := j.clientService.ResetAllClientTrafficsFor(&j.inboundService, inbound.id, inbound.reason)
			if err != nil {
				logger.Warning("Failed to reset traffic for all users of inbound", inbound.id, ":", err)
				owe(&failed.InboundClients, inbound.id)
			}
			if restart {
				needRestart.Store(true)
			}
		}
	})
	logger.Infof("Periodic traffic reset completed: %d inbounds, %d failed and tried again at the next run",
		len(inbounds), len(failed.Inbounds)+len(failed.InboundClients))
	return needRestart.Load()
}

// resetClients resets clients whose cycle is set individually. A client inside an
// inbound on the same cycle is reset twice, which is harmless.
func (j *PeriodicTrafficResetJob) resetClients(emails []string, reason service.ResetReason, failed *service.OwedTrafficResets) bool {
	if len(emails) == 0 {
		return false
	}
	logger.Infof("Running periodic traffic reset job (%d matching clients)", len(emails))
	count, needRestart, err := j.clientService.BulkResetTrafficFor(&j.inboundService, emails, reason)
	if err != nil {
		logger.Warning("Failed to reset traffic for clients, trying again at the next run:", err)
		failed.Clients = append(failed.Clients, emails...)
	}
	if count > 0 {
		logger.Infof("Periodic traffic reset completed: %d clients reset", count)
	}
	return needRestart
}
