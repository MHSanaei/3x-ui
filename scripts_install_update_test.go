package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestVerifyReleaseChecksumPolicy(t *testing.T) {
	bash := requireBash(t)

	cases := []struct {
		name      string
		tag       string
		httpCode  string
		curlRC    string
		allowEnv  string
		mismatch  bool
		malformed bool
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
		{
			name: "incomplete 404 cannot use the legacy exception", tag: "v3.7.0", httpCode: "404", curlRC: "28",
			wantFail: true, wantMsg: "curl exit 28",
		},
		{
			name: "incomplete 200 cannot establish verification", tag: "v3.8.0", httpCode: "200", curlRC: "56",
			wantFail: true, wantMsg: "curl exit 56",
		},
		{
			name: "malformed checksum always fails even with opt-in", tag: "v3.8.0", httpCode: "200",
			allowEnv: "true", malformed: true, wantFail: true, wantMsg: "Checksum mismatch",
		},
		{
			name: "interrupted response containing mismatched checksum still fails", tag: "v3.8.0", httpCode: "200",
			allowEnv: "true", mismatch: true, curlRC: "56", wantFail: true, wantMsg: "Checksum mismatch",
		},
		{
			name: "interrupted transfer with opt-in warns", tag: "v3.8.0", httpCode: "200",
			allowEnv: "true", curlRC: "56", wantMsg: "curl exit 56", keepAsset: true,
		},
		{
			name: "overflowing legacy version fails closed", tag: "v18446744073709551616.0.0", httpCode: "404",
			wantFail: true, wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true",
		},
	}

	for _, script := range []string{"install.sh", "update.sh"} {
		t.Run(script, func(t *testing.T) {
			fn := scriptFunction(t, script, "is_legacy_checksum_tag") + scriptFunction(t, script, "verify_release_checksum")
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					dir := t.TempDir()
					asset := filepath.Join(dir, "x-ui-linux-amd64.tar.gz")
					if err := os.WriteFile(asset, []byte("archive-bytes"), 0o600); err != nil {
						t.Fatal(err)
					}
					driver := `set -u
red= green= yellow= plain=
curl_cmd=(curl)
curl() {
    local out=""
    while [[ $# -gt 0 ]]; do
        if [[ "$1" == "-o" ]]; then out="$2"; shift 2; continue; fi
        shift
    done
    if [[ "$TEST_CODE" == "200" ]]; then
        if [[ "$TEST_MALFORMED" == "1" ]]; then
            printf 'invalid SHA-256\n' > "$out"
        elif [[ "$TEST_MISMATCH" == "1" ]]; then
            printf '%s  x-ui-linux-amd64.tar.gz\n' '0000000000000000000000000000000000000000000000000000000000000000' > "$out"
        else
            sha256sum "$TEST_ASSET" > "$out"
        fi
    fi
    printf '%s' "$TEST_CODE"
    return "${TEST_CURL_RC:-0}"
}
` + fn + `
verify_release_checksum "https://example.invalid/x-ui-linux-amd64.tar.gz" "$TEST_ASSET" "$TEST_TAG"
`
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, bash, "-c", driver)
					cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"),
						"TEST_ASSET="+asset, "TEST_TAG="+tc.tag, "TEST_CODE="+tc.httpCode, "TEST_CURL_RC="+tc.curlRC,
					)
					if tc.mismatch {
						cmd.Env = append(cmd.Env, "TEST_MISMATCH=1")
					} else {
						cmd.Env = append(cmd.Env, "TEST_MISMATCH=0")
					}
					if tc.malformed {
						cmd.Env = append(cmd.Env, "TEST_MALFORMED=1")
					} else {
						cmd.Env = append(cmd.Env, "TEST_MALFORMED=0")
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
		})
	}
}

const (
	x86_64V1CPUInfo = "processor\t: 0\nflags\t\t: fpu vme de pse tsc msr sse sse2\n"
	x86_64V3CPUInfo = "processor\t: 0\nflags\t\t: fpu vme de pse tsc msr sse sse2 pni ssse3 cx16 sse4_1 sse4_2 popcnt lahf_lm avx avx2 bmi1 bmi2 f16c fma movbe xsave lzcnt\n"
)

func x86_64V3Function(t *testing.T, script string) string {
	t.Helper()
	return strings.NewReplacer("/proc/cpuinfo", "$TEST_ROOT/cpuinfo").
		Replace(scriptFunction(t, script, "is_x86_64_v3"))
}

func xrayV3ScriptHelpers(t *testing.T, script string) string {
	t.Helper()
	return x86_64V3Function(t, script) +
		scriptFunction(t, script, "release_platforms") +
		scriptFunction(t, script, "download_release_archive")
}

