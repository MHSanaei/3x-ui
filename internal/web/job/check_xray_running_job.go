// Package job provides background job implementations for the 3x-ui web panel,
// including traffic monitoring, system checks, and periodic maintenance tasks.
package job

import (
	"errors"
	"math/rand/v2"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// EventBus is set from web layer to publish events.
var EventBus *eventbus.Bus

// CheckXrayRunningJob monitors Xray process health and restarts it if it crashes.
type CheckXrayRunningJob struct {
	xrayService    service.XrayService
	checkTime      int
	failedAttempts int
	nextAttempt    time.Time
	healthySince   time.Time
}

// NewCheckXrayRunningJob creates a new Xray health check job instance.
func NewCheckXrayRunningJob() *CheckXrayRunningJob {
	return new(CheckXrayRunningJob)
}

const (
	xrayWatchdogMaxDelay   = time.Minute
	xrayWatchdogHealthyFor = 30 * time.Second
)

// Run confirms the core is down before restarting it. A short-lived child
// does not reset the retry delay.
func (j *CheckXrayRunningJob) Run() {
	j.check(time.Now, j.xrayService.DidXrayCrash(), func() error {
		return j.xrayService.RestartXrayFrom(false, service.XrayOriginWatchdog)
	})
}

func (j *CheckXrayRunningJob) check(now func() time.Time, crashed bool, restart func() error) {
	j.checkWithAdmission(now, crashed, restart, j.xrayService.HasRetryAdmissionBackoff)
}

func (j *CheckXrayRunningJob) checkWithAdmission(now func() time.Time, crashed bool, restart func() error, hasSharedBackoff func() bool) {
	if !crashed {
		j.checkTime = 0
		if j.healthySince.IsZero() {
			j.healthySince = now()
		} else if now().Sub(j.healthySince) >= xrayWatchdogHealthyFor {
			j.failedAttempts = 0
			j.nextAttempt = time.Time{}
		}
		return
	}
	j.healthySince = time.Time{}
	j.checkTime = min(2, j.checkTime+1)
	if j.checkTime < 2 || now().Before(j.nextAttempt) {
		return
	}
	err := restart()
	j.checkTime = 0
	if errors.Is(err, service.ErrXrayCandidateDeferred) {
		return
	}
	if err != nil {
		logger.Error("Restart xray failed:", err)
		if hasSharedBackoff != nil && hasSharedBackoff() {
			return
		}
	}
	base := time.Second << min(j.failedAttempts+1, 6)
	delay := min(base+rand.N(time.Second), xrayWatchdogMaxDelay)
	j.failedAttempts = min(j.failedAttempts+1, 6)
	j.nextAttempt = now().Add(delay)
}
