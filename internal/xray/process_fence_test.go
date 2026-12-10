package xray

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
)

func TestStartFencedPublishesAuthorizationRewrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	bin := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", bin)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(GetBinaryPath(), []byte(testxray.CoreScript("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "config.json")
	cfg := &Config{InboundConfigs: []InboundConfig{{
		Tag: "before-fence", Port: 12345, Protocol: "vless", Settings: []byte(`{"clients":[]}`),
	}}}
	process := NewTestProcess(cfg, configPath)
	t.Cleanup(func() { _ = process.Stop() })
	if err := process.StartFenced(func(launch func() error) error {
		cfg.InboundConfigs[0].Tag = "rewritten-inside-fence"
		return launch()
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("rewritten-inside-fence")) {
		t.Fatal("the launched config was serialized before the authorization fence")
	}
}