func TestIsX86_64V3(t *testing.T) {
	bash := requireBash(t)
	const required = "pni ssse3 cx16 sse4_1 sse4_2 popcnt lahf_lm avx avx2 bmi1 bmi2 f16c fma movbe xsave"

	for _, script := range []string{"install.sh", "update.sh"} {
		t.Run(script, func(t *testing.T) {
			fn := x86_64V3Function(t, script)
			dir := realTempDir(t)
			missing := func(flag string) string {
				var kept []string
				for _, f := range strings.Fields(required) {
					if f != flag {
						kept = append(kept, f)
					}
				}
				return strings.Join(kept, " ") + " lzcnt"
			}
			for _, tc := range []struct {
				name  string
				arch  string
				flags string
				want  string
			}{
				{name: "lzcnt satisfies the abm-or-lzcnt requirement", arch: "amd64", flags: required + " lzcnt", want: "yes"},
				{name: "abm satisfies the abm-or-lzcnt requirement", arch: "amd64", flags: required + " abm", want: "yes"},
				{name: "missing avx2 is not v3", arch: "amd64", flags: missing("avx2"), want: "no"},
				{name: "missing sse3 is not v3", arch: "amd64", flags: missing("pni"), want: "no"},
				{name: "missing ssse3 is not v3", arch: "amd64", flags: missing("ssse3"), want: "no"},
				{name: "missing sse4.1 is not v3", arch: "amd64", flags: missing("sse4_1"), want: "no"},
				{name: "missing lahf/sahf is not v3", arch: "amd64", flags: missing("lahf_lm"), want: "no"},
				{name: "missing both abm and lzcnt is not v3", arch: "amd64", flags: required, want: "no"},
				{name: "non-amd64 is not v3 even with the flags", arch: "arm64", flags: required + " lzcnt", want: "no"},
				{name: "cpuinfo without a flags line is not v3", arch: "amd64", flags: "", want: "no"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					cpuinfo := "processor\t: 0\n"
					if tc.flags != "" {
						cpuinfo += "flags\t\t: " + tc.flags + "\n"
					}
					if err := os.WriteFile(filepath.Join(dir, "cpuinfo"), []byte(cpuinfo), 0o600); err != nil {
						t.Fatal(err)
					}
					driver := `arch() { printf '%s\n' "$TEST_ARCH"; }
` + fn + `
if is_x86_64_v3; then printf 'yes'; else printf 'no'; fi
`
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, bash, "-c", driver)
					cmd.Env = append(filterEnv(os.Environ(), "TEST_"), "TEST_ROOT="+dir, "TEST_ARCH="+tc.arch)
					out, err := cmd.CombinedOutput()
					if err != nil || string(out) != tc.want {
						t.Fatalf("is_x86_64_v3 = %q (err=%v), want %q\n%s", out, err, tc.want, out)
					}
				})
			}
		})
	}
}

func TestReleasePlatformsHonorsAMD64V3Preference(t *testing.T) {
	bash := requireBash(t)
	for _, script := range []string{"install.sh", "update.sh"} {
		t.Run(script, func(t *testing.T) {
			dir := realTempDir(t)
			if err := os.WriteFile(filepath.Join(dir, "cpuinfo"), []byte(x86_64V3CPUInfo), 0o600); err != nil {
				t.Fatal(err)
			}
			driver := `arch() { printf 'amd64\n'; }
` + x86_64V3Function(t, script) + scriptFunction(t, script, "release_platforms") + `
release_platforms
`
			for _, tc := range []struct {
				name string
				env  string
				want string
			}{
				{name: "v3 CPU defaults to the v3 archive first", want: "amd64-v3\namd64\n"},
				{name: "XUI_AMD64_V3=1 keeps the v3 preference", env: "1", want: "amd64-v3\namd64\n"},
				{name: "XUI_AMD64_V3=0 opts out to the v1 archive", env: "0", want: "amd64\n"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, bash, "-c", driver)
					env := append(filterEnv(os.Environ(), "XUI_", "TEST_"), "TEST_ROOT="+dir)
					if tc.env != "" {
						env = append(env, "XUI_AMD64_V3="+tc.env)
					}
					cmd.Env = env
					out, err := cmd.CombinedOutput()
					if err != nil || string(out) != tc.want {
						t.Fatalf("release_platforms = %q (err=%v), want %q\n%s", out, err, tc.want, out)
					}
				})
			}
		})
	}
}

