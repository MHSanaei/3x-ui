package service

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// collectOutgoingTrafficWith counts the reads of core's last counters and checks when each one runs.
func collectOutgoingTrafficWith(t *testing.T, core *xray.Process, result error) *int {
	t.Helper()
	calls := 0
	SetOutgoingTrafficCollector(func(ctx context.Context) error {
		calls++
		if !core.IsRunning() {
			t.Error("the final traffic was read after the core stopped")
		}
		if lock.TryLock() {
			lock.Unlock()
			t.Error("the final traffic was read outside the lifecycle lock, long before the stop")
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the final traffic read has no deadline")
		}
		return result
	})
	t.Cleanup(func() { SetOutgoingTrafficCollector(nil) })
	return &calls
}

func TestStopXrayReadsFinalTrafficBeforeStoppingCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	for name, collectErr := range map[string]error{"read": nil, "stats unavailable": errors.New("stats unavailable")} {
		t.Run(name, func(t *testing.T) {
			_, core := setupDepletionCoreFixture(t, "settle-stop@test")
			calls := collectOutgoingTrafficWith(t, core, collectErr)
			if err := (&XrayService{}).StopXrayFrom(XrayOriginManual); err != nil {
				t.Fatalf("StopXrayFrom of a core that stopped: %v", err)
			}
			if core.IsRunning() {
				t.Fatal("core is still running after StopXrayFrom")
			}
			if *calls != 1 {
				t.Fatalf("final traffic reads = %d, want 1", *calls)
			}
		})
	}
}

func TestRestartXrayReadsFinalTrafficOnlyWhenTheCoreIsReplaced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	_, previous := setupDepletionCoreFixture(t, "settle-restart@test")
	calls := collectOutgoingTrafficWith(t, previous, nil)
	if err := (&XrayService{}).RestartXrayFrom(false, XrayOriginManual); err != nil {
		t.Fatalf("RestartXrayFrom without a change: %v", err)
	}
	if XrayProcess() != previous || *calls != 0 {
		t.Fatalf("an unchanged config replaced the core (%t) or read its final traffic %d times", XrayProcess() != previous, *calls)
	}
	if err := (&XrayService{}).RestartXrayFrom(true, XrayOriginManual); err != nil {
		t.Fatalf("RestartXrayFrom: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("final traffic reads = %d, want 1", *calls)
	}
	if current := XrayProcess(); current == nil || current == previous || !current.IsRunning() {
		t.Fatal("restart did not replace the serving core")
	}
}

func TestXrayTrafficReadHonorsContextWhileAPollIsRunning(t *testing.T) {
	var service XrayService
	service.trafficMu.Lock()
	defer service.trafficMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, _, _, _, err := service.GetXrayTrafficWithCoverageContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context deadline exceeded", err)
	}
}
