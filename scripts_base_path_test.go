package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func scriptFunction(t *testing.T, script, name string) string {
	t.Helper()
	source, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut("\n"+string(source), "\n"+name+"() {\n")
	if !ok {
		t.Fatalf("%s: missing function %s", script, name)
	}
	body, _, ok = strings.Cut(body, "\n}\n")
	if !ok {
		t.Fatalf("%s: missing closing brace for %s", script, name)
	}
	return name + "() {\n" + body + "\n}\n"
}

const settingsCLIMock = `#!/bin/bash
set -eu
state=$TEST_SETTINGS_DIR
if [[ "$1" == migrate ]]; then
    printf 'migrate\n' >> "$state/lifecycle"
    if [[ "$TEST_READ_MODE" == migration_failure ]]; then exit 1; fi
    if [[ -e "$state/running" ]]; then echo 'database maintenance lock is busy' >&2; exit 1; fi
    exit 0
fi
shift
case "$1" in
    -show)
        if [[ $# -gt 1 && "$2" != -* ]]; then
            printf 'warning: ignored "%s" and any flags after it; put flags before positional arguments\n' "${*:2}"
        fi
        case "$TEST_READ_MODE" in
            failure) exit 1 ;;
            empty) exit 0 ;;
            diagnostic) echo 'get webBasePath failed, error info: database unavailable' ;;
        esac
        echo 'current panel settings as follows:'
        echo "hasDefaultCredential: $(cat "$state/default")"
        echo "port: $(cat "$state/port")"
        case "$TEST_READ_MODE" in
            missing_field) ;;
            malformed) echo 'webBasePath: not-an-absolute-path' ;;
            duplicate) printf 'webBasePath: /\nwebBasePath: /a/\n' ;;
            *)
                path=$(cat "$state/path")
                printf 'webBasePath: %s\n' "${path:-/}" ;;
        esac
        exit 0 ;;
    -getCert)
        case "$TEST_READ_MODE" in
            cert_failure) exit 1 ;;
            cert_diagnostic) printf 'get cert file failed, error info: database is locked\ncert: \nkey: \n' ;;
            ssl_failure | loopback_failure | ssl_restart* | cert_empty) echo 'cert: ' ;;
            new_database) if [[ -s "$state/writes" ]]; then echo 'cert: '; else echo 'cert: /tmp/old-database.pem'; fi ;;
            other_server) echo "cert: $state/only-on-the-old-server.pem" ;;
            *) echo "cert: $state/panel.example/fullchain.pem" ;;
        esac
        exit 0 ;;
    -getApiToken) echo 'apiToken: test-token'; exit 0 ;;
esac
printf 'write\n' >> "$state/writes"
said_port= said_user= said_path=
while [[ $# -gt 0 ]]; do
    key=$1 value=$2
    shift 2
    case "$key" in
        -webBasePath)
            said_path=1
            printf '%s\n' "$value" >> "$state/path-writes"
            [[ "$value" == /* ]] || value="/$value"
            [[ "$value" == */ ]] || value="$value/"
            printf '%s' "$value" > "$state/path" ;;
        -username) said_user=1; printf '%s' "$value" > "$state/username" ;;
        -password) said_user=1; printf '%s' "$value" > "$state/password" ;;
        -port) said_port=$value; printf '%s' "$value" > "$state/port" ;;
        *) echo "unexpected setting: $key" >&2; exit 98 ;;
    esac
done
if [[ "$(cat "$state/username")" != admin && "$(cat "$state/password")" != admin ]]; then
    echo false > "$state/default"
fi
[[ -z "$said_port" ]] || echo "Port set successfully: $said_port"
[[ -z "$said_user" ]] || echo 'Username and password updated successfully'
[[ -z "$said_path" ]] || echo 'Base URI path set successfully'
`

func requireBash(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("installer regressions require a POSIX environment; run them under WSL")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is required for the isolated installer regression tests")
	}
	return bash
}