func TestUpdateStagesArchiveAndEnforcesChecksumPolicy(t *testing.T) {
	bash := requireBash(t)
	updateBody := scriptFunction(t, "update.sh", "_fail") +
		scriptFunction(t, "update.sh", "_install_xui_service_unit") +
		scriptFunction(t, "update.sh", "is_nonempty_regular_file") +
		scriptFunction(t, "update.sh", "is_legacy_checksum_tag") +
		scriptFunction(t, "update.sh", "verify_release_checksum") +
		scriptFunction(t, "update.sh", "_report_update_exit") +
		scriptFunction(t, "update.sh", "_write_update_status") +
		strings.NewReplacer(
			"/etc/init.d/x-ui", "$TEST_ROOT/init.d/x-ui",
			"/.dockerenv", "$TEST_ROOT/.dockerenv",
			"/run/.containerenv", "$TEST_ROOT/.containerenv",
		).Replace(scriptFunction(t, "update.sh", "require_service_unit")) +
		strings.NewReplacer(
			"/etc/init.d/x-ui", "$TEST_ROOT/init.d/x-ui",
			"/usr/bin/x-ui", "$TEST_ROOT/bin/x-ui",
			"/var/log/x-ui", "$TEST_ROOT/log",
		).Replace(scriptFunction(t, "update.sh", "update_x-ui")) +
		xrayV3ScriptHelpers(t, "update.sh")

	cases := []struct {
		name        string
		tag         string
		mode        string
		tarImpl     string
		cpuV3       bool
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
			wantFail: true, wantMsg: "nonempty regular x-ui", wantOldBin: true,
		},
		{
			name: "archive directory is not a panel binary", tag: "v3.8.0", mode: "directory_bin",
			wantFail: true, wantMsg: "nonempty regular x-ui", wantOldBin: true,
		},
		{
			name: "archive empty binary leaves live installation untouched", tag: "v3.8.0", mode: "empty_bin",
			wantFail: true, wantMsg: "nonempty regular x-ui", wantOldBin: true,
		},
		{
			name: "archive symlink is not a panel binary", tag: "v3.8.0", mode: "symlink_bin",
			wantFail: true, wantMsg: "nonempty regular x-ui", wantOldBin: true,
		},
		{
			name: "archive missing CLI leaves live installation untouched", tag: "v3.8.0", mode: "missing_menu",
			wantFail: true, wantMsg: "nonempty regular x-ui", wantOldBin: true,
		},
		{
			name: "archive empty CLI leaves live installation untouched", tag: "v3.8.0", mode: "empty_menu",
			wantFail: true, wantMsg: "nonempty regular x-ui", wantOldBin: true,
		},
		{
			name: "archive symlink is not a CLI script", tag: "v3.8.0", mode: "symlink_menu",
			wantFail: true, wantMsg: "nonempty regular x-ui", wantOldBin: true,
		},
		{
			name: "symlinked staging root is rejected", tag: "v3.8.0", mode: "symlink_root",
			wantFail: true, wantMsg: "real x-ui directory", wantOldBin: true,
		},
		{
			name: "stage producer failure prevents restart", tag: "v3.8.0", mode: "producer_failure",
			wantFail: true, wantMsg: "Failed to apply staged", wantStopped: true,
		},
		{
			name: "stage consumer failure prevents restart", tag: "v3.8.0", mode: "consumer_failure",
			wantFail: true, wantMsg: "Failed to apply staged", wantStopped: true,
		},
		{
			name: "interrupted archive download cleans stage", tag: "v3.8.0", mode: "interrupted",
			wantFail: true, wantMsg: "Downloading new x-ui", wantOldBin: true,
		},
		{
			name: "v3.8.0 HTTP 404 checksum fails closed",
			tag:  "v3.8.0", mode: "sha_404",
			wantFail: true, wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true", wantOldBin: true,
		},
		{
			name: "v3 CPU downloads the amd64-v3 asset",
			tag:  "v3.8.0", mode: "v3_supported", cpuV3: true,
			wantMsg: "Checksum verified:", wantStopped: true,
		},
		{
			name: "missing amd64-v3 asset falls back to amd64 v1",
			tag:  "v3.8.0", mode: "v3_fallback", cpuV3: true,
			wantMsg: "falling back to amd64 (v1)", wantStopped: true,
		},
		{
			name: "v3 checksum failure does not fall back to v1",
			tag:  "v3.8.0", mode: "v3_bad_checksum", cpuV3: true,
			wantFail: true, wantMsg: "Release checksum verification failed", wantOldBin: true,
		},
		{
			name: "latest HTTP 404 checksum fails closed",
			tag:  "", mode: "sha_404",
			wantFail: true, wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true", wantOldBin: true,
		},
		{
			name: "latest tag is read from a compact API response (#7755)",
			tag:  "", mode: "compact_tag",
			wantMsg: "Got x-ui latest version: v3.8.0,", wantStopped: true,
		},
		{
			name: "latest tag is read from a pretty API response",
			tag:  "", mode: "pretty_tag",
			wantMsg: "Got x-ui latest version: v3.8.0,", wantStopped: true,
		},
		{
			name: "latest tag that is not a version fails before download",
			tag:  "", mode: "bad_tag",
			wantFail: true, wantMsg: "unexpected x-ui version: ../v3.8.0", wantOldBin: true,
		},
		{
			name: "v3.7.0 HTTP 404 checksum warns and updates",
			tag:  "v3.7.0", mode: "sha_404",
			wantMsg: "pre-v3.8.0", wantStopped: true,
		},
		{
			name: "rolling release with valid checksum updates",
			tag:  "dev-latest", mode: "rolling",
			wantMsg: "Checksum verified:", wantStopped: true,
		},
		{
			name: "staged update replaces a running external executable",
			tag:  "v3.8.0", mode: "running_sidecar",
			wantMsg: "Checksum verified:", wantStopped: true,
		},
		{
			name: "staged update replaces colliding symlink without touching its target",
			tag:  "v3.8.0", mode: "symlink_collision",
			wantMsg: "Checksum verified:", wantStopped: true,
		},
		{
			name: "BusyBox tar replaces a running external executable",
			tag:  "v3.8.0", mode: "running_sidecar", tarImpl: "busybox",
			wantMsg: "Checksum verified:", wantStopped: true,
		},
		{
			name: "BusyBox tar replaces colliding symlink without touching its target",
			tag:  "v3.8.0", mode: "symlink_collision", tarImpl: "busybox",
			wantMsg: "Checksum verified:", wantStopped: true,
		},
		{
			name: "unit removed during staging refuses before stop, sidecar kill, or live replacement",
			tag:  "v3.8.0", mode: "unit_removed_during_staging",
			wantFail: true, wantMsg: "ERROR: x-ui service unit not installed.", wantOldBin: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.tarImpl == "busybox" {
				if _, err := exec.LookPath("busybox"); err != nil {
					t.Skip("BusyBox is required for this tar implementation")
				}
			}
			if tc.mode == "running_sidecar" && runtime.GOOS != "linux" {
				t.Skip("requires Linux executable inode locking")
			}
			dir := t.TempDir()
			for _, sub := range []string{"x-ui/bin", "systemd", "init.d", "release/x-ui/bin", "empty/x-ui", "bin"} {
				if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cpuinfo := x86_64V1CPUInfo
			if tc.cpuV3 {
				cpuinfo = x86_64V3CPUInfo
			}
			if err := os.WriteFile(filepath.Join(dir, "cpuinfo"), []byte(cpuinfo), 0o600); err != nil {
				t.Fatal(err)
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
				"x-ui/bin/custom.dat":       "custom-geodata",
				"events":                    "",
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.mode {
			case "directory_bin", "empty_bin", "symlink_bin":
				path := filepath.Join(dir, "release/x-ui/x-ui")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				var err error
				switch tc.mode {
				case "directory_bin":
					err = os.Mkdir(path, 0o700)
				case "empty_bin":
					err = os.WriteFile(path, nil, 0o700)
				case "symlink_bin":
					err = os.Symlink("x-ui.sh", path)
				}
				if err != nil {
					t.Fatal(err)
				}
			case "missing_menu", "empty_menu", "symlink_menu":
				path := filepath.Join(dir, "release/x-ui/x-ui.sh")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				switch tc.mode {
				case "empty_menu":
					if err := os.WriteFile(path, nil, 0o700); err != nil {
						t.Fatal(err)
					}
				case "symlink_menu":
					if err := os.Symlink("x-ui", path); err != nil {
						t.Fatal(err)
					}
				}
			case "symlink_root":
				if err := os.Rename(filepath.Join(dir, "release/x-ui"), filepath.Join(dir, "real-tree")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(dir, "real-tree"), filepath.Join(dir, "release/x-ui")); err != nil {
					t.Fatal(err)
				}
			case "symlink_collision":
				if err := os.WriteFile(filepath.Join(dir, "sentinel.dat"), []byte("sentinel-original"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(dir, "sentinel.dat"), filepath.Join(dir, "x-ui/bin/geoip.dat")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "release/x-ui/bin/geoip.dat"), []byte("release-geoip"), 0o640); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(filepath.Join(dir, "release/x-ui/bin/geoip.dat"), filepath.Join(dir, "release/x-ui/bin/geoip-copy.dat")); err != nil {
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
curl_cmd=(fake_curl)
xui_update_run_id=17
xui_update_status_file="$TEST_ROOT/status.json"
load_xui_env() { :; }
arch() { printf 'amd64\n'; }
tar() {
    if [[ "$TEST_MODE" == producer_failure && "$1" == -cf ]]; then
        command tar "$@"
        return 42
    fi
    if [[ "$TEST_MODE" == consumer_failure && "$1" == -xf ]]; then
        cat >/dev/null
        return 42
    fi
    if [[ "$TEST_TAR" == busybox ]]; then
        command busybox tar "$@"
    else
        command tar "$@"
    fi
}
setup_fail2ban() { :; }
config_after_update() { :; }
_xui_service_write_paths_dropin() { :; }
_xui_warn_unsupported_hardening() { :; }
chown() { :; }
pkill() { printf 'pkill %s\n' "$*" >> "$TEST_ROOT/events"; }
systemctl() { printf 'systemctl %s\n' "$*" >> "$TEST_ROOT/events"; }
fake_curl() {
    case "$*" in
        *releases/latest*)
            case "$TEST_MODE" in
                bad_tag) printf '{"tag_name":"../v3.8.0","mentions_count":3}' ;;
                compact_tag) printf '{"url":"x","tag_name":"v3.8.0","body":"y","mentions_count":3}' ;;
                *) printf '{\n  "url": "x",\n  "tag_name": "v3.8.0",\n  "body": "y",\n  "mentions_count": 3\n}\n' ;;
            esac ;;
        *.sha256)
            if [[ "$TEST_MODE" == v3_bad_checksum && "$*" == *x-ui-linux-amd64-v3.tar.gz.sha256* ]]; then
                printf 404
                return 0
            fi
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
            printf 'archive-download %s\n' "$*" >> "$TEST_ROOT/events"
            if [[ "$TEST_MODE" == v3_fallback && "$*" == *x-ui-linux-amd64-v3.tar.gz* ]]; then
                return 22
            fi
            case "$TEST_MODE" in
                corrupt) printf 'not-a-valid-gzip-archive' > "$2" ;;
                interrupted) printf partial > "$2"; wait_for_interrupt ;;
                missing_bin) tar -czf "$2" -C "$TEST_ROOT/empty" x-ui ;;
                unit_removed_during_staging)
                    rm -f "$TEST_ROOT/systemd/x-ui.service"
                    tar -czf "$2" -C "$TEST_ROOT/release" x-ui ;;
                *) tar -czf "$2" -C "$TEST_ROOT/release" x-ui ;;
            esac ;;
    esac
}
` + waitForStagingInterrupt + updateBody + `
trap _report_update_exit EXIT
trap 'exit 143' TERM
trap 'exit 130' INT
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
    trap 'code=$?; kill "$sidecar_pid" 2>/dev/null || true; wait "$sidecar_pid" 2>/dev/null || true; (exit "$code"); _report_update_exit' EXIT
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
    trap _report_update_exit EXIT
    [[ "$("$sidecar")" == new-helper ]] || exit 1
