package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestVerifyReleaseChecksumPolicy(t *testing.T) {
	bash := requireBash(t)
	fn := scriptFunction(t, "install.sh", "verify_release_checksum")

	cases := []struct {
		name      string
		tag       string
		httpCode  string
		allowEnv  string
		mismatch  bool
		wantFail  bool
		wantMsg   string
		keepAsset bool
	}{
		{
			name: "v3.8.0 valid checksum passes", tag: "v3.8.0", httpCode: "200",
			wantMsg: "Checksum verified:", keepAsset: true,
		},
		{
			name: "v3.7.0 HTTP 404 warns and continues", tag: "v3.7.0", httpCode: "404",
			wantMsg: "pre-v3.8.0", keepAsset: true,
		},
		{
			name: "v3.4.0 HTTP 404 warns and continues", tag: "v3.4.0", httpCode: "404",
			wantMsg: "pre-v3.8.0", keepAsset: true,
		},
		{
			name: "v2.8.11 HTTP 404 warns and continues", tag: "v2.8.11", httpCode: "404",
			wantMsg: "pre-v3.8.0", keepAsset: true,
		},
		{
			name: "v3.8.0 HTTP 404 fails closed", tag: "v3.8.0", httpCode: "404",
			wantFail: true, wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true",
		},
		{
			name: "latest HTTP 404 fails closed", tag: "latest", httpCode: "404",
			wantFail: true, wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true",
		},
		{
			name: "dev-latest HTTP 404 fails closed", tag: "dev-latest", httpCode: "404",
			wantFail: true, wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true",
		},
		{
			name: "v3.8.0 HTTP 404 with opt-in warns and continues", tag: "v3.8.0", httpCode: "404",
			allowEnv: "true", wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true", keepAsset: true,
		},
		{
			name: "v3.7.0 HTTP 500 fails closed", tag: "v3.7.0", httpCode: "500",
			wantFail: true, wantMsg: "HTTP 500",
		},
		{
			name: "v3.7.0 HTTP 500 with opt-in warns and continues", tag: "v3.7.0", httpCode: "500",
			allowEnv: "true", wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true", keepAsset: true,
		},
		{
			name: "checksum mismatch always fails even with opt-in", tag: "v3.7.0", httpCode: "200",
			allowEnv: "true", mismatch: true, wantFail: true, wantMsg: "Checksum mismatch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			asset := filepath.Join(dir, "x-ui-linux-amd64.tar.gz")
			if err := os.WriteFile(asset, []byte("archive-bytes"), 0o600); err != nil {
				t.Fatal(err)
			}
			driver := `set -u
red= green= yellow= plain=
curl() {
    local out=""
    while [[ $# -gt 0 ]]; do
        if [[ "$1" == "-o" ]]; then out="$2"; shift 2; continue; fi
        shift
    done
    if [[ "$TEST_CODE" == "200" ]]; then
        if [[ "$TEST_MISMATCH" == "1" ]]; then
            printf '%s  x-ui-linux-amd64.tar.gz\n' '0000000000000000000000000000000000000000000000000000000000000000' > "$out"
        else
            sha256sum "$TEST_ASSET" > "$out"
        fi
    fi
    printf '%s' "$TEST_CODE"
}
` + fn + `
verify_release_checksum "https://example.invalid/x-ui-linux-amd64.tar.gz" "$TEST_ASSET" "$TEST_TAG"
`
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bash, "-c", driver)
			cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"),
				"TEST_ASSET="+asset, "TEST_TAG="+tc.tag, "TEST_CODE="+tc.httpCode,
			)
			if tc.mismatch {
				cmd.Env = append(cmd.Env, "TEST_MISMATCH=1")
			} else {
				cmd.Env = append(cmd.Env, "TEST_MISMATCH=0")
			}
			if tc.allowEnv != "" {
				cmd.Env = append(cmd.Env, "XUI_ALLOW_UNVERIFIED_UPDATE="+tc.allowEnv)
			}
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.wantFail {
				t.Fatalf("exit err = %v, wantFail %t\n%s", err, tc.wantFail, out)
			}
			if !strings.Contains(string(out), tc.wantMsg) {
				t.Errorf("output missing %q:\n%s", tc.wantMsg, out)
			}
			_, statErr := os.Stat(asset)
			if (statErr == nil) != tc.keepAsset {
				t.Errorf("asset present = %t, want %t (stat %v)", statErr == nil, tc.keepAsset, statErr)
			}
		})
	}
}

