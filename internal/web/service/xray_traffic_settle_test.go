package service

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

func TestStopXraySettlesTrafficBeforeStoppingCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	_, core := setupDepletionCoreFixture(t, "settle-stop@test")
	t.Cleanup(func() { SetXrayTrafficSettler(nil) })
	settleCalls := 0
	SetXrayTrafficSettler(func(ctx context.Context) error {
		settleCalls++
		if !core.IsRunning() {
			t.Error("traffic settlement ran after the core stopped")
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Error("traffic settlement context has no deadline")
		}
		return nil
	})
	if err := (&XrayService{}).StopXrayFrom(XrayOriginManual); err != nil {
		t.Fatalf("StopXrayFrom: %v", err)
	}
	if settleCalls != 1 {
		t.Fatalf("settlement calls = %d, want 1", settleCalls)
	}
	if core.IsRunning() {
		t.Fatal("core is still running after StopXrayFrom")
	}
}

func TestStopXrayExposesTrafficSettlementFailureAfterStopping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	_, core := setupDepletionCoreFixture(t, "settle-stop-error@test")
	t.Cleanup(func() { SetXrayTrafficSettler(nil) })
	settleErr := errors.New("stats unavailable")
	SetXrayTrafficSettler(func(context.Context) error { return settleErr })
	err := (&XrayService{}).StopXrayFrom(XrayOriginManual)
	if !errors.Is(err, settleErr) {
		t.Fatalf("StopXrayFrom error = %v, want settlement failure", err)
	}
	if core.IsRunning() {
		t.Fatal("settlement failure must not leave a panel-shutdown core running")
	}
}

func TestRestartXraySettlesTrafficBeforeStoppingServingCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	_, previous := setupDepletionCoreFixture(t, "settle-restart@test")
	t.Cleanup(func() { SetXrayTrafficSettler(nil) })
	settled := false
	SetXrayTrafficSettler(func(context.Context) error {
		if !previous.IsRunning() {
			t.Error("traffic settlement ran after the old core stopped")
		}
		settled = true
		return nil
	})
	if err := (&XrayService{}).RestartXrayFrom(true, XrayOriginManual); err != nil {
		t.Fatalf("RestartXrayFrom: %v", err)
	}
	if !settled {
		t.Fatal("restart did not settle the old core's traffic")
	}
	current := XrayProcess()
	if current == nil || current == previous || !current.IsRunning() {
		t.Fatal("restart did not replace the serving core")
	}
}