fi
`

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bash, "-c", driver)
			cmd.Dir = dir
			cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"),
				"TEST_ROOT="+dir, "TEST_MODE="+tc.mode, "TEST_TAR="+tc.tarImpl, "XUI_UPDATE_TAG="+tc.tag,
			)
			out, err := runStagingScript(t, cmd, dir, tc.mode == "interrupted")
			if (err != nil) != tc.wantFail {
				t.Fatalf("exit err = %v, wantFail %t\n%s", err, tc.wantFail, out)
			}
			if !strings.Contains(string(out), tc.wantMsg) {
				t.Errorf("output missing %q:\n%s", tc.wantMsg, out)
			}
			status := readScriptState(t, dir, "status.json")
			wantState := "success"
			wantCode := "0"
			if tc.wantFail {
				wantState, wantCode = "failed", "2"
			}
			if tc.mode == "interrupted" {
				wantCode = "143"
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 143 {
					t.Fatalf("interrupted updater exit = %v, want 143", err)
				}
			}
			if !strings.Contains(status, `"runId":"17","state":"`+wantState+`","exitCode":`+wantCode+",") {
				t.Errorf("wrong update status: %s", status)
			}
			if stages, err := filepath.Glob(filepath.Join(dir, ".x-ui-update-stage.*")); err != nil || len(stages) != 0 {
				t.Errorf("update stage leaked: %v (%v)", stages, err)
			}
			if tc.mode != "consumer_failure" {
				gotBin := readScriptState(t, dir, "x-ui/x-ui")
				wantBin := newBin
				if tc.wantOldBin {
					wantBin = oldBin
				}
				if gotBin != wantBin {
					t.Errorf("x-ui/x-ui content = %q, want %q", gotBin, wantBin)
				}
			}
			events := readScriptState(t, dir, "events")
			if tc.wantFail && strings.Contains(events, "systemctl start x-ui") {
				t.Errorf("failed update restarted panel: %q", events)
			}
			if tc.mode == "unit_removed_during_staging" && (strings.Contains(events, "systemctl stop") || strings.Contains(events, "systemctl disable") || strings.Contains(events, "pkill")) {
				t.Errorf("unit removal during staging still stopped service or killed sidecars: %q", events)
			}
			if stopped := strings.Contains(events, "systemctl stop x-ui"); stopped != tc.wantStopped {
				t.Errorf("panel stopped = %t, want %t; events=%q", stopped, tc.wantStopped, events)
			}
			if tc.mode == "bad_tag" && strings.Contains(events, "archive-download") {
				t.Errorf("unexpected version downloaded an archive: %q", events)
			}
			if tc.mode == "compact_tag" || tc.mode == "pretty_tag" {
				if !strings.Contains(events, "archive-download ") ||
					!strings.Contains(events, "https://github.com/MHSanaei/3x-ui/releases/download/v3.8.0/x-ui-linux-") ||
					!strings.Contains(events, ".tar.gz") {
					t.Errorf("latest response did not download the expected release URL: %q", events)
				}
			}
			if strings.HasPrefix(tc.mode, "v3_") {
				const v1URL = "https://github.com/MHSanaei/3x-ui/releases/download/v3.8.0/x-ui-linux-amd64.tar.gz"
				const v3URL = "https://github.com/MHSanaei/3x-ui/releases/download/v3.8.0/x-ui-linux-amd64-v3.tar.gz"
				if !strings.Contains(events, v3URL) {
					t.Errorf("v3 attempt did not request %s: %q", v3URL, events)
				}
				usedV1 := strings.Contains(events, v1URL)
				if usedV1 != (tc.mode == "v3_fallback") {
					t.Errorf("%s: v1 asset requested = %t, want %t; events=%q", tc.mode, usedV1, tc.mode == "v3_fallback", events)
				}
				if tc.mode == "v3_fallback" && !strings.Contains(string(out), "curl exit 22") {
					t.Errorf("fallback message did not name the curl failure:\n%s", out)
				}
				if tc.mode == "v3_supported" && !strings.Contains(string(out), "Using the amd64-v3") {
					t.Errorf("v3 selection was not logged:\n%s", out)
				}
			}
			if got := readScriptState(t, dir, "x-ui/bin/custom.dat"); got != "custom-geodata" {
				t.Errorf("custom geodata was lost: %q", got)
			}
			if tc.mode == "symlink_collision" {
				if got := readScriptState(t, dir, "sentinel.dat"); got != "sentinel-original" {
					t.Errorf("external symlink target overwritten: %q", got)
				}
				info, err := os.Lstat(filepath.Join(dir, "x-ui/bin/geoip.dat"))
				if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o640 {
					t.Fatalf("release asset did not replace symlink with mode 0640: %v, %v", info, err)
				}
				if got := readScriptState(t, dir, "x-ui/bin/geoip.dat"); got != "release-geoip" {
					t.Errorf("release asset was not installed: %q", got)
				}
				copyInfo, err := os.Stat(filepath.Join(dir, "x-ui/bin/geoip-copy.dat"))
				if err != nil || !os.SameFile(info, copyInfo) {
					t.Errorf("release hardlink was not preserved: %v", err)
				}
				if !strings.Contains(events, "systemctl start x-ui\n") {
					t.Errorf("panel was not started after update: %q", events)
				}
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

func TestNormalizeXUIFolder(t *testing.T) {
	bash := requireBash(t)
	dir := realTempDir(t)
	if err := os.Mkdir(filepath.Join(dir, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(dir, "root-alias")); err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"install.sh", "update.sh"} {
		t.Run(script, func(t *testing.T) {
			fn := scriptFunction(t, script, "normalize_xui_folder")
			for _, tc := range []struct{ path, want string }{
				{filepath.Join(dir, "alias", "custom") + "///", filepath.Join(dir, "real", "custom")},
				{"", ""},
				{"relative/x-ui", ""},
				{"////", ""},
				{dir + "/real/..", ""},
				{filepath.Join(dir, "root-alias"), ""},
			} {
				out, err := exec.Command(bash, "-c", fn+`normalize_xui_folder "$1"`, "bash", tc.path).CombinedOutput()
				if tc.want == "" {
					if err == nil {
						t.Errorf("invalid folder %q accepted: %s", tc.path, out)
					}
				} else if err != nil || strings.TrimSpace(string(out)) != tc.want {
					t.Errorf("normalize %q: got %q (%v), want %q", tc.path, out, err, tc.want)
				}
			}
		})
	}
}

func TestPrepareUpdateEnvironmentUsesEffectiveEnv(t *testing.T) {
	bash := requireBash(t)
	dir := realTempDir(t)
	fn := scriptFunction(t, "update.sh", "_fail") +
		scriptFunction(t, "update.sh", "load_xui_env") +
		scriptFunction(t, "update.sh", "normalize_xui_folder") +
		scriptFunction(t, "update.sh", "prepare_update_environment")
	driver := `red= plain=
