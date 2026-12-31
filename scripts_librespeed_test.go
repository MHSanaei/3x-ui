package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	libreSpeedFixtureVersion    = "1.2.3"
	libreSpeedFixtureAsset      = "librespeed-cli_1.2.3_linux_amd64.tar.gz"
	libreSpeedFixtureBaseURL    = "https://downloads.invalid/1.2.3/"
	libreSpeedFixtureArchiveURL = libreSpeedFixtureBaseURL + libreSpeedFixtureAsset
	libreSpeedFixtureChecksums  = libreSpeedFixtureBaseURL + "checksums.txt"
	libreSpeedMetadataURL       = "https://api.github.com/repos/librespeed/speedtest-cli/releases/latest"
)

func requireLibreSpeedHostTools(t *testing.T, commandDir string) {
	t.Helper()
	searchPath := installerTestPATH(commandDir)
	for _, tool := range []string{"jq", "tar", "sha256sum", "awk", "mktemp", "rm", "cp", "chmod", "cat", "sh"} {
		if !executableInTestPath(tool, searchPath) {
			t.Skipf("LibreSpeed shell tests require %s in the isolated PATH %q", tool, searchPath)
		}
	}
}

func executableInTestPath(name, path string) bool {
	for _, dir := range strings.Split(path, ":") {
		if dir == "" {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

type libreSpeedHarness struct {
	dir        string
	binDir     string
	tmpDir     string
	fixtureDir string
	lsBin      string
	legacy     string
	curlLog    string
	callLog    string
	panelLog   string
	launchLog  string
}

func newLibreSpeedHarness(t *testing.T) *libreSpeedHarness {
	t.Helper()
	dir := realTempDir(t)
	h := &libreSpeedHarness{
		dir:        dir,
		binDir:     filepath.Join(dir, "bin"),
		tmpDir:     filepath.Join(dir, "tmp"),
		fixtureDir: filepath.Join(dir, "fixture"),
		lsBin:      filepath.Join(dir, "installed-librespeed-cli"),
		legacy:     filepath.Join(dir, "legacy-librespeed-cli"),
		curlLog:    filepath.Join(dir, "curl.log"),
		callLog:    filepath.Join(dir, "install.log"),
		panelLog:   filepath.Join(dir, "panel.log"),
		launchLog:  filepath.Join(dir, "launch.log"),
	}
	for _, path := range []string{h.binDir, h.tmpDir, h.fixtureDir} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(h.legacy, []byte("legacy-librespeed-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeInstallerTestExecutable(t, filepath.Join(h.binDir, "curl"), libreSpeedCurlStub)
	writeInstallerTestExecutable(t, filepath.Join(h.binDir, "install"), libreSpeedInstallStub)
	writeLinuxToolShims(t, h.binDir)
	return h
}

func (h *libreSpeedHarness) writeRelease(t *testing.T, release map[string]any, archive []byte) {
	t.Helper()
	data, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.fixtureDir, "release.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.fixtureDir, "archive.tar.gz"), archive, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *libreSpeedHarness) writeFixture(t *testing.T, archive []byte, includeChecksum, mismatch bool) {
	t.Helper()
	assets := []map[string]string{{
		"name":                 libreSpeedFixtureAsset,
		"browser_download_url": libreSpeedFixtureArchiveURL,
	}}
	if includeChecksum {
		assets = append(assets, map[string]string{
			"name":                 "checksums.txt",
			"browser_download_url": libreSpeedFixtureChecksums,
		})
	}
	h.writeRelease(t, map[string]any{
		"tag_name": "v" + libreSpeedFixtureVersion,
		"assets":   assets,
	}, archive)
	if includeChecksum {
		sum := sha256.Sum256(archive)
		digest := fmt.Sprintf("%x", sum)
		if mismatch {
			digest = strings.Repeat("0", 64)
		}
		if err := os.WriteFile(filepath.Join(h.fixtureDir, "checksums.txt"), []byte(digest+"  "+libreSpeedFixtureAsset+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func (h *libreSpeedHarness) writeDigestFixture(t *testing.T, archive []byte) {
	t.Helper()
	sum := sha256.Sum256(archive)
	h.writeRelease(t, map[string]any{
		"tag_name": "v" + libreSpeedFixtureVersion,
		"assets": []map[string]string{{
			"name":                 libreSpeedFixtureAsset,
			"browser_download_url": libreSpeedFixtureArchiveURL,
			"digest":               fmt.Sprintf("sha256:%x", sum),
		}},
	}, archive)
}

func (h *libreSpeedHarness) writeEmptyTagFixture(t *testing.T, archive []byte) {
	t.Helper()
	sum := sha256.Sum256(archive)
	h.writeRelease(t, map[string]any{
		"tag_name": "",
		"assets": []map[string]string{{
			"name":                 "librespeed-cli__linux_amd64.tar.gz",
			"browser_download_url": libreSpeedFixtureArchiveURL,
			"digest":               fmt.Sprintf("sha256:%x", sum),
		}},
	}, archive)
}

func (h *libreSpeedHarness) env(t *testing.T, extra ...string) []string {
	t.Helper()
	return isolatedInstallerEnv(t, h.binDir, h.tmpDir, append([]string{
		"TEST_LS_BIN=" + h.lsBin,
		"TEST_LEGACY=" + h.legacy,
		"TEST_TMPDIR=" + h.tmpDir,
		"TEST_FIXTURE=" + h.fixtureDir,
		"TEST_CURL_LOG=" + h.curlLog,
		"TEST_CALL_LOG=" + h.callLog,
		"TEST_PANEL_LOG=" + h.panelLog,
		"TEST_LAUNCH_LOG=" + h.launchLog,
	}, extra...)...)
}

func (h *libreSpeedHarness) run(t *testing.T, bash string, extra ...string) (string, int) {
	t.Helper()
	driver := libreSpeedScript(t, h.lsBin, h.legacy)
	return runInstallerDriver(t, bash, driver, "2\n", h.dir, h.env(t, extra...))
}

func libreSpeedScript(t *testing.T, lsBin, legacy string) string {
	t.Helper()
	fn := scriptFunction(t, "x-ui.sh", "run_librespeed")
	fn = strings.NewReplacer(
		"/usr/local/bin/librespeed-cli", lsBin,
		"/usr/bin/librespeed-cli", legacy,
	).Replace(fn)
	if strings.Contains(fn, "/usr/local/bin/librespeed-cli") || strings.Contains(fn, "/usr/bin/librespeed-cli") {
		t.Fatal("LibreSpeed fixture did not redirect both host binary paths")
	}
	return `set -u
red= green= yellow= plain=
id() {
    if [[ "${1:-}" == "-u" && $# -eq 1 ]]; then
        printf '0\n'
        return 0
    fi
    if [[ "${1:-}" == "-u" && $# -eq 2 && "$2" == "librespeed" ]]; then
        printf '1000\n'
        return 0
    fi
    printf 'unexpected id: %s\n' "$*" >&2
    return 98
}
useradd() { printf 'unexpected useradd: %s\n' "$*" >&2; return 98; }
userdel() { printf 'unexpected userdel: %s\n' "$*" >&2; return 98; }
runuser() {
    printf '%s\n' "$*" >> "$TEST_LAUNCH_LOG"
    return 0
}
uname() {
    if [[ "${1:-}" == "-m" ]]; then printf 'x86_64\n'; return 0; fi
    printf 'unexpected uname: %s\n' "$*" >&2
    return 98
}
apt-get() { printf 'unexpected apt-get: %s\n' "$*" >&2; return 98; }
dnf() { printf 'unexpected dnf: %s\n' "$*" >&2; return 98; }
yum() { printf 'unexpected yum: %s\n' "$*" >&2; return 98; }
zypper() { printf 'unexpected zypper: %s\n' "$*" >&2; return 98; }
apk() { printf 'unexpected apk: %s\n' "$*" >&2; return 98; }
systemctl() { printf 'unexpected systemctl: %s\n' "$*" >&2; return 98; }
service() { printf 'unexpected service: %s\n' "$*" >&2; return 98; }
install() {
    printf 'panel install %s\n' "$*" >> "$TEST_PANEL_LOG"
    printf 'panel installer invoked\n' >&2
    return 99
}
` + fn + "\nrun_librespeed\n"
}

const libreSpeedCurlStub = `#!/bin/sh
set -eu
printf 'curl %s\n' "$*" >> "$TEST_CURL_LOG"
[ "$#" -ge 5 ] || { echo "curl stub: unexpected arguments: $*" >&2; exit 90; }
[ "$1" = "--proto" ] && [ "$2" = "=https" ] || { echo "curl stub: HTTPS protocol not enforced" >&2; exit 91; }
[ "$3" = "--tlsv1.2" ] && [ "$4" = "-fsSL" ] || { echo "curl stub: TLS/options changed" >&2; exit 92; }
if [ "$#" -eq 5 ]; then
    [ "$5" = "https://api.github.com/repos/librespeed/speedtest-cli/releases/latest" ] || { echo "curl stub: unexpected metadata URL $5" >&2; exit 93; }
    cat -- "$TEST_FIXTURE/release.json"
    [ "${TEST_FAIL:-}" != "metadata" ] || exit 22
elif [ "$#" -eq 7 ] && [ "$5" = "-o" ]; then
    out=$6
    url=$7
    case "$url" in
        https://downloads.invalid/1.2.3/librespeed-cli_1.2.3_linux_amd64.tar.gz)
            [ "${TEST_FAIL:-}" != "archive" ] || exit 22
            cp -- "$TEST_FIXTURE/archive.tar.gz" "$out"
            ;;
        https://downloads.invalid/1.2.3/checksums.txt)
            cp -- "$TEST_FIXTURE/checksums.txt" "$out"
            [ "${TEST_FAIL:-}" != "checksum_download" ] || exit 22
            ;;
        *) echo "curl stub: unexpected download URL $url" >&2; exit 94 ;;
    esac
else
    echo "curl stub: unexpected arguments: $*" >&2
    exit 95
fi
`

const libreSpeedInstallStub = `#!/bin/sh
set -eu
[ "$#" -eq 8 ] || { echo "install stub: unexpected arg count: $#" >&2; exit 90; }
[ "$1" = "-o" ] && [ "$2" = "root" ] || { echo "install stub: ownership changed: $*" >&2; exit 91; }
[ "$3" = "-g" ] && [ "$4" = "root" ] || { echo "install stub: group changed: $*" >&2; exit 92; }
[ "$5" = "-m" ] && [ "$6" = "0755" ] || { echo "install stub: mode changed: $*" >&2; exit 93; }
src=$7
dst=$8
[ "$dst" = "$TEST_LS_BIN" ] || { echo "install stub: unexpected destination: $dst" >&2; exit 94; }
case "$src" in
    "$TEST_TMPDIR"/*/librespeed-cli) ;;
    *) echo "install stub: unexpected source: $src" >&2; exit 95 ;;
esac
[ -f "$src" ] || { echo "install stub: missing source: $src" >&2; exit 96; }
printf 'install %s\n' "$*" >> "$TEST_CALL_LOG"
if [ "${TEST_INSTALL_FAIL:-0}" = "1" ]; then
    echo "install stub: forced failure" >&2
    exit 23
fi
[ -f "$TEST_LEGACY" ] || { echo "install stub: legacy binary already removed" >&2; exit 97; }
cp -- "$src" "$dst"
chmod 0755 "$dst"
`

func tarGzFixture(t *testing.T, name string, content []byte, mode int64) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func countInstallerLogLines(log string) int {
	if log == "" {
		return 0
	}
	return len(strings.Split(strings.TrimSuffix(log, "\n"), "\n"))
}

func libreSpeedCurlStages(t *testing.T, log string) []string {
	t.Helper()
	if log == "" {
		return nil
	}
	var stages []string
	for _, line := range strings.Split(strings.TrimSuffix(log, "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			t.Fatalf("empty curl log line")
		}
		switch fields[len(fields)-1] {
		case libreSpeedMetadataURL:
			stages = append(stages, "metadata")
		case libreSpeedFixtureArchiveURL:
			stages = append(stages, "archive")
		case libreSpeedFixtureChecksums:
			stages = append(stages, "checksum")
		default:
			t.Fatalf("unexpected curl invocation: %q", line)
		}
	}
	return stages
}

func TestLibreSpeedSuccessfulInstallUsesExternalUtility(t *testing.T) {
	bash := requireBash(t)
	requireLibreSpeedHostTools(t, "")
	content := []byte("#!/bin/sh\necho librespeed-fixture\n")
	archive := tarGzFixture(t, "librespeed-cli", content, 0o755)

	for _, tc := range []struct {
		name           string
		digestOnly     bool
		wantCurlStages []string
	}{
		{name: "checksum asset", wantCurlStages: []string{"metadata", "archive", "checksum"}},
		{name: "release asset digest", digestOnly: true, wantCurlStages: []string{"metadata", "archive"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLibreSpeedHarness(t)
			if tc.digestOnly {
				h.writeDigestFixture(t, archive)
			} else {
				h.writeFixture(t, archive, true, false)
			}

			out, exit := h.run(t, bash)
			if exit != 0 {
				t.Fatalf("run_librespeed exit = %d, want 0:\n%s", exit, out)
			}
			if !strings.Contains(out, "Checksum OK.") {
				t.Errorf("output missing checksum confirmation:\n%s", out)
			}
			calls := readInstallerLog(t, h.callLog)
			if got := countInstallerLogLines(calls); got != 1 {
				t.Fatalf("external install invocations = %d, want 1:\n%s", got, calls)
			}
			call := strings.TrimSuffix(calls, "\n")
			if !strings.HasPrefix(call, "install -o root -g root -m 0755 ") || !strings.HasSuffix(call, " "+h.lsBin) {
				t.Errorf("external install arguments = %q", call)
			}
			if got := readInstallerLog(t, h.panelLog); got != "" {
				t.Errorf("panel installer invoked: %q", got)
			}
			installed, err := os.ReadFile(h.lsBin)
			if err != nil {
				t.Fatalf("installed binary missing: %v", err)
			}
			if !bytes.Equal(installed, content) {
				t.Errorf("installed binary = %q, want %q", installed, content)
			}
			info, err := os.Stat(h.lsBin)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o755 {
				t.Errorf("installed binary mode = %o, want 0755", got)
			}
			if _, err := os.Stat(h.legacy); !os.IsNotExist(err) {
				t.Errorf("legacy binary still present after successful install: %v", err)
			}
			wantLaunch := "-u librespeed -- env -i HOME=/nonexistent PATH=/usr/bin:/bin " + h.lsBin + "\n"
			if got := readInstallerLog(t, h.launchLog); got != wantLaunch {
				t.Errorf("LibreSpeed launch = %q, want %q", got, wantLaunch)
			}
			if got := libreSpeedCurlStages(t, readInstallerLog(t, h.curlLog)); !slices.Equal(got, tc.wantCurlStages) {
				t.Errorf("curl stages = %v, want %v", got, tc.wantCurlStages)
			}
			entries, err := os.ReadDir(h.tmpDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("temporary directory not cleaned up: %v", entries)
			}
		})
	}
}

func TestLibreSpeedInstallFailuresAreReportedSafely(t *testing.T) {
	bash := requireBash(t)
	requireLibreSpeedHostTools(t, "")
	validArchive := tarGzFixture(t, "librespeed-cli", []byte("#!/bin/sh\necho librespeed-fixture\n"), 0o755)
	corruptArchive := []byte("not a gzip archive")

	for _, tc := range []struct {
		name              string
		archive           []byte
		includeChecksum   bool
		mismatchChecksum  bool
		malformedMetadata bool
		emptyTagMetadata  bool
		failMetadata      bool
		failArchive       bool
		failChecksum      bool
		failInstall       bool
		failMktemp        bool
		wantInstallCalls  int
		wantOutput        string
		forbidOutput      []string
		wantCurlStages    []string
	}{
		{
			name: "release metadata retrieval failure", archive: validArchive, includeChecksum: true,
			failMetadata: true, wantOutput: "Install failed.",
			forbidOutput:   []string{"Checksum OK", "Starting LibreSpeed"},
			wantCurlStages: []string{"metadata"},
		},
		{
			name: "malformed release metadata", archive: validArchive, includeChecksum: true,
			malformedMetadata: true, wantOutput: "Install failed.",
			forbidOutput:   []string{"No release asset named", "Invalid LibreSpeed release metadata", "Checksum OK", "Starting LibreSpeed"},
			wantCurlStages: []string{"metadata"},
		},
		{
			name: "empty release tag metadata", archive: validArchive, emptyTagMetadata: true,
			wantOutput:     "Invalid LibreSpeed release metadata",
			forbidOutput:   []string{"No release asset named", "Downloading", "Checksum OK", "Starting LibreSpeed"},
			wantCurlStages: []string{"metadata"},
		},
		{
			name: "archive download failure", archive: validArchive, includeChecksum: true,
			failArchive: true, wantOutput: "Install failed.",
			forbidOutput:   []string{"Checksum OK", "Checksum mismatch", "Starting LibreSpeed"},
			wantCurlStages: []string{"metadata", "archive"},
		},
		{
			name: "checksum file download failure", archive: validArchive, includeChecksum: true,
			failChecksum: true, wantOutput: "Install failed.",
			forbidOutput:   []string{"Checksum OK", "Starting LibreSpeed"},
			wantCurlStages: []string{"metadata", "archive", "checksum"},
		},
		{
			name: "missing checksum", archive: validArchive, includeChecksum: false,
			wantOutput:     "No checksum available",
			forbidOutput:   []string{"Checksum OK", "Starting LibreSpeed"},
			wantCurlStages: []string{"metadata", "archive"},
		},
		{
			name: "mismatched checksum", archive: validArchive, includeChecksum: true, mismatchChecksum: true,
			wantOutput:     "Checksum mismatch",
			forbidOutput:   []string{"Checksum OK", "Starting LibreSpeed"},
			wantCurlStages: []string{"metadata", "archive", "checksum"},
		},
		{
			name: "archive extraction failure", archive: corruptArchive, includeChecksum: true,
			wantOutput:     "Install failed.",
			forbidOutput:   []string{"Starting LibreSpeed"},
			wantCurlStages: []string{"metadata", "archive", "checksum"},
		},
		{
			name: "external install utility failure", archive: validArchive, includeChecksum: true,
			failInstall: true, wantInstallCalls: 1, wantOutput: "Install failed.",
			forbidOutput:   []string{"Starting LibreSpeed"},
			wantCurlStages: []string{"metadata", "archive", "checksum"},
		},
		{
			name: "temporary directory creation failure", archive: validArchive, includeChecksum: true,
			failMktemp: true, wantOutput: "Install failed.",
			forbidOutput:   []string{"Downloading", "Checksum OK", "Starting LibreSpeed"},
			wantCurlStages: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLibreSpeedHarness(t)
			if tc.emptyTagMetadata {
				h.writeEmptyTagFixture(t, tc.archive)
			} else {
				h.writeFixture(t, tc.archive, tc.includeChecksum, tc.mismatchChecksum)
			}
			if tc.malformedMetadata {
				if err := os.WriteFile(filepath.Join(h.fixtureDir, "release.json"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			extra := []string{}
			if tc.failMetadata {
				extra = append(extra, "TEST_FAIL=metadata")
			}
			if tc.failArchive {
				extra = append(extra, "TEST_FAIL=archive")
			}
			if tc.failChecksum {
				extra = append(extra, "TEST_FAIL=checksum_download")
			}
			if tc.failInstall {
				extra = append(extra, "TEST_INSTALL_FAIL=1")
			}
			if tc.failMktemp {
				extra = append(extra, "TMPDIR="+filepath.Join(h.dir, "missing-tmp"))
			}

			out, exit := h.run(t, bash, extra...)
			if exit != 1 {
				t.Fatalf("run_librespeed exit = %d, want 1:\n%s", exit, out)
			}
			if !strings.Contains(out, tc.wantOutput) {
				t.Errorf("output missing %q:\n%s", tc.wantOutput, out)
			}
			for _, forbidden := range tc.forbidOutput {
				if strings.Contains(out, forbidden) {
					t.Errorf("output unexpectedly contains %q:\n%s", forbidden, out)
				}
			}
			if got := countInstallerLogLines(readInstallerLog(t, h.callLog)); got != tc.wantInstallCalls {
				t.Errorf("external install invocations = %d, want %d", got, tc.wantInstallCalls)
			}
			if got := libreSpeedCurlStages(t, readInstallerLog(t, h.curlLog)); !slices.Equal(got, tc.wantCurlStages) {
				t.Errorf("curl stages = %v, want %v", got, tc.wantCurlStages)
			}
			if got := readInstallerLog(t, h.panelLog); got != "" {
				t.Errorf("panel installer invoked: %q", got)
			}
			if got := readInstallerLog(t, h.launchLog); got != "" {
				t.Errorf("LibreSpeed launched after failed install: %q", got)
			}
			if _, err := os.Stat(h.lsBin); !os.IsNotExist(err) {
				t.Errorf("installed binary exists after failure: %v", err)
			}
			legacy, err := os.ReadFile(h.legacy)
			if err != nil {
				t.Fatalf("legacy binary removed after failure: %v", err)
			}
			if string(legacy) != "legacy-librespeed-binary" {
				t.Errorf("legacy binary changed: %q", legacy)
			}
			info, err := os.Stat(h.legacy)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o755 {
				t.Errorf("legacy binary mode = %o, want 0755", got)
			}
			entries, err := os.ReadDir(h.tmpDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("temporary directory not cleaned up: %v", entries)
			}
		})
	}
}