func TestUpdateStagesArchiveAndEnforcesChecksumPolicy(t *testing.T) {
	bash := requireBash(t)
	updateBody := scriptFunction(t, "update.sh", "_fail") +
		scriptFunction(t, "update.sh", "_install_xui_service_unit") +
		strings.NewReplacer(
			"/etc/init.d/x-ui", "$TEST_ROOT/init.d/x-ui",
			"/usr/bin/x-ui", "$TEST_ROOT/bin/x-ui",
			"/var/log/x-ui", "$TEST_ROOT/log",
		).Replace(scriptFunction(t, "update.sh", "update_x-ui"))

	cases := []struct {
		name        string
		tag         string
		mode        string
		wantFail    bool
		wantMsg     string
		wantOldBin  bool
		wantStopped bool
	}{
		{
			name: "corrupt archive leaves live installation untouched",
			tag:  "v3.8.0", mode: "corrupt",
			wantFail: true, wantMsg: "Failed to extract", wantOldBin: true,
		},
		{
			name: "archive missing binary leaves live installation untouched",
			tag:  "v3.8.0", mode: "missing_bin",
			wantFail: true, wantMsg: "missing the x-ui binary", wantOldBin: true,
		},
		{
			name: "v3.8.0 HTTP 404 checksum fails closed",
			tag:  "v3.8.0", mode: "sha_404",
			wantFail: true, wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true", wantOldBin: true,
		},
		{
			name: "latest HTTP 404 checksum fails closed",
			tag:  "", mode: "sha_404",
			wantFail: true, wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true", wantOldBin: true,
		},
		{
			name: "v3.7.0 HTTP 404 checksum warns and updates",
			tag:  "v3.7.0", mode: "sha_404",
			wantMsg: "pre-v3.8.0", wantStopped: true,
		},
		{
			name: "staged update replaces a running external executable",
			tag:  "v3.8.0", mode: "running_sidecar",
			wantMsg: "Checksum verified:", wantStopped: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == "running_sidecar" && runtime.GOOS != "linux" {
				t.Skip("requires Linux executable inode locking")
			}
			dir := t.TempDir()
			for _, sub := range []string{"x-ui", "systemd", "init.d", "release/x-ui", "empty/x-ui", "bin"} {
				if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			const oldBin = "#!/bin/bash\nprintf 'old-version\\n'\n"
			const newBin = "#!/bin/bash\n[[ $1 == migrate ]] && exit 0\nprintf 'new-version\\n'\n"
			for name, content := range map[string]string{
				"systemd/x-ui.service":      "old unit\n",
				"x-ui/x-ui":                 oldBin,
				"release/x-ui/x-ui":         newBin,
				"release/x-ui/x-ui.sh":      "#!/bin/bash\n",
				"release/x-ui/x-ui.service": "new unit\n",
				"empty/x-ui/README.md":      "no binary\n",
				"events":                    "",
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if tc.mode == "running_sidecar" {
				// Use a real ELF to exercise ETXTBSY independently of any specific sidecar.
				binary, err := os.ReadFile(bash)
				if err != nil || !bytes.HasPrefix(binary, []byte("\x7fELF")) {
					t.Fatalf("expected a native Bash executable: %v", err)
				}
				for _, sub := range []string{"x-ui/bin", "release/x-ui/bin"} {
					if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				for name, content := range map[string][]byte{
					"x-ui/bin/external-helper":         binary,
					"release/x-ui/bin/external-helper": []byte("#!/bin/bash\nprintf 'new-helper\\n'\n"),
					"x-ui/bin/custom.dat":              []byte("custom-geodata"),
				} {
					if err := os.WriteFile(filepath.Join(dir, name), content, 0o700); err != nil {
						t.Fatal(err)
					}
				}
			}

			driver := `red= green= yellow= blue= plain=
xui_folder="$TEST_ROOT/x-ui"
xui_service="$TEST_ROOT/systemd"
release=ubuntu
curl_bin=fake_curl
load_xui_env() { :; }
setup_fail2ban() { :; }
config_after_update() { :; }
_xui_service_write_paths_dropin() { :; }
_xui_warn_unsupported_hardening() { :; }
chown() { :; }
pkill() { :; }
systemctl() { printf 'systemctl %s\n' "$*" >> "$TEST_ROOT/events"; }
fake_curl() {
    case "$*" in
        *releases/latest*)
            printf '{"tag_name": "v3.8.0"}\n' ;;
        *.sha256)
            if [[ "$TEST_MODE" == sha_404 ]]; then
                printf 404
                return 0
            fi
            local out=""
            while [[ $# -gt 0 ]]; do
                if [[ "$1" == "-o" ]]; then out="$2"; shift 2; continue; fi
                shift
            done
            sha256sum "${out%.sha256}" > "$out"
            printf 200 ;;
        *)
            case "$TEST_MODE" in
                corrupt) printf 'not-a-valid-gzip-archive' > "$2" ;;
                missing_bin) tar -czf "$2" -C "$TEST_ROOT/empty" x-ui ;;
                *) tar -czf "$2" -C "$TEST_ROOT/release" x-ui ;;
            esac ;;
    esac
}
` + updateBody + `
if [[ "$TEST_MODE" == running_sidecar ]]; then
    sidecar="$TEST_ROOT/x-ui/bin/external-helper"
    ready="$TEST_ROOT/sidecar-ready"
    fifo="$TEST_ROOT/sidecar.fifo"
    mkfifo "$fifo" || exit 1
    exec 8<>"$fifo"
    "$sidecar" --noprofile --norc -c '
        printf "ready\n" > "$1"
        read -r -t 15 message <&8 && [[ "$message" == "still running" ]]
    ' external-helper "$ready" &
    sidecar_pid=$!
    trap 'kill "$sidecar_pid" 2>/dev/null || true; wait "$sidecar_pid" 2>/dev/null || true' EXIT
    for ((i=0; i<100; i++)); do
        [[ -s "$ready" ]] && break
        kill -0 "$sidecar_pid" || exit 1
        sleep 0.05
    done
    [[ -s "$ready" && "$(readlink "/proc/$sidecar_pid/exe")" == "$sidecar" ]] || exit 1
fi
update_x-ui || exit $?
if [[ "$TEST_MODE" == running_sidecar ]]; then
    kill -0 "$sidecar_pid" || exit 1
    printf 'still running\n' >&8
    wait "$sidecar_pid" || exit 1
    trap - EXIT
    [[ "$("$sidecar")" == new-helper ]] || exit 1
fi
`

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bash, "-c", driver)
			cmd.Dir = dir
			cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"),
				"TEST_ROOT="+dir, "TEST_MODE="+tc.mode, "XUI_UPDATE_TAG="+tc.tag,
			)
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.wantFail {
				t.Fatalf("exit err = %v, wantFail %t\n%s", err, tc.wantFail, out)
			}
			if !strings.Contains(string(out), tc.wantMsg) {
				t.Errorf("output missing %q:\n%s", tc.wantMsg, out)
			}
			gotBin := readScriptState(t, dir, "x-ui/x-ui")
			wantBin := newBin
			if tc.wantOldBin {
				wantBin = oldBin
			}
			if gotBin != wantBin {
				t.Errorf("x-ui/x-ui content = %q, want %q", gotBin, wantBin)
			}
			events := readScriptState(t, dir, "events")
			if stopped := strings.Contains(events, "systemctl stop x-ui"); stopped != tc.wantStopped {
				t.Errorf("panel stopped = %t, want %t; events=%q", stopped, tc.wantStopped, events)
			}
			if tc.mode == "running_sidecar" {
				if got := readScriptState(t, dir, "x-ui/bin/custom.dat"); got != "custom-geodata" {
					t.Errorf("custom geodata was lost: %q", got)
				}
				if !strings.Contains(events, "systemctl start x-ui\n") {
					t.Errorf("panel was not started after update: %q", events)
				}
			}
		})
	}
}