xui_folder="$TEST_ROOT/old"
curl_bin=/fake/curl
XUI_UPDATE_PROXY=http://old-proxy.invalid
xui_env_file_path() { printf '%s\n' "$TEST_ROOT/panel-env"; }
` + fn + `
prepare_update_environment
printf '%s\n' "$xui_folder" "${curl_cmd[@]}"
`
	for _, proxy := range []string{"http://new-proxy.invalid:3128", ""} {
		if err := os.WriteFile(filepath.Join(dir, "panel-env"), []byte("XUI_MAIN_FOLDER=\"$TEST_ROOT/new///\"\nXUI_UPDATE_PROXY="+proxy+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bash, "-c", driver)
		cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"), "TEST_ROOT="+dir)
		out, err := cmd.CombinedOutput()
		want := filepath.Join(dir, "new") + "\n/fake/curl\n"
		if proxy != "" {
			want += "--proxy\n" + proxy + "\n"
		}
		if err != nil || string(out) != want {
			t.Errorf("effective environment proxy %q: got %q (%v), want %q", proxy, out, err, want)
		}
	}
}

// The fake download blocks in a shell builtin so SIGTERM reaches the real
// script's trap without waiting for a separate sleep process to finish.
const waitForStagingInterrupt = `
wait_for_interrupt() {
    mkfifo "$TEST_ROOT/download.fifo" || exit 1
    exec 9<>"$TEST_ROOT/download.fifo"
    printf 'ready\n' > "$TEST_ROOT/download-ready"
    read -r -t 15 ignored <&9
}
`

func runStagingScript(t *testing.T, cmd *exec.Cmd, dir string, interrupt bool) ([]byte, error) {
	t.Helper()
	if !interrupt {
		return cmd.CombinedOutput()
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "download-ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("download never reached the staging barrier:\n%s", &out)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	err := cmd.Wait()
	return out.Bytes(), err
}

func TestInstallStagesArchiveBeforeRemovingExisting(t *testing.T) {
	bash := requireBash(t)
	installBody := scriptFunction(t, "install.sh", "resolve_latest_tag") +
		scriptFunction(t, "install.sh", "verify_release_checksum") +
		scriptFunction(t, "install.sh", "is_legacy_checksum_tag") +
		scriptFunction(t, "install.sh", "normalize_xui_folder") +
		scriptFunction(t, "install.sh", "is_nonempty_regular_file") +
		scriptFunction(t, "install.sh", "_cleanup_install_exit") +
		strings.NewReplacer(
			"/usr/bin/x-ui", "$TEST_ROOT/bin/x-ui",
			"/var/log/x-ui", "$TEST_ROOT/log",
			"/etc/.git", "$TEST_ROOT/etc/.git",
			"/etc/init.d/x-ui", "$TEST_ROOT/init.d/x-ui",
		).Replace(scriptFunction(t, "install.sh", "install_x-ui")) +
		xrayV3ScriptHelpers(t, "install.sh")

	for _, tc := range []struct {
		name       string
		mode       string
		cpuV3      bool
		wantMsg    string
		preStop    bool
		wantBackup bool
		wantStart  bool
	}{
		{name: "corrupt archive leaves existing install untouched", mode: "corrupt", wantMsg: "Failed to extract", preStop: true},
		{name: "archive missing binary leaves existing install untouched", mode: "missing_bin", wantMsg: "nonempty regular x-ui", preStop: true},
		{name: "archive directory is not a panel binary", mode: "directory_bin", wantMsg: "nonempty regular x-ui", preStop: true},
		{name: "archive empty binary leaves existing install untouched", mode: "empty_bin", wantMsg: "nonempty regular x-ui", preStop: true},
		{name: "archive symlink is not a panel binary", mode: "symlink_bin", wantMsg: "nonempty regular x-ui", preStop: true},
		{name: "symlinked staging root is rejected", mode: "symlink_root", wantMsg: "real x-ui directory", preStop: true},
		{name: "empty downloaded menu rejected", mode: "empty_menu", wantMsg: "Downloaded x-ui.sh", preStop: true},
		{name: "symlink downloaded menu rejected", mode: "symlink_menu", wantMsg: "Downloaded x-ui.sh", preStop: true},
		{name: "interrupted install cleans stage", mode: "interrupted", wantMsg: "Beginning to install", preStop: true},
		{name: "backup failure aborts before deletion and restarts the old panel", mode: "backup_failure", wantMsg: "back up bin/", wantStart: true},
		{name: "backup failure leaves inactive panel stopped", mode: "inactive_backup_failure", wantMsg: "back up bin/"},
		{name: "failed old tree removal retains the custom backup", mode: "remove_failure", wantMsg: "backup retained at", wantBackup: true},
		{name: "failed staged publication retains the custom backup", mode: "publish_failure", wantMsg: "backup retained at", wantBackup: true},
		{name: "failed custom restore retains the custom backup", mode: "restore_failure", wantMsg: "backup retained at", wantBackup: true},
		{name: "failed backup enumeration retains the custom backup", mode: "find_failure", wantMsg: "backup retained at", wantBackup: true},
		{name: "legacy archive need not bundle the separately downloaded CLI", mode: "legacy", wantMsg: "pre-v3.8.0", wantStart: true},
		{name: "rolling release with valid checksum installs", mode: "rolling", wantMsg: "Checksum verified:", wantStart: true},
		{name: "v3 CPU installs the amd64-v3 archive", mode: "v3_supported", cpuV3: true, wantMsg: "Checksum verified:", wantStart: true},
		{name: "v3 CPU latest install uses the amd64-v3 archive", mode: "v3_latest", cpuV3: true, wantMsg: "Checksum verified:", wantStart: true},
		{name: "missing amd64-v3 asset falls back to amd64 v1", mode: "v3_fallback", cpuV3: true, wantMsg: "falling back to amd64 (v1)", wantStart: true},
		{name: "v3 checksum failure does not fall back to v1", mode: "v3_bad_checksum", cpuV3: true, wantMsg: "XUI_ALLOW_UNVERIFIED_UPDATE=true", preStop: true},
		{name: "linked bin directory custom files are preserved", mode: "linked_bin", wantMsg: "Restored custom file", wantStart: true},
		{name: "invalid redirect tag fails before download", mode: "bad_tag_redirect", wantMsg: "unexpected x-ui version: ../v3.8.0", preStop: true},
		{name: "invalid API tag fails before download", mode: "bad_tag_api", wantMsg: "unexpected x-ui version: ../v3.8.0", preStop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := realTempDir(t)
			for _, sub := range []string{"x-ui/bin", "empty/x-ui", "release/x-ui/bin", "systemd", "init.d", "bin"} {
				if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cpuinfo := x86_64V1CPUInfo
			if tc.cpuV3 {
				cpuinfo = x86_64V3CPUInfo
			}
			if err := os.WriteFile(filepath.Join(dir, "cpuinfo"), []byte(cpuinfo), 0o600); err != nil {
				t.Fatal(err)
			}
			for name, content := range map[string]string{
				"x-ui/x-ui":                 "existing-binary",
				"x-ui/bin/custom.dat":       "custom-geodata",
				"empty/x-ui/README.md":      "no binary\n",
				"release/x-ui/x-ui":         "#!/bin/bash\nexit 0\n",
				"release/x-ui/x-ui.service": "new unit\n",
				"systemd/x-ui.service":      "old unit\n",
				"events":                    "",
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if tc.mode == "directory_bin" || tc.mode == "empty_bin" || tc.mode == "symlink_bin" {
				path := filepath.Join(dir, "release/x-ui/x-ui")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				var err error
				switch tc.mode {
				case "directory_bin":
					err = os.Mkdir(path, 0o700)
				case "empty_bin":
					err = os.WriteFile(path, nil, 0o700)
				case "symlink_bin":
					err = os.Symlink("x-ui.service", path)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.mode == "symlink_root" {
				if err := os.Rename(filepath.Join(dir, "release/x-ui"), filepath.Join(dir, "real-tree")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(dir, "real-tree"), filepath.Join(dir, "release/x-ui")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.mode == "linked_bin" {
				if err := os.Rename(filepath.Join(dir, "x-ui/bin"), filepath.Join(dir, "custom-bin")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../custom-bin", filepath.Join(dir, "x-ui/bin")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.mode == "legacy" {
				if err := os.WriteFile(filepath.Join(dir, "x-ui/bin/owned.dat"), []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("missing-release-target", filepath.Join(dir, "release/x-ui/bin/owned.dat")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "x-ui/bin/config.json"), []byte("stale config"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			driver := `red= green= yellow= blue= plain=