func runScriptConfig(t *testing.T, script, path string, defaults bool, mode string, runs int, continueSetup bool) (string, string, error) {
	t.Helper()
	bash := requireBash(t)
	dir := t.TempDir()
	username, password := "custom-user", "custom-password"
	if defaults {
		username, password = "admin", "admin"
	}
	if err := os.Mkdir(filepath.Join(dir, "panel.example"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"path": path, "username": username, "password": password,
		"default": fmt.Sprint(defaults), "port": "54321", "x-ui": settingsCLIMock,
		"writes": "", "path-writes": "", "restarts": "", "lifecycle": "", "x-ui.service": "test unit", "panel.example/fullchain.pem": "certificate",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	function := "config_after_update"
	switch script {
	case "install.sh":
		function = "config_after_install"
	case "x-ui.sh":
		function = "check_config"
	}
	driver := `set -u
red= green= yellow= blue= plain=
xui_folder=$TEST_SETTINGS_DIR
xui_service=$TEST_SETTINGS_DIR
tag_version=test
script_ref=main
NONINTERACTIVE=1
release=ubuntu
if [[ "$TEST_READ_MODE" == *_openrc ]]; then release=alpine; fi
SSL_SCHEME=https
SSL_HOST=panel.example
LOGI() { printf '%s\n' "$1"; }
LOGE() { printf '%s\n' "$1"; }
# The mawk 1.3.3 of Debian 10 and Ubuntu 18.04 ends a class at its first "]".
awk() {
    local arg args=()
    for arg in "$@"; do args+=("${arg//'[[:space:]]'/'[s:pace[]]'}"); done
    command awk "${args[@]}"
}
xui_env_file_path() { echo "$TEST_SETTINGS_DIR/x-ui.env"; }
curl() {
    if [[ "$TEST_READ_MODE" == no_ip ]]; then return 7; fi
    printf '203.0.113.10\n200\n'
}
systemctl() {
    printf '%s\n' "$*" >> "$TEST_SETTINGS_DIR/restarts"
    case "$1" in
        start | restart) touch "$TEST_SETTINGS_DIR/running" ;;
        stop) rm -f "$TEST_SETTINGS_DIR/running" ;;
    esac
}
rc-service() {
    printf '%s\n' "$*" >> "$TEST_SETTINGS_DIR/restarts"
    case "$2" in
        start | restart) touch "$TEST_SETTINGS_DIR/running" ;;
        stop) rm -f "$TEST_SETTINGS_DIR/running" ;;
    esac
}
prompt_and_setup_ssl() {
    printf '%s\n' "$*" > "$TEST_SETTINGS_DIR/ssl"
    if [[ "$TEST_READ_MODE" == ssl_failure ]]; then
        printf 'ssl\n' >> "$TEST_SETTINGS_DIR/lifecycle"
        return 1
    fi
    if [[ "$TEST_READ_MODE" == loopback_failure ]]; then
        printf 'ssl\n' >> "$TEST_SETTINGS_DIR/lifecycle"
        return 2
    fi
    if [[ "$TEST_READ_MODE" == ssl_restart* ]]; then
        printf 'ssl\n' >> "$TEST_SETTINGS_DIR/lifecycle"
        if [[ $release == alpine ]]; then rc-service x-ui restart; else systemctl restart x-ui; fi
    fi
}
write_install_result() { printf '%s\n' "$@" > "$TEST_SETTINGS_DIR/result"; }
install_postgres_local() { echo 'unexpected PostgreSQL installation' >&2; exit 97; }
chown() { :; }
chmod() { :; }
[() { if [[ "${2:-}" == /etc/* ]]; then return 1; fi; builtin [ "$@"; }
_install_xui_service_unit() { printf 'unit\n' >> "$TEST_SETTINGS_DIR/lifecycle"; }
setup_fail2ban() { printf 'fail2ban\n' >> "$TEST_SETTINGS_DIR/lifecycle"; }
fail2ban_mode=install
`
	driver += scriptFunction(t, script, "gen_random_string") + scriptFunction(t, script, function)
	if script == "install.sh" {
		for _, helper := range []string{"is_port_in_use", "normalize_panel_port", "select_panel_port", "read_existing_cert"} {
			driver += scriptFunction(t, script, helper)
		}
	}
	if script == "x-ui.sh" {
		driver += scriptFunction(t, script, "ip_ssl_ipv4") + scriptFunction(t, script, "prompt_server_ipv4")
	}
	if continueSetup {
		parent := "update_x-ui"
		if script == "install.sh" {
			parent = "install_x-ui"
		}
		body := scriptFunction(t, script, parent)
		startCall := function
		if script == "update.sh" {
			startCall = `echo -e "${green}Migrating database...${plain}"`
			driver += scriptFunction(t, script, "_fail")
		}
		start := strings.Index(body, "\n    "+startCall)
		if start < 0 {
			t.Fatalf("%s: missing configuration call in %s", script, parent)
		}
		driver += "finish_setup() {" + body[start:] + "finish_setup\n"
	} else {
		driver += fmt.Sprintf("for ((i=0; i<%d; i++)); do %s || exit $?; done\n", runs, function)
	}
	// A prompt that never ends must fail the test, not hold the run until go test gives up.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "-c", driver)
	cmd.WaitDelay = time.Second
	cmd.Dir = dir
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "XUI_") && !strings.HasPrefix(value, "TEST_") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, "TEST_SETTINGS_DIR="+dir, "TEST_READ_MODE="+mode,
		"XUI_DB_TYPE=sqlite", "XUI_PANEL_PORT=41234")
	out, err := cmd.CombinedOutput()
	return dir, string(out), err
}