func TestInstallStagesArchiveBeforeRemovingExisting(t *testing.T) {
	bash := requireBash(t)
	installBody := scriptFunction(t, "install.sh", "verify_release_checksum") +
		strings.ReplaceAll(scriptFunction(t, "install.sh", "install_x-ui"), "/usr/bin/x-ui-temp.$$", "$TEST_ROOT/x-ui-temp.$$")

	for _, tc := range []struct {
		name    string
		mode    string
		wantMsg string
	}{
		{name: "corrupt archive leaves existing install untouched", mode: "corrupt", wantMsg: "Failed to extract"},
		{name: "archive missing binary leaves existing install untouched", mode: "missing_bin", wantMsg: "missing the x-ui binary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, sub := range []string{"x-ui/bin", "empty/x-ui"} {
				if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for name, content := range map[string]string{
				"x-ui/x-ui":            "existing-binary",
				"x-ui/bin/custom.dat":  "custom-geodata",
				"empty/x-ui/README.md": "no binary",
				"events":               "",
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			driver := `red= green= yellow= blue= plain=
xui_folder="$TEST_ROOT/x-ui"
release=ubuntu
load_xui_env() { :; }
require_repo_files() { :; }
arch() { printf 'amd64\n'; }
systemctl() { printf 'systemctl %s\n' "$*" >> "$TEST_ROOT/events"; }
curl() {
    local out=""
    local args="$*"
    while [[ $# -gt 0 ]]; do
        case "$1" in
            -o) out="$2"; shift 2 ;;
            -fLRo) out="$2"; shift 2 ;;
            *) shift ;;
        esac
    done
    case "$args" in
        *.sha256*)
            sha256sum "${out%.sha256}" > "$out"
            printf 200 ;;
        *x-ui.sh*)
            printf '#!/bin/bash\n' > "$out" ;;
        *)
            if [[ "$TEST_MODE" == corrupt ]]; then
                printf 'not-a-valid-gzip-archive' > "$out"
            else
                tar -czf "$out" -C "$TEST_ROOT/empty" x-ui
            fi ;;
    esac
}
` + installBody + "install_x-ui v3.8.0\n"

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bash, "-c", driver)
			cmd.Dir = dir
			cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"), "TEST_ROOT="+dir, "TEST_MODE="+tc.mode)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.wantMsg) {
				t.Fatalf("expected failure with %q, got err=%v\n%s", tc.wantMsg, err, out)
			}
			if got := readScriptState(t, dir, "x-ui/x-ui"); got != "existing-binary" {
				t.Errorf("existing binary modified: %q", got)
			}
			if got := readScriptState(t, dir, "x-ui/bin/custom.dat"); got != "custom-geodata" {
				t.Errorf("existing bin/custom.dat modified: %q", got)
			}
			if events := readScriptState(t, dir, "events"); events != "" {
				t.Errorf("systemctl should not run before archive staging succeeds, got %q", events)
			}
		})
	}
}