xui_folder="$TEST_ROOT/x-ui"
xui_service="$TEST_ROOT/systemd"
release=ubuntu
load_xui_env() { :; }
require_repo_files() { :; }
arch() { printf 'amd64\n'; }
systemctl() {
    printf 'systemctl %s\n' "$*" >> "$TEST_ROOT/events"
    if [[ "$TEST_MODE" == inactive_backup_failure && "$1" == is-active ]]; then return 1; fi
}
config_after_install() { :; }
setup_fail2ban() { :; }
pkill() { :; }
chown() { :; }
_install_xui_service_unit() { command cp "$1" "$xui_service/x-ui.service"; }
mv() {
    local src="${@: -2:1}"
    if [[ "$TEST_MODE" == *backup_failure && "$src" == "$TEST_ROOT/x-ui/bin" ]]; then return 42; fi
    if [[ "$TEST_MODE" == publish_failure && "$src" == "$TEST_ROOT"/.x-ui-install-stage.*/x-ui ]]; then return 42; fi
    command mv "$@"
}
cp() {
    if [[ "$TEST_MODE" == restore_failure && "${@: -1}" == *bin/custom.dat ]]; then return 42; fi
    command cp "$@"
}
rm() {
    if [[ "$TEST_MODE" == remove_failure && "${@: -1}" == "$TEST_ROOT/x-ui" ]]; then return 42; fi
    command rm "$@"
}
find() {
    if [[ "$TEST_MODE" == find_failure && "$1" == "$TEST_ROOT"/x-ui-bin-backup.*/bin ]]; then return 42; fi
    command find "$@"
}
curl() {
    if [[ "$*" == *"releases/latest"* && "$*" == *"%{url_effective}"* ]]; then
        case "$TEST_MODE" in
            bad_tag_redirect) printf 'https://github.com/MHSanaei/3x-ui/releases/tag/../v3.8.0' ;;
            v3_latest) printf 'https://github.com/MHSanaei/3x-ui/releases/tag/v3.8.0' ;;
            *) printf 'https://github.com/MHSanaei/3x-ui/releases/latest' ;;
        esac
        return 0
    fi
    if [[ "$*" == *"api.github.com"* ]]; then
        printf '{"tag_name":"../v3.8.0"}\n'
        return 0
    fi
    local out=""
    local args="$*"
    while [[ $# -gt 0 ]]; do
        case "$1" in
            -o|-fLRo) out="$2"; shift 2 ;;
            *) shift ;;
        esac
    done
    case "$args" in
        *.sha256*)
            if [[ "$TEST_MODE" == v3_bad_checksum && "$args" == *x-ui-linux-amd64-v3.tar.gz.sha256* ]]; then printf 404; return 0; fi
            if [[ "$TEST_MODE" == legacy ]]; then printf 404; return 0; fi
            sha256sum "${out%.sha256}" > "$out"
            printf 200 ;;
        *x-ui.sh*)
            case "$TEST_MODE" in
                empty_menu) : > "$out" ;;
                symlink_menu) ln -s "$TEST_ROOT/x-ui/x-ui" "$out" ;;
                *) printf '#!/bin/bash\n' > "$out" ;;
            esac ;;
        *)
            printf 'archive-download %s\n' "$args" >> "$TEST_ROOT/downloads"
            if [[ "$TEST_MODE" == v3_fallback && "$args" == *x-ui-linux-amd64-v3.tar.gz* ]]; then return 22; fi
            case "$TEST_MODE" in
                corrupt) printf 'not-a-valid-gzip-archive' > "$out" ;;
                interrupted) printf partial > "$out"; wait_for_interrupt ;;
                missing_bin) tar -czf "$out" -C "$TEST_ROOT/empty" x-ui ;;
                *) tar -czf "$out" -C "$TEST_ROOT/release" x-ui ;;
            esac ;;
    esac
}
` + waitForStagingInterrupt + installBody + `
case "$TEST_MODE" in
    legacy) install_x-ui v3.7.0 ;;
    rolling) install_x-ui dev ;;
    v3_latest) install_x-ui ;;
    bad_tag_redirect|bad_tag_api) install_x-ui ;;
    *) install_x-ui v3.8.0 ;;
