package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPostgresMenuReinstall(t *testing.T) {
	bash := requireBash(t)
	var functions string
	for _, name := range []string{
		"pg_service_setting", "pg_panel_backend", "pg_check_panel_login", "pg_panel_owner_matches",
		"pg_reinstall_local", "pg_install_local", "pg_install_server_action", "migrate_to_postgres",
	} {
		functions += scriptFunction(t, "x-ui.sh", name)
	}

	const pass = "TestPanelPassword1234567"
	const dsn = "postgres://Panel123:" + pass + "@127.0.0.1:5432/xui?sslmode=disable"
	const active = "XUI_DB_TYPE=postgres\nXUI_DB_DSN=" + dsn + "\n"
	const keep = "# preserve me\nXUI_ENABLE_FAIL2BAN=true\nOTHER=$(touch executed)\n"
	for _, tc := range []struct {
		name, settings, events string
		fail                   bool
	}{
		{"healthy", active, "probe\n", false},
		{"quoted", "export XUI_DB_TYPE='pg'\nXUI_DB_DSN=\"" + dsn + "\"\n", "probe\n", false},
		{"cancel", active, "", false},
		{"stale", active, "probe\nconfirm repair\nalter\nprobe\n", false},
		{"decline", active, "probe\nconfirm repair\n", true},
		{"ownerMismatch", active, "probe\n", true},
		{"sqlError", active, "probe\nconfirm repair\nalter\n", true},
		{"stillBroken", active, "probe\nconfirm repair\nalter\nprobe\n", true},
		{"concurrentEdit", active, "probe\nconfirm repair\n", true},
		{"unavailable", active, "", true},
		{"tcpError", active, "probe\n", true},
		{"passfileError", active, "", true},
		{"badType", active + "XUI_DB_TYPE=sqlite\n", "", true},
		{"changedOwner", active, "probe\nconfirm repair\n", true},
		{"customPass", strings.Replace(active, pass, "custom", 1), "", true},
		{"external", strings.Replace(active, "127.0.0.1", "db.example", 1), "", true},
		{"otherPort", strings.Replace(active, ":5432", ":5433", 1), "", true},
		{"otherDB", strings.Replace(active, "/xui?", "/other?", 1), "", true},
		{"override", strings.Replace(active, "disable", "disable&host=db.example", 1), "", true},
		{"duplicate", active + "XUI_DB_DSN=another\n", "", true},
		{"missingDSN", "XUI_DB_TYPE=postgresql\n", "", true},
		{"migrate", active, "", true},
		{"sqliteMigration", "XUI_DB_TYPE=sqlite\n", "stop\nmigration\nstart\n", true},
		{"existingDB", "XUI_DB_TYPE=sqlite\n", "", true},
		{"lookupFailed", "", "", true},
		{"sqlite", "XUI_DB_TYPE=sqlite\n", "create role\ncreate db\n", false},
		{"fresh", "", "create role\ncreate db\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := realTempDir(t)
			file := filepath.Join(dir, "env")
			seed := tc.settings
			if seed != "" {
				seed = keep + seed
				if err := os.WriteFile(file, []byte(seed), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writeInstallerTestExecutable(t, filepath.Join(dir, "x-ui"), "#!/bin/sh\necho migration >> events\nexit 1\n")
			driver := functions + `set -u
release=debian
red='' green='' yellow='' plain=''
xui_folder=$PWD
PG_LAST_DSN=previous
xui_env_file_path() { echo "$TEST_FILE"; }
LOGI() { echo "$*"; }
LOGE() { echo "$*" >&2; }
gen_random_string() { echo "generated$1"; }
postgresql_installed() { return 0; }
confirm() {
    if [[ -e probe ]]; then
        echo 'confirm repair' >> events
        if [[ "$TEST_MODE" == concurrentEdit ]]; then echo "XUI_DB_TYPE=sqlite" > "$TEST_FILE"; fi
        if [[ "$TEST_MODE" == changedOwner ]]; then touch changed; fi
        [[ "$TEST_MODE" != decline ]]
    else
        [[ "$TEST_MODE" != cancel ]]
    fi
}
apt-get() { :; }
pg_has_debian_cluster() { return 0; }
pg_ensure_hba_password_auth() { :; }
pg_ensure_client() { :; }
sleep() { :; }
systemctl() { [[ "$1" == enable ]]; }
stop() { echo stop >> events; }
start() { echo start >> events; }
restart() { echo restart >> events; }
check_status() { return 0; }
mktemp() { [[ "$TEST_MODE" != passfileError ]] && command mktemp "$@"; }
psql() {
    echo probe >> events
    touch probe
    [[ "$*" != *"$TEST_PASS"* ]] || { echo leaked >> events; return 1; }
    [[ "$*" == *"127.0.0.1"* && "$*" == *"5432"* && "$*" == *Panel123* && "$*" == *xui* ]] || return 1
    [[ "$(cat "$PGPASSFILE")" == "127.0.0.1:5432:xui:Panel123:$TEST_PASS" ]] || return 1
    [[ "$TEST_MODE" == healthy || "$TEST_MODE" == quoted || ( -f repaired && "$TEST_MODE" != stillBroken ) ]] && return 0
    [[ "$TEST_MODE" != tcpError ]] || { echo "connection refused" >&2; return 2; }
    echo 'FATAL: password authentication failed for user "Panel123"' >&2
    return 2
}
sudo() {
    case "$*" in
        *"SELECT 1"*) [[ "$TEST_MODE" != unavailable ]] || return 1; echo 1 ;;
        *"pg_get_userbyid"*)
            if [[ "$TEST_MODE" == existingDB ]]; then echo Other; fi
            [[ "$TEST_MODE" != lookupFailed ]] ;;
        *"SELECT r.rolname"*) if [[ "$TEST_MODE" != ownerMismatch && ! -f changed ]]; then echo Panel123; fi ;;
        *"ALTER USER"*) echo unexpected-reset >> events ;;
        *"CREATE DATABASE"*) echo 'create db' >> events ;;
        *ON_ERROR_STOP*)
            read -r statement
            if [[ "$statement" == "CREATE USER "* ]]; then echo 'create role' >> events; return 0; fi
            echo alter >> events
            [[ "$statement" == "ALTER USER \"Panel123\" WITH PASSWORD '$TEST_PASS';" && "$TEST_MODE" != sqlError ]] || return 1
            touch repaired ;;
        *) return 99 ;;
    esac
}
if [[ "$TEST_MODE" == migrate || "$TEST_MODE" == sqliteMigration ]]; then
    migrate_to_postgres
else
    pg_install_server_action || exit 1
    case "$TEST_MODE" in
        fresh|sqlite) [[ "$PG_LAST_DSN" == postgres://generated8:generated24@* ]] ;;
        cancel) : ;;
        *) [[ -z "$PG_LAST_DSN" ]] ;;
    esac
fi
`
			out, exit := runInstallerDriver(t, bash, driver, "", dir, isolatedInstallerEnv(t, "", dir,
				"TEST_MODE="+tc.name, "TEST_FILE="+file, "TEST_PASS="+pass))
			if (exit != 0) != tc.fail {
				t.Errorf("exit %d, want failure %v: %s", exit, tc.fail, out)
			}
			if got := readInstallerLog(t, filepath.Join(dir, "events")); got != tc.events {
				t.Errorf("events %q, want %q", got, tc.events)
			}
			if tc.name == "concurrentEdit" {
				seed = "XUI_DB_TYPE=sqlite\n"
			}
			if got := readInstallerLog(t, file); got != seed {
				t.Errorf("env = %q, want %q", got, seed)
			}
			if _, err := os.Stat(filepath.Join(dir, "executed")); !os.IsNotExist(err) {
				t.Error("evaluated the env file")
			}
			if strings.Contains(out, pass) || (strings.Contains(out, "option 2") && strings.Contains(tc.settings, "postgres")) {
				t.Error("printed a password or suggested migration for a PostgreSQL panel")
			}
		})
	}
}
