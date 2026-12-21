package main

// x-ui.sh and install.sh decide whether a listen IP change worked by matching the CLI's
// exact success line, so these run the real `x-ui setting -listenIP` and the shell
// callers that read it (#7719).

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

const listenCLIHelperEnv = "XUI_TEST_LISTEN_CLI_ARGS"

// scratchDBEnv pins every CLI child to its per-test SQLite file. main() loads the
// service env file, which never overrides a variable that is already set, even empty.
var scratchDBEnv = []string{"XUI_DB_TYPE=sqlite", "XUI_DB_DSN=", "XUI_PORT="}

// TestListenIPCLIHelper is not a test: it runs main() as the real CLI when a test
// re-executes this binary with the helper variable set.
func TestListenIPCLIHelper(t *testing.T) {
	args, ok := os.LookupEnv(listenCLIHelperEnv)
	if !ok {
		t.Skip("helper process for the listen IP CLI tests")
	}
	os.Args = append([]string{"x-ui"}, strings.Split(args, "\x1f")...)
	main()
	os.Exit(0)
}

// runListenCLI runs `x-ui <args>` against dbDir and returns its stdout lines and exit code.
func runListenCLI(t *testing.T, dbDir string, args ...string) ([]string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestListenIPCLIHelper$")
	cmd.Env = append(append(os.Environ(), scratchDBEnv...), listenCLIHelperEnv+"="+strings.Join(args, "\x1f"),
		"XUI_DB_FOLDER="+dbDir, "XUI_LOG_FOLDER="+dbDir, "XUI_BIN_FOLDER="+dbDir)
	var stdout strings.Builder
	cmd.Stdout = &stdout
	err := cmd.Run()
	code := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("run %v: %v", args, err)
	}
	return strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n"), code
}

func storedListen(t *testing.T, dbDir string) string {
	t.Helper()
	lines, code := runListenCLI(t, dbDir, "setting", "-getListen")
	if code != 0 {
		t.Fatalf("-getListen exited %d: %q", code, lines)
	}
	for _, line := range lines {
		if value, ok := strings.CutPrefix(line, "listenIP:"); ok {
			return strings.TrimSpace(value)
		}
	}
	t.Fatalf("-getListen printed no listenIP line: %q", lines)
	return ""
}

func hasLine(lines []string, want string) bool {
	for _, line := range lines {
		if line == want {
			return true
		}
	}
	return false
}

func TestListenIPCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the CLI regression runs the panel binary against a scratch POSIX path")
	}
	dir := t.TempDir()
	set := func(args ...string) ([]string, int) {
		return runListenCLI(t, dir, append([]string{"setting"}, args...)...)
	}

	lines, code := set("-listenIP", "127.0.0.1")
	if code != 0 || !hasLine(lines, "listen 127.0.0.1 set successfully") {
		t.Fatalf("setting 127.0.0.1: exit %d, output %q; want the historical success line", code, lines)
	}

	if lines, code = set("-show"); code != 0 {
		t.Fatalf("-show exited %d: %q", code, lines)
	}
	if got := storedListen(t, dir); got != "127.0.0.1" {
		t.Fatalf("an omitted -listenIP changed the stored value to %q", got)
	}

	if lines, code = set("-listenIP", "not-an-ip"); code == 0 || hasLine(lines, "listen not-an-ip set successfully") {
		t.Fatalf("invalid IP: exit %d, output %q; want a nonzero exit and no success line", code, lines)
	}
	if got := storedListen(t, dir); got != "127.0.0.1" {
		t.Fatalf("a refused IP changed the stored value to %q", got)
	}

	for _, clear := range [][]string{{"-listenIP", ""}, {"-listenIP="}} {
		if lines, code = set("-listenIP", "127.0.0.1"); code != 0 {
			t.Fatalf("reset to 127.0.0.1: exit %d, output %q", code, lines)
		}
		if lines, code = set(clear...); code != 0 || !hasLine(lines, "listen  set successfully") {
			t.Fatalf("%q: exit %d, output %q; want it to clear the value", clear, code, lines)
		}
		if got := storedListen(t, dir); got != "" {
			t.Fatalf("%q left the stored value at %q", clear, got)
		}
	}
}