esac
`

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bash, "-c", driver)
			cmd.Dir = dir
			cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"), "TEST_ROOT="+dir, "TEST_MODE="+tc.mode)
			out, err := runStagingScript(t, cmd, dir, tc.mode == "interrupted")
			wantSuccess := tc.mode == "legacy" || tc.mode == "linked_bin" || tc.mode == "rolling" ||
				tc.mode == "v3_supported" || tc.mode == "v3_fallback" || tc.mode == "v3_latest"
			if (err == nil) != wantSuccess || !strings.Contains(string(out), tc.wantMsg) {
				t.Fatalf("unexpected result, want message %q, got err=%v\n%s", tc.wantMsg, err, out)
			}
			if tc.mode == "interrupted" {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 143 {
					t.Fatalf("interrupted install exit = %v, want 143", err)
				}
			}
			if tc.preStop || strings.HasSuffix(tc.mode, "backup_failure") {
				if got := readScriptState(t, dir, "x-ui/x-ui"); got != "existing-binary" {
					t.Errorf("existing binary modified: %q", got)
				}
			}
			backups, globErr := filepath.Glob(filepath.Join(dir, "x-ui-bin-backup.*"))
			if globErr != nil {
				t.Fatal(globErr)
			}
			if tc.wantBackup {
				if len(backups) != 1 || !strings.Contains(string(out), backups[0]) {
					t.Fatalf("expected exact retained-backup path, got %v\n%s", backups, out)
				}
				if got := readScriptState(t, backups[0], "bin/custom.dat"); got != "custom-geodata" {
					t.Errorf("backup custom geodata changed: %q", got)
				}
			} else {
				if len(backups) != 0 {
					t.Errorf("unexpected retained backup: %v", backups)
				}
				if got := readScriptState(t, dir, "x-ui/bin/custom.dat"); got != "custom-geodata" {
					t.Errorf("existing bin/custom.dat modified: %q", got)
				}
			}
			events := readScriptState(t, dir, "events")
			if strings.HasPrefix(tc.mode, "v3_") {
				const v1URL = "https://github.com/MHSanaei/3x-ui/releases/download/v3.8.0/x-ui-linux-amd64.tar.gz"
				const v3URL = "https://github.com/MHSanaei/3x-ui/releases/download/v3.8.0/x-ui-linux-amd64-v3.tar.gz"
				downloads := readScriptState(t, dir, "downloads")
				if !strings.Contains(downloads, v3URL) {
					t.Errorf("v3 attempt did not request %s: %q", v3URL, downloads)
				}
				usedV1 := strings.Contains(downloads, v1URL)
				if usedV1 != (tc.mode == "v3_fallback") {
					t.Errorf("%s: v1 asset requested = %t, want %t; downloads=%q", tc.mode, usedV1, tc.mode == "v3_fallback", downloads)
				}
				if tc.mode == "v3_fallback" && !strings.Contains(string(out), "curl exit 22") {
					t.Errorf("fallback message did not name the curl failure:\n%s", out)
				}
				if (tc.mode == "v3_supported" || tc.mode == "v3_latest") && !strings.Contains(string(out), "Using the amd64-v3") {
					t.Errorf("v3 selection was not logged:\n%s", out)
				}
			}
			if tc.mode == "legacy" {
				if target, err := os.Readlink(filepath.Join(dir, "x-ui/bin/owned.dat")); err != nil || target != "missing-release-target" {
					t.Errorf("release's dangling symlink was overwritten: %q (%v)", target, err)
				}
				if _, err := os.Stat(filepath.Join(dir, "x-ui/bin/config.json")); !os.IsNotExist(err) {
					t.Errorf("generated config restored: %v", err)
				}
			}
			if tc.preStop && events != "" {
				t.Errorf("systemctl should not run before archive staging succeeds, got %q", events)
			}
			started := strings.Contains(events, "systemctl start x-ui\n") || strings.Contains(events, "systemctl restart x-ui\n")
			if started != tc.wantStart {
				t.Errorf("panel started = %t, want %t; events=%q", started, tc.wantStart, events)
			}
			if stages, err := filepath.Glob(filepath.Join(dir, ".x-ui-install-stage.*")); err != nil || len(stages) != 0 {
				t.Errorf("install stage leaked: %v (%v)", stages, err)
			}
			if tc.mode == "bad_tag_redirect" || tc.mode == "bad_tag_api" {
				if data, err := os.ReadFile(filepath.Join(dir, "downloads")); err == nil && strings.TrimSpace(string(data)) != "" {
					t.Errorf("unexpected tag downloaded an archive: %q", data)
				} else if err != nil && !os.IsNotExist(err) {
					t.Errorf("read downloads: %v", err)
				}
			}
		})
	}
}

func TestResolveLatestTagFallsBackToCompactAPIResponse(t *testing.T) {
	bash := requireBash(t)
	fn := scriptFunction(t, "install.sh", "resolve_latest_tag")
	driver := `curl() {
    case "$*" in
        *api.github.com*) printf '%s' "$TEST_API_BODY" ;;
        *releases/latest*) printf '%s' "${TEST_REDIRECT_URL:-https://github.com/MHSanaei/3x-ui/releases/latest}" ;;
    esac
}
` + fn + `printf '%s' "$(resolve_latest_tag)"` + "\n"
	cases := []struct {
		name, apiBody, want string
	}{
		{
			name:    "compact response without final newline",
			apiBody: `{"url":"x","tag_name":"v3.13.0","body":"y","mentions_count":3}`,
			want:    "v3.13.0",
		},
		{
			name:    "normal multiline pretty response",
			apiBody: "{\n  \"url\": \"x\",\n  \"tag_name\": \"v3.13.0\",\n  \"body\": \"y\",\n  \"mentions_count\": 3\n}\n",
			want:    "v3.13.0",
		},
		{
			name:    "whitespace before and after colon",
			apiBody: "{\n  \"url\": \"x\",\n  \"tag_name\" : \"v3.13.0\",\n  \"body\": \"y\"\n}\n",
			want:    "v3.13.0",
		},
		{
			name:    "missing tag or API error body",
			apiBody: `{"message":"API rate limit exceeded"}`,
			want:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bash, "-c", driver)
			cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"), "TEST_API_BODY="+tc.apiBody)
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != tc.want {
				t.Fatalf("resolve_latest_tag = %q (err=%v), want %q", out, err, tc.want)
			}
		})
	}
	t.Run("redirect success skips API fallback", func(t *testing.T) {
		driver := `curl() {
    case "$*" in
        *api.github.com*) printf 'API_FALLBACK_CALLED'; return 1 ;;
        *releases/latest*) printf '%s' "$TEST_REDIRECT_URL" ;;
    esac
}
` + fn + `printf '%s' "$(resolve_latest_tag)"` + "\n"
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bash, "-c", driver)
		cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"),
			"TEST_REDIRECT_URL=https://github.com/MHSanaei/3x-ui/releases/tag/v3.13.0")
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != "v3.13.0" {
			t.Fatalf("resolve_latest_tag = %q (err=%v), want %q", out, err, "v3.13.0")
		}
	})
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

// realTempDir is t.TempDir() with symlinks resolved: the scripts normalize paths with
// pwd -P, and the macOS temp directory sits behind the /var -> /private/var link.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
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
