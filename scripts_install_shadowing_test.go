package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

const installerTestSystemPATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

func installerTestPATH(pathDir string) string {
	if pathDir == "" {
		return installerTestSystemPATH
	}
	return pathDir + ":" + installerTestSystemPATH
}

func writeInstallerTestExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// writeLinuxToolShims gives the scripts, which only run on Linux, its mktemp and sed on a macOS test host:
// there "mktemp -d" ignores TMPDIR and "sed -i" wants a backup suffix.
func writeLinuxToolShims(t *testing.T, binDir string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return
	}
	writeInstallerTestExecutable(t, filepath.Join(binDir, "mktemp"), `#!/bin/sh
case "$*" in /*.XXXXXX) exec /usr/bin/mktemp "$1" ;; esac
[ "$*" = "-d" ] || { echo "mktemp shim: unexpected arguments: $*" >&2; exit 90; }
exec /usr/bin/mktemp -d "${TMPDIR:-/tmp}/tmp.XXXXXXXXXX"
`)
	writeInstallerTestExecutable(t, filepath.Join(binDir, "sed"), `#!/bin/sh
[ "${1:-}" = "-i" ] || exec /usr/bin/sed "$@"
shift
exec /usr/bin/sed -i '' "$@"
`)
}

func isolatedInstallerEnv(t *testing.T, pathDir, tmpDir string, extra ...string) []string {
	t.Helper()
	overrides := make(map[string]bool, len(extra))
	for _, entry := range extra {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("invalid environment override %q", entry)
		}
		overrides[key] = true
	}
	env := filterEnv(os.Environ(),
		"XUI_", "TEST_", "BASH_FUNC_",
		"PATH=", "TMPDIR=", "HOME=", "LC_ALL=", "LANG=",
		"BASH_ENV=", "ENV=", "CDPATH=", "SHELLOPTS=", "BASHOPTS=", "POSIXLY_CORRECT=", "IFS=",
	)
	addDefault := func(key, value string) {
		if !overrides[key] {
			env = append(env, key+"="+value)
		}
	}
	addDefault("PATH", installerTestPATH(pathDir))
	addDefault("TMPDIR", tmpDir)
	addDefault("HOME", tmpDir)
	addDefault("LC_ALL", "C")
	addDefault("LANG", "C")
	return append(env, extra...)
}

func runInstallerDriver(t *testing.T, bash, driver, stdin, dir string, env []string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "-c", driver)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = env
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("script driver timed out: %v\n%s", ctx.Err(), out)
	}
	if err == nil {
		return string(out), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(out), exitErr.ExitCode()
	}
	t.Fatalf("script driver failed to start: %v\n%s", err, out)
	return "", 0
}

func readInstallerLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPanelInstallFunctionCollisionRegression(t *testing.T) {
	bash := requireBash(t)
	sourceBytes, err := os.ReadFile("x-ui.sh")
	if err != nil {
		t.Fatal(err)
	}
	source := string(sourceBytes)
	if regexp.MustCompile(`(?m)^install\(\)\s*\{`).MatchString(source) {
		t.Error("x-ui.sh still defines install(), shadowing the external utility")
	}
	if !regexp.MustCompile(`(?m)^install_panel\(\)\s*\{`).MatchString(source) {
		t.Error("x-ui.sh is missing the renamed install_panel() function")
	}
	if regexp.MustCompile(`(?m)^[ \t]*install[ \t]+-`).MatchString(source) {
		t.Error("x-ui.sh still calls install without the command prefix")
	}

	dir := realTempDir(t)
	tmpDir := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stubs := `set -u
red= green= yellow= blue= plain=
LOGE() { printf '%s\n' "$*"; }
show_status() { :; }
log_call() {
    local name=$1
    shift
    if [[ $# -eq 0 ]]; then
        printf '%s\n' "$name" >> "$TEST_LOG"
    else
        printf '%s %s\n' "$name" "$*" >> "$TEST_LOG"
    fi
}
check_uninstall() { log_call check_uninstall "$@"; return 0; }
install_panel() { log_call install_panel "$@"; return 0; }
install() { log_call install "$@"; return 0; }
`
	t.Run("menu option 1 invokes install_panel", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "calls.log")
		driver := stubs + scriptFunction(t, "x-ui.sh", "show_menu") + "\nshow_menu\n"
		out, exit := runInstallerDriver(t, bash, driver, "1\n", dir,
			isolatedInstallerEnv(t, filepath.Join(dir, "empty-bin"), tmpDir, "TEST_LOG="+logPath))
		if exit != 0 {
			t.Fatalf("menu exit = %d, want 0:\n%s", exit, out)
		}
		if got, want := readInstallerLog(t, logPath), "check_uninstall\ninstall_panel\n"; got != want {
			t.Fatalf("menu calls = %q, want %q\n%s", got, want, out)
		}
	})

	t.Run("x-ui install command invokes install_panel with zero args", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "calls.log")
		const marker = "\nif [[ $# -gt 0 ]]; then\n"
		start := strings.Index(source, marker)
		if start < 0 {
			t.Fatal("x-ui.sh: missing CLI dispatch block")
		}
		dispatch := source[start+1:]
		driver := stubs + "set -- install\n" + dispatch
		out, exit := runInstallerDriver(t, bash, driver, "", dir,
			isolatedInstallerEnv(t, filepath.Join(dir, "empty-bin"), tmpDir, "TEST_LOG="+logPath))
		if exit != 0 {
			t.Fatalf("CLI exit = %d, want 0:\n%s", exit, out)
		}
		if got, want := readInstallerLog(t, logPath), "check_uninstall 0\ninstall_panel 0\n"; got != want {
			t.Fatalf("CLI calls = %q, want %q\n%s", got, want, out)
		}
	})
}

func TestPostgresWriteEnvUsesExternalInstallUtility(t *testing.T) {
	bash := requireBash(t)
	fn := scriptFunction(t, "x-ui.sh", "pg_write_env")
	const dsn = "postgres://xui:secret@127.0.0.1:5432/xui?sslmode=disable"

	for _, tc := range []struct {
		name   string
		seeded bool
		seed   string
	}{
		{name: "creates directory and new environment file"},
		{
			name:   "preserves unrelated entries in existing environment file",
			seeded: true,
			seed:   "# panel settings\nOTHER_KEY='value with spaces'\nXUI_DB_TYPE=sqlite\nXUI_DB_DSN=postgres://old\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := realTempDir(t)
			binDir := filepath.Join(dir, "bin")
			tmpDir := filepath.Join(dir, "tmp")
			envDir := filepath.Join(dir, "etc", "x-ui")
			envFile := filepath.Join(envDir, "x-ui.env")
			eventLog := filepath.Join(dir, "install.log")
			panelLog := filepath.Join(dir, "panel.log")
			for _, path := range []string{binDir, tmpDir} {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.seeded {
				if err := os.MkdirAll(envDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(envFile, []byte(tc.seed), 0o644); err != nil {
					t.Fatal(err)
				}
			} else if _, err := os.Stat(envDir); !os.IsNotExist(err) {
				t.Fatalf("fixture env directory unexpectedly exists: %v", err)
			}

			writeInstallerTestExecutable(t, filepath.Join(binDir, "install"), `#!/bin/sh
set -eu
printf 'install %s\n' "$*" >> "$TEST_EVENT_LOG"
[ "$#" -eq 4 ] || { echo "unexpected install arg count: $#" >&2; exit 90; }
[ "$1" = "-d" ] && [ "$2" = "-m" ] && [ "$3" = "755" ] || { echo "unexpected install args: $*" >&2; exit 91; }
[ "$4" = "$TEST_ENV_DIR" ] || { echo "unexpected install directory: $4" >&2; exit 92; }
mkdir -p -- "$4"
chmod 0755 "$4"
`)
			writeLinuxToolShims(t, binDir)
			driver := `set -u
xui_env_file_path() { printf '%s\n' "$TEST_ENVFILE"; }
install() {
    printf 'panel install %s\n' "$*" >> "$TEST_PANEL_LOG"
    return 99
}
` + fn + "\npg_write_env \"$TEST_DSN\"\n"
			out, exit := runInstallerDriver(t, bash, driver, "", dir, isolatedInstallerEnv(t, binDir, tmpDir,
				"TEST_ENVFILE="+envFile, "TEST_ENV_DIR="+envDir, "TEST_DSN="+dsn,
				"TEST_EVENT_LOG="+eventLog, "TEST_PANEL_LOG="+panelLog,
			))
			if exit != 0 {
				t.Fatalf("pg_write_env exit = %d, want 0:\n%s", exit, out)
			}
			if got, want := readInstallerLog(t, eventLog), "install -d -m 755 "+envDir+"\n"; got != want {
				t.Errorf("external install calls = %q, want %q", got, want)
			}
			if got := readInstallerLog(t, panelLog); got != "" {
				t.Errorf("panel installer invoked: %q", got)
			}
			info, err := os.Stat(envDir)
			if err != nil || !info.IsDir() {
				t.Fatalf("env directory = %v, %v; want directory", info, err)
			}
			info, err = os.Stat(envFile)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Errorf("env file mode = %o, want 0600", got)
			}
			want := "XUI_DB_TYPE=postgres\nXUI_DB_DSN=" + dsn + "\n"
			if tc.seeded {
				want = "# panel settings\nOTHER_KEY='value with spaces'\n" + want
			}
			content, err := os.ReadFile(envFile)
			if err != nil {
				t.Fatal(err)
			}
			if string(content) != want {
				t.Errorf("env file = %q, want %q", content, want)
			}
		})
	}
}