// fakeMenuCLI answers the reads SSH_port_forwarding makes and passes -listenIP to the
// real CLI unless TEST_LISTEN_MODE asks for a scripted failure.
const fakeMenuCLI = `#!/usr/bin/env bash
state=$TEST_LISTEN_DIR
[[ "${1:-}" == setting ]] || exit 90
case "${2:-}" in
    -show) printf 'webBasePath: /panel/\nport: 2053\n' ;;
    -getListen) printf 'listenIP: %s\n' "$TEST_LISTEN_CURRENT" ;;
    -getCert) printf 'cert: \nkey: \n' ;;
    -listenIP)
        echo "write $3" >> "$state/events"
        case "$TEST_LISTEN_MODE" in
            fail) echo 'failed to set listen IP: controlled failure' >&2; exit 1 ;;
            zero) echo 'Failed to set listen IP: controlled failure'; exit 0 ;;
            silent) exit 0 ;;
        esac
        XUI_DB_FOLDER=$TEST_LISTEN_DB XUI_LOG_FOLDER=$TEST_LISTEN_DB XUI_BIN_FOLDER=$TEST_LISTEN_DB \
            ` + listenCLIHelperEnv + `="setting"$'\x1f'"-listenIP"$'\x1f'"$3" \
            exec "$TEST_LISTEN_REAL" -test.run='^TestListenIPCLIHelper$'
        ;;
    *) echo "unexpected: $*" >&2; exit 92 ;;
esac
`

func scriptFunctions(t *testing.T, file string, names ...string) string {
	t.Helper()
	source, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var out string
	for _, name := range names {
		definition := menuBasePathFunction(string(source), name)
		if definition == "" {
			t.Fatalf("%s: function %s is missing", file, name)
		}
		out += definition
	}
	return out
}

type listenScriptRun struct {
	db     string
	output string
	events []string
	status int
}

func runListenScript(t *testing.T, body, input, mode, current string) listenScriptRun {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is required for the menu regression tests")
	}
	state, cliDir, db := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(cliDir, "x-ui"), []byte(fakeMenuCLI), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, "-c", `set -u
red= green= yellow= blue= plain=
xui_folder=$TEST_LISTEN_CLI
curl() { printf '203.0.113.7\n200'; }
restart() { echo restart >> "$TEST_LISTEN_DIR/events"; }
systemctl() { echo "systemctl $*" >> "$TEST_LISTEN_DIR/events"; }
rc-service() { echo "rc-service $*" >> "$TEST_LISTEN_DIR/events"; }
LOGE() { echo "ERROR: $*"; }
show_menu() { echo show_menu >> "$TEST_LISTEN_DIR/events"; }
before_show_menu() { :; }
`+body)
	cmd.Env = append(append(os.Environ(), scratchDBEnv...), "TEST_LISTEN_DIR="+state, "TEST_LISTEN_CLI="+cliDir,
		"TEST_LISTEN_DB="+db, "TEST_LISTEN_REAL="+os.Args[0], "TEST_LISTEN_MODE="+mode,
		"TEST_LISTEN_CURRENT="+current, "NONINTERACTIVE=0")
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	run := listenScriptRun{db: db, output: string(out)}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		run.status = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	if events, err := os.ReadFile(filepath.Join(state, "events")); err == nil {
		run.events = strings.Fields(strings.ReplaceAll(string(events), " ", "_"))
	}
	return run
}

func countEvent(events []string, want string) int {
	n := 0
	for _, e := range events {
		if e == want {
			n++
		}
	}
	return n
}

