package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestVerifyStartedXrayKeepsAnUnreapedCandidateVisible(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	bin := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", bin)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(filepath.Join(bin, xray.GetBinaryName()), []byte(testxray.CoreScript("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	process := xray.NewProcess(&xray.Config{InboundConfigs: []xray.InboundConfig{{Tag: "candidate", Port: 12345, Protocol: "vless"}}})
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Stop() })

	previous := xrayReadiness
	xrayReadiness = func(context.Context, *xray.Process) error { return errors.New("not ready") }
	t.Cleanup(func() { xrayReadiness = previous })

	svc := &XrayService{stopCore: func(*xray.Process) error { return errors.New("stop failed") }}
	err := svc.verifyStartedXray(process)
	if !errors.Is(err, errXrayCandidateNotReaped) {
		t.Fatalf("verify error = %v, want an unreaped candidate", err)
	}
	if !process.IsRunning() {
		t.Fatal("the fixture process was unexpectedly stopped")
	}
}