func TestPostgresOpenSUSEInstallUsesExternalDirectoryCreation(t *testing.T) {
	bash := requireBash(t)
	baseFn := scriptFunction(t, "x-ui.sh", "pg_install_local")

	for _, tc := range []struct {
		name       string
		installErr bool
	}{
		{name: "creates PostgreSQL data directory before initdb"},
		{name: "directory creation failure prevents initdb and service setup", installErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := realTempDir(t)
			binDir := filepath.Join(dir, "bin")
			tmpDir := filepath.Join(dir, "tmp")
			dataDir := filepath.Join(dir, "var-lib-pgsql", "data")
			eventLog := filepath.Join(dir, "events.log")
			panelLog := filepath.Join(dir, "panel.log")
			for _, path := range []string{binDir, tmpDir} {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			fn := strings.NewReplacer(
				"/var/lib/postgresql", filepath.Join(dir, "var-lib-postgresql"),
				"/var/lib/postgres", filepath.Join(dir, "var-lib-postgres"),
				"/var/lib/pgsql", filepath.Join(dir, "var-lib-pgsql"),
				"/usr/pgsql", filepath.Join(dir, "usr-pgsql"),
				"/etc/init.d/postgresql", filepath.Join(dir, "etc-init-postgresql"),
			).Replace(baseFn)
			for _, raw := range []string{"/var/lib/pgsql", "/var/lib/postgres", "/usr/pgsql", "/etc/init.d/postgresql"} {
				if strings.Contains(fn, raw) {
					t.Fatalf("fixture left host PostgreSQL path %q in function", raw)
				}
			}

			writeInstallerTestExecutable(t, filepath.Join(binDir, "install"), `#!/bin/sh
set -eu
printf 'install %s\n' "$*" >> "$TEST_EVENT_LOG"
[ "$#" -eq 8 ] || { echo "unexpected install arg count: $#" >&2; exit 90; }
[ "$1" = "-d" ] && [ "$2" = "-o" ] && [ "$3" = "postgres" ] && [ "$4" = "-g" ] && [ "$5" = "postgres" ] && [ "$6" = "-m" ] && [ "$7" = "700" ] || { echo "unexpected install args: $*" >&2; exit 91; }
[ "$8" = "$TEST_PG_DATA" ] || { echo "unexpected PostgreSQL data directory: $8" >&2; exit 92; }
if [ "${TEST_INSTALL_FAIL:-0}" = "1" ]; then
    echo "install stub forced failure" >&2
    exit 23
fi
mkdir -p -- "$8"
chmod 0700 "$8"
`)

			driver := `set -u
red= green= yellow= plain=
release="opensuse-tumbleweed"
PG_TARGET_MAJOR=18
gen_random_string() { printf 'fixture%s\n' "$1"; }
pg_ensure_hba_password_auth() { printf 'hba %s\n' "$*" >> "$TEST_EVENT_LOG"; return 0; }
zypper() { printf 'zypper %s\n' "$*" >> "$TEST_EVENT_LOG"; return 0; }
systemctl() { printf 'systemctl %s\n' "$*" >> "$TEST_EVENT_LOG"; return 0; }
sleep() { printf 'sleep %s\n' "$*" >> "$TEST_EVENT_LOG"; return 0; }
sudo() {
    printf 'sudo %s\n' "$*" >> "$TEST_EVENT_LOG"
    case "$*" in
        *pg_get_userbyid*) return 0 ;;
        *"SELECT 1"*) printf '1\n'; return 0 ;;
        *"ON_ERROR_STOP=1"*) grep -q '^CREATE USER '; return $? ;;
        *"CREATE DATABASE "*) return 0 ;;
    esac
    printf 'unexpected sudo: %s\n' "$*" >&2
    return 98
}
su() {
    printf 'su %s\n' "$*" >> "$TEST_EVENT_LOG"
    if [[ "$*" == *initdb* && "$*" == *"$TEST_PG_DATA"* ]]; then
        [[ -d "$TEST_PG_DATA" ]] || { echo 'initdb before data directory exists' >&2; return 87; }
        touch "$TEST_PG_DATA/PG_VERSION"
        return 0
    fi
    printf 'unexpected su: %s\n' "$*" >&2
    return 98
}
install() {
    printf 'panel install %s\n' "$*" >> "$TEST_PANEL_LOG"
    return 99
}
` + fn + "\npg_install_local\n"
			extra := []string{
				"TEST_PG_DATA=" + dataDir,
				"TEST_EVENT_LOG=" + eventLog,
				"TEST_PANEL_LOG=" + panelLog,
			}
			if tc.installErr {
				extra = append(extra, "TEST_INSTALL_FAIL=1")
			}
			out, exit := runInstallerDriver(t, bash, driver, "", dir,
				isolatedInstallerEnv(t, binDir, tmpDir, extra...))
			events := readInstallerLog(t, eventLog)
			installLine := "install -d -o postgres -g postgres -m 700 " + dataDir
			initdbLine := "su - postgres -c initdb -D " + dataDir
			panelCalls := readInstallerLog(t, panelLog)
			if panelCalls != "" {
				t.Errorf("panel installer invoked: %q", panelCalls)
			}
			if tc.installErr {
				if exit != 1 {
					t.Fatalf("exit = %d, want 1:\n%s\nevents:\n%s", exit, out, events)
				}
				if !strings.Contains(events, installLine+"\n") {
					t.Errorf("events missing external install call %q:\n%s", installLine, events)
				}
				if strings.Contains(events, "initdb") || strings.Contains(events, "systemctl") || strings.Contains(events, "sudo ") {
					t.Errorf("directory creation failure continued to initialization:\n%s", events)
				}
				if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
					t.Errorf("PostgreSQL data directory exists after failed install: %v", err)
				}
				return
			}

			if exit != 0 {
				t.Fatalf("exit = %d, want 0:\n%s\nevents:\n%s", exit, out, events)
			}
			if !strings.Contains(out, "postgres://fixture8:fixture24@127.0.0.1:5432/xui?sslmode=disable") {
				t.Errorf("DSN output missing:\n%s", out)
			}
			installPos := strings.Index(events, installLine+"\n")
			initdbPos := strings.Index(events, initdbLine)
			if installPos < 0 || initdbPos < 0 || installPos >= initdbPos {
				t.Fatalf("external install must precede initdb; events:\n%s", events)
			}
			info, err := os.Stat(dataDir)
			if err != nil || !info.IsDir() {
				t.Fatalf("data directory = %v, %v; want directory", info, err)
			}
			if got := info.Mode().Perm(); got != 0o700 {
				t.Errorf("data directory mode = %o, want 0700", got)
			}
			if _, err := os.Stat(filepath.Join(dataDir, "PG_VERSION")); err != nil {
				t.Errorf("initdb fixture marker missing: %v", err)
			}
		})
	}
}