func readScriptState(t *testing.T, dir, name string) string {
	t.Helper()
	value, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(value)
}

func TestScriptsShowSettingsWithoutIgnoredArguments(t *testing.T) {
	for _, script := range []string{"update.sh", "x-ui.sh"} {
		t.Run(script, func(t *testing.T) {
			_, out, err := runScriptConfig(t, script, "/panel/", false, "", 1, false)
			if err != nil || !strings.Contains(out, "port: 54321\nwebBasePath: /panel/") {
				t.Fatalf("failed to display settings: %v\n%s", err, out)
			}
			if strings.Contains(out, "warning: ignored") {
				t.Errorf("unexpected CLI warning in settings output:\n%s", out)
			}
		})
	}
}

// Without a terminal, "x-ui settings" used to ask for the server's IP forever at full CPU.
func TestMenuSettingsEndWithoutInputOrServerIP(t *testing.T) {
	_, out, err := runScriptConfig(t, "x-ui.sh", "/panel/", false, "no_ip", 1, false)
	if err != nil {
		t.Fatalf("settings did not end: %v\n%.400s", err, out)
	}
	if n := strings.Count(out, "Invalid IPv4 address"); n != 0 {
		t.Errorf("rejected an answer nobody gave %d times", n)
	}
	if want := "Access URL: https://panel.example:54321/panel/"; !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
}

func TestPromptServerIPv4(t *testing.T) {
	bash := requireBash(t)
	driver := "red= plain=\nLOGE() { printf '%s\\n' \"$1\"; }\n" + scriptFunction(t, "x-ui.sh", "ip_ssl_ipv4") +
		scriptFunction(t, "x-ui.sh", "prompt_server_ipv4") +
		"caller() { local server_ip=; prompt_server_ipv4 > /dev/null; echo \"$?:$server_ip\"; }\ncaller\n"
	for _, tc := range []struct{ name, input, want string }{
		{"asks again after an invalid answer", "nope\n999.1.1.1\n 203.0.113.7 \n", "0:203.0.113.7\n"},
		{"gives up when the input ends", "nope\n", "1:\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bash, "-c", driver)
			cmd.WaitDelay = time.Second
			cmd.Stdin = strings.NewReader(tc.input)
			out, err := cmd.Output()
			if err != nil || string(out) != tc.want {
				t.Fatalf("got %q (%v), want %q", out, err, tc.want)
			}
		})
	}
}

