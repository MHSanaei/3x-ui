package service

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestBroadTargetedCutoffRequiresXrayVersion261222(t *testing.T) {
	cases := []struct {
		version string
		want    bool
	}{
		{"26.12.22", true},
		{"26.12.23", true},
		{"26.13.0", true},
		{"v26.12.22", true},
		{"27.0.0", true},
		{"26.12.21", false},
		{"26.11.9", false},
		{"25.99.99", false},
		{"Unknown", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := xrayVersionSupportsBroadTargetedCutoff(tc.version); got != tc.want {
			t.Fatalf("version %q capability = %v, want %v", tc.version, got, tc.want)
		}
	}
}

func TestBroadTargetedCutoffCoversAllMultiUserXrayInbounds(t *testing.T) {
	cfg := &xray.Config{InboundConfigs: []xray.InboundConfig{
		{Tag: "vmess", Protocol: "vmess"},
		{Tag: "vless", Protocol: "vless"},
		{Tag: "trojan", Protocol: "trojan"},
		{Tag: "ss", Protocol: "shadowsocks", Settings: json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp","clients":[{"method":"aes-256-gcm","password":"pw","email":"u@test"}]}`)},
		{Tag: "wg", Protocol: "wireguard"},
		{Tag: "hy", Protocol: "hysteria"},
		{Tag: "masque", Protocol: "masque"},
		{Tag: "http", Protocol: "http"},
		{Tag: "mixed", Protocol: "mixed"},
		{Tag: "tunnel", Protocol: "tunnel"},
		{Tag: "tun", Protocol: "tun"},
		{Tag: "openvpn", Protocol: "openvpn"},
		{Tag: "mtproto", Protocol: "mtproto"},
		{Tag: "tuic", Protocol: "tuic"},
		{Tag: "amneziawg", Protocol: "amneziawg"},
	}}
	for _, tag := range []string{"vmess", "vless", "trojan", "ss", "wg", "hy", "masque"} {
		if !runningInboundSupportsTargetedCutoffForCore(cfg, tag, true) {
			t.Fatalf("multi-user inbound %q is not eligible for broad targeted cutoff", tag)
		}
	}
	for _, tag := range []string{"http", "mixed", "tunnel", "tun", "openvpn", "mtproto", "tuic", "amneziawg"} {
		if runningInboundSupportsTargetedCutoffForCore(cfg, tag, true) {
			t.Fatalf("non-Xray-user inbound %q must not use broad Xray cutoff eligibility", tag)
		}
	}
	if !runningInboundSupportsTargetedCutoffForCore(cfg, "ss", false) {
		t.Fatal("plain Shadowsocks must remain eligible on legacy cores")
	}
	if runningInboundSupportsTargetedCutoffForCore(cfg, "vless", false) {
		t.Fatal("legacy core must not claim VLESS targeted cutoff")
	}
}

func startBroadCutoffTestProcess(t *testing.T) *xray.Process {
	t.Helper()
	testBin, err := testxray.FakeCoreBinary()
	if err != nil {
		t.Fatalf("build fake core: %v", err)
	}
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	data, err := os.ReadFile(testBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xray.GetBinaryPath(), data, 0o755); err != nil {
		t.Fatal(err)
	}
	process := xray.NewProcess(&xray.Config{})
	if err := process.Start(); err != nil {
		t.Fatalf("start fake core: %v", err)
	}
	t.Cleanup(func() { _ = process.Stop() })
	return process
}

func TestBroadTargetedCutoffRequiresRecordedPatchedDigest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake cores are shell scripts")
	}
	const (
		patchedHex = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		otherHex   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	process := startBroadCutoffTestProcess(t)
	prevVersion := processXrayVersion
	processXrayVersion = func(*xray.Process) string { return "26.12.22" }
	t.Cleanup(func() { processXrayVersion = prevVersion })
	prevIdentity := processExecutableIdentity
	t.Cleanup(func() { processExecutableIdentity = prevIdentity })
	prevDigest := readRecordedCutoffDigest
	t.Cleanup(func() { readRecordedCutoffDigest = prevDigest })

	t.Run("no recorded digest", func(t *testing.T) {
		readRecordedCutoffDigest = func() string { return "" }
		processExecutableIdentity = func(*xray.Process) string { return "sha256:" + patchedHex }
		if processHasBroadTargetedCutoff(process) {
			t.Fatal("26.12.22 process without a recorded patched digest got broad cutoff")
		}
	})
	t.Run("mismatched recorded digest", func(t *testing.T) {
		readRecordedCutoffDigest = func() string { return otherHex }
		processExecutableIdentity = func(*xray.Process) string { return "sha256:" + patchedHex }
		if processHasBroadTargetedCutoff(process) {
			t.Fatal("26.12.22 process with a different executable digest got broad cutoff")
		}
	})
	t.Run("empty executable identity", func(t *testing.T) {
		readRecordedCutoffDigest = func() string { return patchedHex }
		processExecutableIdentity = func(*xray.Process) string { return "" }
		if processHasBroadTargetedCutoff(process) {
			t.Fatal("26.12.22 process without executable identity got broad cutoff")
		}
	})
	t.Run("matching recorded digest", func(t *testing.T) {
		readRecordedCutoffDigest = func() string { return "  " + patchedHex + "\n" }
		processExecutableIdentity = func(*xray.Process) string { return "sha256:" + patchedHex }
		if !processHasBroadTargetedCutoff(process) {
			t.Fatal("26.12.22 process matching the recorded patched digest did not get broad cutoff")
		}
		if !processSupportsTargetedCutoff(process) {
			t.Fatal("process matching the recorded patched digest did not support targeted cutoff")
		}
	})
	t.Run("verified official digest still allowed", func(t *testing.T) {
		readRecordedCutoffDigest = func() string { return "" }
		identity := "sha256:" + patchedHex
		processExecutableIdentity = func(*xray.Process) string { return identity }
		_, existed := verifiedTargetedCutoffDigests[identity]
		verifiedTargetedCutoffDigests[identity] = struct{}{}
		t.Cleanup(func() {
			if !existed {
				delete(verifiedTargetedCutoffDigests, identity)
			}
		})
		if processHasBroadTargetedCutoff(process) {
			t.Fatal("verified official digest must not imply broad cutoff without the recorded patched digest")
		}
		if !processSupportsTargetedCutoff(process) {
			t.Fatal("verified official digest lost targeted cutoff fallback")
		}
	})
}

func TestRecordInstalledCutoffDigest(t *testing.T) {
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	target := filepath.Join(t.TempDir(), "xray")
	patched := []byte("patched xray binary")
	if err := os.WriteFile(target, patched, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := recordInstalledCutoffDigest(true, target); err != nil {
		t.Fatalf("recordInstalledCutoffDigest(true): %v", err)
	}
	sum := sha256.Sum256(patched)
	want := hex.EncodeToString(sum[:])
	if got := readInstalledCutoffDigest(); got != want {
		t.Fatalf("readInstalledCutoffDigest = %q, want %q", got, want)
	}
	if err := os.WriteFile(installedCutoffDigestPath(), []byte("  "+want+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readInstalledCutoffDigest(); got != want {
		t.Fatalf("readInstalledCutoffDigest with whitespace = %q, want %q", got, want)
	}
	if err := recordInstalledCutoffDigest(false, target); err != nil {
		t.Fatalf("recordInstalledCutoffDigest(false): %v", err)
	}
	if got := readInstalledCutoffDigest(); got != "" {
		t.Fatalf("readInstalledCutoffDigest after unpatched install = %q, want empty", got)
	}
	if _, err := os.Stat(installedCutoffDigestPath()); !os.IsNotExist(err) {
		t.Fatalf("digest file still exists after unpatched install: %v", err)
	}
	if err := recordInstalledCutoffDigest(false, target); err != nil {
		t.Fatalf("recordInstalledCutoffDigest(false) without file: %v", err)
	}
}