func TestLegacyVersionRejectsShellInjection(t *testing.T) {
	bash := requireBash(t)
	dir := t.TempDir()
	driver := `red= plain=
curl() { printf ':\n'; }
` + scriptFunction(t, "x-ui.sh", "legacy_version") + "legacy_version\n"

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "-c", driver)
	cmd.Stdin = strings.NewReader("2.4.0; touch \"$TEST_ROOT/pwned\"\n")
	cmd.Env = append(filterEnv(os.Environ(), "TEST_"), "TEST_ROOT="+dir)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "Invalid panel version format") {
		t.Fatalf("expected validation error, got err=%v\n%s", err, out)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "pwned")); !os.IsNotExist(statErr) {
		t.Fatalf("shell injection executed inside legacy_version (stat=%v)", statErr)
	}
}

func TestCertMenuRevokeRejectsPartialAndRegexDomain(t *testing.T) {
	bash := requireBash(t)
	fn := strings.ReplaceAll(scriptFunction(t, "x-ui.sh", "ssl_cert_issue_main"), "/root/cert", "$TEST_ROOT/cert")

	for _, tc := range []struct {
		name   string
		domain string
	}{
		{name: "partial word", domain: "com"},
		{name: "regex wildcard", domain: ".*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			certFile := filepath.Join(dir, "cert", "example.com", "fullchain.pem")
			if err := os.MkdirAll(filepath.Dir(certFile), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(certFile, []byte("cert-data"), 0o600); err != nil {
				t.Fatal(err)
			}
			driver := `red= green= yellow= plain=
xui_folder="$TEST_ROOT"
show_menu() { return 0; }
LOGI() { printf '%s\n' "$*"; }
LOGE() { printf '%s\n' "$*"; }
` + fn + "ssl_cert_issue_main\n"

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bash, "-c", driver)
			cmd.Stdin = strings.NewReader("2\n" + tc.domain + "\n0\n")
			cmd.Env = append(filterEnv(os.Environ(), "TEST_"), "TEST_ROOT="+dir, "HOME="+dir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("unexpected error: %v\n%s", err, out)
			}
			if !strings.Contains(string(out), "Invalid domain entered.") {
				t.Errorf("expected invalid-domain rejection for %q:\n%s", tc.domain, out)
			}
			if got := readScriptState(t, dir, filepath.Join("cert", "example.com", "fullchain.pem")); got != "cert-data" {
				t.Errorf("certificate file damaged or removed: %q", got)
			}
		})
	}
}

func filterEnv(env []string, prefixes ...string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		skip := false
		for _, p := range prefixes {
			if strings.HasPrefix(entry, p) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, entry)
		}
	}
	return out
}