func TestScriptConfigPreservesCustomBasePaths(t *testing.T) {
	for _, script := range []string{"install.sh", "update.sh"} {
		for _, path := range []string{"/", "", "/a/", "/ab/", "/abc/", "/mypanel/", "/failed/", "/my panel/"} {
			for _, defaults := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/path=%q/defaults=%t", script, path, defaults), func(t *testing.T) {
					dir, out, err := runScriptConfig(t, script, path, defaults, "", 2, false)
					if err != nil {
						t.Fatalf("configure twice: %v\n%s", err, out)
					}
					actualPath := readScriptState(t, dir, "path")
					initialize := path == "" || path == "/"
					if initialize {
						if !regexp.MustCompile(`^/[A-Za-z0-9]{18}/$`).MatchString(actualPath) {
							t.Errorf("initialized path = %q, want secure 18-character path", actualPath)
						}
						if n := strings.Count(readScriptState(t, dir, "path-writes"), "\n"); n != 1 {
							t.Errorf("path initialized %d times across two runs, want once", n)
						}
					} else if actualPath != path || readScriptState(t, dir, "path-writes") != "" {
						t.Errorf("custom path %q became %q; writes=%q", path, actualPath, readScriptState(t, dir, "path-writes"))
					}
					for _, field := range []string{"username", "password"} {
						actual := readScriptState(t, dir, field)
						if defaults && script == "install.sh" {
							if !regexp.MustCompile(`^[A-Za-z0-9]{10}$`).MatchString(actual) || actual == "admin" {
								t.Errorf("%s was not securely initialized: %q", field, actual)
							}
						} else {
							want := "admin"
							if !defaults {
								want = "custom-" + field
								if field == "username" {
									want = "custom-user"
								}
							}
							if actual != want {
								t.Errorf("%s = %q, want preserved %q", field, actual, want)
							}
						}
					}
					wantRestarts := ""
					if initialize && script == "update.sh" {
						wantRestarts = "restart x-ui\n"
					}
					if actual := readScriptState(t, dir, "restarts"); actual != wantRestarts {
						t.Errorf("path-related restarts = %q, want %q", actual, wantRestarts)
					}
					wantWrites := 0
					if initialize || (defaults && script == "install.sh") {
						wantWrites = 1
					}
					if n := strings.Count(readScriptState(t, dir, "writes"), "\n"); n != wantWrites {
						t.Errorf("configuration writes = %d, want %d across two runs", n, wantWrites)
					}
					wantPort := "54321"
					if initialize && defaults && script == "install.sh" {
						wantPort = "41234"
					}
					if actual := readScriptState(t, dir, "port"); actual != wantPort {
						t.Errorf("port = %q, want %q", actual, wantPort)
					}
					if !initialize {
						if _, err := os.Stat(filepath.Join(dir, "ssl")); !os.IsNotExist(err) {
							t.Errorf("configured TLS should not be reinitialized: %v", err)
						}
					}
				})
			}
		}
	}
}

func TestScriptConfigRejectsUnreadableSettings(t *testing.T) {
	for _, script := range []string{"install.sh", "update.sh"} {
		for _, mode := range []string{"failure", "empty", "missing_field", "malformed", "duplicate", "diagnostic"} {
			t.Run(script+"/"+mode, func(t *testing.T) {
				dir, out, err := runScriptConfig(t, script, "/", true, mode, 1, false)
				if err == nil || !strings.Contains(out, "Unable to read webBasePath") {
					t.Errorf("settings read should stop with an actionable error; got %v\n%s", err, out)
				}
				for name, want := range map[string]string{"path": "/", "username": "admin", "password": "admin", "writes": "", "restarts": ""} {
					if actual := readScriptState(t, dir, name); actual != want {
						t.Errorf("failed settings read changed %s to %q, want %q", name, actual, want)
					}
				}
			})
		}
	}
}

func TestScriptConfigReadFailureKeepsServiceSetup(t *testing.T) {
	for _, script := range []string{"install.sh", "update.sh"} {
		t.Run(script, func(t *testing.T) {
			dir, out, err := runScriptConfig(t, script, "/a/", true, "failure", 1, true)
			if err != nil || !strings.Contains(out, "Unable to read webBasePath") {
				t.Errorf("service setup should continue after the settings warning: %v\n%s", err, out)
			}
			wantLifecycle, wantServices := "migrate\nfail2ban\nunit\n", "daemon-reload\nenable x-ui\nstart x-ui\n"
			if script == "install.sh" {
				wantServices = "stop x-ui\ndaemon-reload\nenable x-ui\nrestart x-ui\n"
			}
			for name, want := range map[string]string{
				"path": "/a/", "username": "admin", "password": "admin", "writes": "",
				"lifecycle": wantLifecycle, "restarts": wantServices,
			} {
				if actual := readScriptState(t, dir, name); actual != want {
					t.Errorf("%s = %q, want %q", name, actual, want)
				}
			}
		})
	}
}

