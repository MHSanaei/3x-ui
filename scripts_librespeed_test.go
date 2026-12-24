package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLibreSpeedInstallUsesSystemInstallBinary(t *testing.T) {
	bash := requireBash(t)
	dir := realTempDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "bin", "librespeed-cli")
	release := `{"tag_name":"v1.0.15","assets":[{"name":"librespeed-cli_1.0.15_linux_amd64.tar.gz","browser_download_url":"https://example.test/cli.tar.gz","digest":"sha256:aaaa"}]}`
	driver := `red= green= yellow= blue= plain=
ls_bin="$TEST_ROOT/bin/librespeed-cli"
install() { echo "PANEL_REINSTALL_TRIGGERED"; }
id() { echo 0; }
curl() {
    [[ "$*" == *releases/latest* && "$*" != *-o* ]] && printf '%s' "$RELEASE_JSON"
}
jq() {
    case "$*" in
        *tag_name*) echo v1.0.15 ;;
        *browser_download_url*) [[ "$*" == *test* ]] || echo https://example.test/cli.tar.gz ;;
        *digest*) echo sha256:aaaa ;;
    esac
}
sha256sum() { echo "aaaa  $1"; }
tar() {
    local out= src=
    while [ "$#" -gt 0 ]; do
        case "$1" in
            -C) out="$2"; shift 2 ;;
            -xzf) shift ;;
            librespeed-cli) src="$1"; shift ;;
            *) shift ;;
        esac
    done
    echo cli > "$out/$src"
}
runuser() { :; }
` + strings.Replace(strings.TrimRight(scriptFunction(t, "x-ui.sh", "run_librespeed"), "\n"), `local ls_bin="/usr/local/bin/librespeed-cli"`, `local ls_bin="$TEST_ROOT/bin/librespeed-cli"`, 1) + `
printf "2\n" | run_librespeed
`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "-c", driver)
	cmd.Env = append(filterEnv(os.Environ(), "TEST_", "RELEASE_"), "TEST_ROOT="+dir, "RELEASE_JSON="+release)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("unexpected error: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "PANEL_REINSTALL_TRIGGERED") {
		t.Fatalf("run_librespeed invoked the panel install() function:\n%s", out)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("expected LibreSpeed binary to be installed at %s: %v\n%s", dst, err, out)
	}
	if strings.TrimSpace(string(data)) != "cli" {
		t.Errorf("unexpected installed binary content %q", data)
	}
}