func TestMenuListenIP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("menu regressions require a POSIX environment; run under Linux or WSL")
	}
	menu := scriptFunctions(t, "x-ui.sh", "SSH_port_forwarding") + "SSH_port_forwarding\n"

	cases := []struct {
		name, input, mode, current, write string
		restarts                          int
		ok                                bool
		want, notWant                     string
	}{
		{name: "set loopback through the real CLI", input: "1\n1\n", write: "write_127.0.0.1", restarts: 1, ok: true, want: "listen IP has been set to 127.0.0.1"},
		{name: "foreign custom IP refused by the real CLI", input: "1\n2\n192.0.2.1\n", write: "write_192.0.2.1", want: "The listen IP was not set", notWant: "ssh -L"},
		{name: "set: nonzero exit", input: "1\n1\n", mode: "fail", write: "write_127.0.0.1", want: "The listen IP was not set", notWant: "ssh -L"},
		{name: "set: zero exit with an error line", input: "1\n1\n", mode: "zero", write: "write_127.0.0.1", want: "The listen IP was not set", notWant: "ssh -L"},
		{name: "set: zero exit with no success line", input: "1\n1\n", mode: "silent", write: "write_127.0.0.1", want: "The listen IP was not set", notWant: "ssh -L"},
		{name: "clear through the real CLI", input: "2\n", current: "127.0.0.1", write: "write_0.0.0.0", restarts: 1, ok: true, want: "Listen IP has been cleared"},
		{name: "clear: nonzero exit", input: "2\n", mode: "fail", current: "127.0.0.1", write: "write_0.0.0.0", want: "The listen IP was not cleared"},
		{name: "clear: zero exit with an error line", input: "2\n", mode: "zero", current: "127.0.0.1", write: "write_0.0.0.0", want: "The listen IP was not cleared"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if strings.Contains(tc.name, "foreign") && listenAddressBindable("192.0.2.1") {
				t.Skip("192.0.2.1 is bindable on this host (nonlocal bind or a TEST-NET address)")
			}
			run := runListenScript(t, menu, tc.input, tc.mode, tc.current)
			if (run.status == 0) != tc.ok {
				t.Fatalf("status %d, want success %v\n%s", run.status, tc.ok, run.output)
			}
			if countEvent(run.events, tc.write) != 1 {
				t.Fatalf("events %q, want exactly one %s", run.events, tc.write)
			}
			if got := countEvent(run.events, "restart"); got != tc.restarts {
				t.Fatalf("restarts = %d, want %d\n%s", got, tc.restarts, run.output)
			}
			if !strings.Contains(run.output, tc.want) {
				t.Fatalf("output lacks %q:\n%s", tc.want, run.output)
			}
			if tc.notWant != "" && strings.Contains(run.output, tc.notWant) {
				t.Fatalf("output has %q after a failed write:\n%s", tc.notWant, run.output)
			}
		})
	}
}

// The no-TLS installer path must not claim the panel is local-only when the write failed.
func TestInstallerLoopbackBind(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("installer regressions require a POSIX environment; run under Linux or WSL")
	}
	body := scriptFunctions(t, "install.sh", "prompt_and_setup_ssl") +
		`prompt_and_setup_ssl 2053 panel 203.0.113.7; status=$?; echo "SSL_HOST=${SSL_HOST:-}"; exit $status` + "\n"

	for _, tc := range []struct {
		mode string
		ok   bool
	}{{"", true}, {"fail", false}, {"zero", false}, {"silent", false}} {
		t.Run("mode="+tc.mode, func(t *testing.T) {
			run := runListenScript(t, body, "4\ny\n", tc.mode, "")
			if countEvent(run.events, "write_127.0.0.1") != 1 {
				t.Fatalf("events %q, want one loopback write", run.events)
			}
			claimed := strings.Contains(run.output, "Panel listen IP set to 127.0.0.1")
			restarted := countEvent(run.events, "systemctl_restart_x-ui") > 0
			if tc.ok {
				if run.status != 0 || !claimed || !restarted || !strings.Contains(run.output, "SSL_HOST=127.0.0.1") {
					t.Fatalf("success path: status %d, claimed %v, restarted %v\n%s", run.status, claimed, restarted, run.output)
				}
				return
			}
			if run.status != 2 || claimed || restarted || strings.Contains(run.output, "SSL_HOST=127.0.0.1") {
				t.Fatalf("failed write: status %d, claimed %v, restarted %v\n%s", run.status, claimed, restarted, run.output)
			}
		})
	}
}