func TestInstallerSSLFailureKeepsServiceSetup(t *testing.T) {
	dir, out, err := runScriptConfig(t, "install.sh", "/a/", true, "ssl_failure", 1, true)
	if err != nil {
		t.Fatalf("a failed certificate must not abort the install: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "ssl")); err != nil {
		t.Fatalf("SSL setup was not attempted: %v\n%s", err, out)
	}
	for name, want := range map[string]string{
		"lifecycle": "ssl\nmigrate\nfail2ban\nunit\n", "restarts": "stop x-ui\ndaemon-reload\nenable x-ui\nrestart x-ui\n",
	} {
		if actual := readScriptState(t, dir, name); actual != want {
			t.Errorf("%s after a failed certificate = %q, want %q: the panel must still be installed and started", name, actual, want)
		}
	}
}

// #7925: a failed -getCert read as "no certificate" and replaced a working domain certificate.
func TestInstallerKeepsTLSWhenCertificateLookupFails(t *testing.T) {
	for _, panel := range []struct {
		path     string
		defaults bool
	}{{"/a/", false}, {"/", false}, {"/", true}} {
		for _, tc := range []struct {
			mode     string
			wantSSL  bool
			wantDiag bool
		}{
			{"cert_failure", false, true},
			{"cert_diagnostic", false, true},
			{"cert_empty", true, false},
			{"", false, false},
		} {
			t.Run(fmt.Sprintf("path=%q default login=%t/mode=%q", panel.path, panel.defaults, tc.mode), func(t *testing.T) {
				dir, out, err := runScriptConfig(t, "install.sh", panel.path, panel.defaults, tc.mode, 1, false)
				if err != nil {
					t.Fatalf("configuration failed: %v\n%s", err, out)
				}
				_, statErr := os.Stat(filepath.Join(dir, "ssl"))
				if gotSSL := statErr == nil; gotSSL != tc.wantSSL {
					t.Errorf("SSL setup opened = %t, want %t\n%s", gotSSL, tc.wantSSL, out)
				}
				diag := "Unable to read certificate settings; leaving TLS unchanged."
				if gotDiag := strings.Contains(out, diag); gotDiag != tc.wantDiag {
					t.Errorf("diagnostic shown = %t, want %t\n%s", gotDiag, tc.wantDiag, out)
				}
			})
		}
	}
}

// #7925: the SSL reload command restarted the panel, whose database lock then failed migrate.
func TestInstallerMigratesAfterSSLReloadStartedPanel(t *testing.T) {
	dir, out, err := runScriptConfig(t, "install.sh", "/a/", false, "ssl_restart", 1, true)
	if err != nil {
		t.Fatalf("migration must not run against the panel SSL setup restarted: %v\n%s", err, out)
	}
	for name, want := range map[string]string{
		"lifecycle": "ssl\nmigrate\nfail2ban\nunit\n",
		"restarts":  "restart x-ui\nstop x-ui\ndaemon-reload\nenable x-ui\nrestart x-ui\n",
	} {
		if actual := readScriptState(t, dir, name); actual != want {
			t.Errorf("%s = %q, want %q", name, actual, want)
		}
	}
}

// The harness has no /etc/init.d, so the install ends at the service file, after the migration.
func TestInstallerStopsOpenRCPanelBeforeMigrating(t *testing.T) {
	dir, out, err := runScriptConfig(t, "install.sh", "/a/", false, "ssl_restart_openrc", 1, true)
	if err == nil || !strings.Contains(out, "x-ui.rc is empty") {
		t.Fatalf("the install must get as far as the service file: %v\n%s", err, out)
	}
	for name, want := range map[string]string{
		"lifecycle": "ssl\nmigrate\nfail2ban\n", "restarts": "x-ui restart\nx-ui stop\n",
	} {
		if actual := readScriptState(t, dir, name); actual != want {
			t.Errorf("%s = %q, want %q", name, actual, want)
		}
	}
}

// The database is chosen after the first lookup: a new one does not hold the old certificate, and one
// of another server names a file that is not here, with which the panel would serve plain HTTP.
func TestInstallerOffersSSLForTheChosenDatabase(t *testing.T) {
	for _, mode := range []string{"new_database", "other_server"} {
		t.Run(mode, func(t *testing.T) {
			dir, out, err := runScriptConfig(t, "install.sh", "/", true, mode, 1, false)
			if err != nil {
				t.Fatalf("configuration failed: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(dir, "ssl")); err != nil {
				t.Fatalf("SSL setup was not offered: %v\n%s", err, out)
			}
		})
	}
}

// A panel that serves TLS keeps its certificate, so the summary must not send the operator to http.
func TestInstallerSummaryOfAPanelThatKeepsItsCertificate(t *testing.T) {
	for mode, want := range map[string]string{
		"":             "SSL Certificate: Enabled and configured",
		"cert_failure": "SSL Certificate: unknown",
	} {
		dir, out, err := runScriptConfig(t, "install.sh", "/", true, mode, 1, false)
		if err != nil {
			t.Fatalf("configuration failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, want) {
			t.Errorf("mode %q: summary lacks %q:\n%s", mode, want, out)
		}
		if result := readScriptState(t, dir, "result"); !strings.Contains(result, "\nhttps\n203.0.113.10\n") {
			t.Errorf("mode %q: install result = %q, want https on the server address", mode, result)
		}
	}
}

// Status 2 is the failed loopback write from prompt_and_setup_ssl: unlike a certificate
// failure (1), it must stop the install before the panel starts unrestricted.
func TestInstallerLoopbackFailureStopsServiceSetup(t *testing.T) {
	dir, out, err := runScriptConfig(t, "install.sh", "/a/", true, "loopback_failure", 1, true)
	if err == nil || !strings.Contains(out, "could not be restricted to 127.0.0.1") {
		t.Fatalf("a failed loopback write must stop the install: %v\n%s", err, out)
	}
	for name, want := range map[string]string{"lifecycle": "ssl\n", "restarts": ""} {
		if actual := readScriptState(t, dir, name); actual != want {
			t.Errorf("%s after a failed loopback write = %q, want %q: no migration, fail2ban, unit or start", name, actual, want)
		}
	}
}

func TestInstallMigrationFailurePreventsServiceStart(t *testing.T) {
	dir, out, err := runScriptConfig(t, "install.sh", "/a/", false, "migration_failure", 1, true)
	if err == nil || !strings.Contains(out, "Database migration failed") {
		t.Fatalf("migration failure should abort the update: %v\n%s", err, out)
	}
	if got := readScriptState(t, dir, "restarts"); got != "stop x-ui\n" {
		t.Fatalf("service started after a failed migration: %q", got)
	}
	if got := readScriptState(t, dir, "lifecycle"); got != "migrate\n" {
		t.Fatalf("lifecycle after failed migration: %q", got)
	}
}

func TestUpdateMigrationFailureKeepsServiceUnitForRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("updater regression requires a POSIX environment")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is required for the isolated updater regression")
	}
	for _, distro := range []struct {
		name, unit, stopped, started string
	}{
		{"ubuntu", "systemd/x-ui.service", "systemctl stop x-ui\nsystemctl disable x-ui\n", "systemctl daemon-reload\nsystemctl enable x-ui\nsystemctl start x-ui\n"},
		{"alpine", "init.d/x-ui", "rc-service x-ui stop\nrc-update del x-ui\n", "rc-update add x-ui\nrc-service x-ui start\n"},
	} {
		t.Run(distro.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, folder := range []string{"x-ui", "systemd", "init.d", "release/x-ui", "bin"} {
				if err := os.MkdirAll(filepath.Join(dir, folder), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			const binary = `#!/bin/bash
if [[ $1 == migrate ]]; then
    printf 'migrate\n' >> "$TEST_ROOT/events"
    [[ $TEST_FAIL_MIGRATION == 0 ]]
else
    printf 'test version\n'
fi
`
			for name, value := range map[string]string{
				distro.unit: "old unit\n", "x-ui/x-ui": binary, "release/x-ui/x-ui": binary,
				"release/x-ui/x-ui.sh": "#!/bin/bash\n", "release/x-ui/x-ui.service": "new unit\n",
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if distro.name == "ubuntu" {
				if err := os.Link(filepath.Join(dir, distro.unit), filepath.Join(dir, "x-ui/x-ui.service")); err != nil {
					t.Fatal(err)
				}
			}
			driver := `red= green= yellow= blue= plain=
xui_folder="$TEST_ROOT/x-ui"
xui_service="$TEST_ROOT/systemd"
release="$TEST_DISTRO"
XUI_UPDATE_TAG=test
XUI_ALLOW_UNVERIFIED_UPDATE=true
curl_cmd=(fake_curl)
require_repo_files() { :; }
load_xui_env() { :; }
setup_fail2ban() { :; }
config_after_update() { :; }
_xui_service_write_paths_dropin() { :; }
_xui_warn_unsupported_hardening() { :; }
chown() { :; }
pkill() { :; }
systemctl() { printf 'systemctl %s\n' "$*" >> "$TEST_ROOT/events"; }
rc-service() { printf 'rc-service %s\n' "$*" >> "$TEST_ROOT/events"; }
rc-update() { printf 'rc-update %s\n' "$*" >> "$TEST_ROOT/events"; }
fake_curl() {
    case "$*" in
        *.sha256) printf 404 ;;
        */x-ui.rc) printf 'new unit\n' > "$2" ;;
        *) tar -czf "$2" -C "$TEST_ROOT/release" x-ui ;;
    esac
}
`
			driver += scriptFunction(t, "update.sh", "_fail") + scriptFunction(t, "update.sh", "_install_xui_service_unit") +
				scriptFunction(t, "update.sh", "is_nonempty_regular_file") +
				scriptFunction(t, "update.sh", "is_legacy_checksum_tag") +
				scriptFunction(t, "update.sh", "verify_release_checksum") +
				scriptFunction(t, "update.sh", "_report_update_exit") +
				scriptFunction(t, "update.sh", "_write_update_status") +
				strings.NewReplacer(
					"/etc/init.d/x-ui", "$TEST_ROOT/init.d/x-ui",
					"/.dockerenv", "$TEST_ROOT/.dockerenv",
					"/run/.containerenv", "$TEST_ROOT/.containerenv",
				).Replace(scriptFunction(t, "update.sh", "require_service_unit"))
			driver += strings.NewReplacer(
				"/etc/init.d/x-ui", "$TEST_ROOT/init.d/x-ui",
				"/usr/bin/x-ui", "$TEST_ROOT/bin/x-ui",
				"/var/log/x-ui", "$TEST_ROOT/log",
			).Replace(scriptFunction(t, "update.sh", "update_x-ui"))
			driver += "xui_update_run_id=1\nxui_update_status_file=\"$TEST_ROOT/status.json\"\ntrap _report_update_exit EXIT\nupdate_x-ui\n"

			run := func(failMigration string) (string, error) {
				t.Helper()
				cmd := exec.Command(bash, "-c", driver)
				cmd.Dir = dir
				cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"), "TEST_ROOT="+dir, "TEST_DISTRO="+distro.name, "TEST_FAIL_MIGRATION="+failMigration)
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			if out, err := run("1"); err == nil || !strings.Contains(out, "Database migration failed") {
				t.Fatalf("first update should fail in migration: %v\n%s", err, out)
			}
			if unit := readScriptState(t, dir, distro.unit); unit != "old unit\n" {
				t.Fatalf("failed update changed the service unit: %q", unit)
			}
			if got := readScriptState(t, dir, "events"); got != distro.stopped+"migrate\n" {
				t.Fatalf("failed update service actions: %q", got)
			}
			if out, err := run("0"); err != nil {
				t.Fatalf("ordinary update retry failed: %v\n%s", err, out)
			}
			if unit := readScriptState(t, dir, distro.unit); unit != "new unit\n" {
				t.Fatalf("retry did not install the replacement unit: %q", unit)
			}
			if got := readScriptState(t, dir, "events"); got != strings.Repeat(distro.stopped+"migrate\n", 2)+distro.started {
				t.Fatalf("retry service actions: %q", got)
			}
		})
	}
}