// A configured PostgreSQL panel in the parent environment must never be what these
// tests write to: the children use their scratch SQLite file instead.
func TestListenIPTestsIgnoreConfiguredDatabase(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("menu regressions require a POSIX environment; run under Linux or WSL")
	}
	t.Setenv("XUI_DB_TYPE", "postgres")
	t.Setenv("XUI_DB_DSN", "not a valid test DSN")
	t.Setenv("XUI_PORT", "1")

	dir := t.TempDir()
	if lines, code := runListenCLI(t, dir, "setting", "-listenIP", "127.0.0.1"); code != 0 || !hasLine(lines, "listen 127.0.0.1 set successfully") {
		t.Fatalf("set: exit %d, output %q", code, lines)
	}
	if got := scratchListen(t, dir); got != "127.0.0.1" {
		t.Fatalf("scratch webListen = %q, want 127.0.0.1", got)
	}
	if lines, code := runListenCLI(t, dir, "setting", "-listenIP="); code != 0 || !hasLine(lines, "listen  set successfully") {
		t.Fatalf("clear: exit %d, output %q", code, lines)
	}
	if got := scratchListen(t, dir); got != "" {
		t.Fatalf("scratch webListen = %q after clearing, want empty", got)
	}

	menu := scriptFunctions(t, "x-ui.sh", "SSH_port_forwarding") + "SSH_port_forwarding\n"
	run := runListenScript(t, menu, "1\n1\n", "", "")
	if run.status != 0 || countEvent(run.events, "restart") != 1 {
		t.Fatalf("menu: status %d, events %q\n%s", run.status, run.events, run.output)
	}
	if got := scratchListen(t, run.db); got != "127.0.0.1" {
		t.Fatalf("menu scratch webListen = %q, want 127.0.0.1", got)
	}
}

// scratchListen reads webListen straight from the test's SQLite file.
func scratchListen(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "x-ui.db")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("scratch database: %v", err)
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	err = db.QueryRow("SELECT value FROM settings WHERE key = 'webListen'").Scan(&value)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("read webListen: %v", err)
	}
	return value
}

// A failed restart after a custom certificate is an ordinary failure (1), which the
// installer tolerates; only the loopback write may stop it with 2.
func TestInstallerCustomCertRestartFailureIsNotFatal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("installer regressions require a POSIX environment; run under Linux or WSL")
	}
	certs := t.TempDir()
	cert, key := filepath.Join(certs, "fullchain.crt"), filepath.Join(certs, "private.key")
	for _, f := range []string{cert, key} {
		if err := os.WriteFile(f, []byte("test"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	body := scriptFunctions(t, "install.sh", "prompt_and_setup_ssl") + `
systemctl() { echo "systemctl $*" >> "$TEST_LISTEN_DIR/events"; return 2; }
rc-service() { echo "rc-service $*" >> "$TEST_LISTEN_DIR/events"; return 2; }
prompt_and_setup_ssl 2053 panel 203.0.113.7; exit $?
`
	run := runListenScript(t, body, "3\npanel.example\n"+cert+"\n"+key+"\n", "", "")
	if run.status != 1 || countEvent(run.events, "systemctl_restart_x-ui") != 1 || strings.Contains(run.output, "127.0.0.1") {
		t.Fatalf("status %d, events %q, want 1 after one failed restart and no loopback diagnostic\n%s", run.status, run.events, run.output)
	}
}

// listenAddressBindable reports whether this host can bind addr, the same probe the panel uses.
func listenAddressBindable(addr string) bool {
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort(addr, "0"))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}
