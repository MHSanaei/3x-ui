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
		"pg_password_rejected", "pg_reinstall_local", "pg_install_local", "pg_install_server_action", "migrate_to_postgres",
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
		{"stopped", active, "probe\nserver setup\nprobe\n", false},
		{"stale", active, "probe\nserver setup\nprobe\nconfirm repair\nalter\nprobe\n", false},
		{"translated", active, "probe\nserver setup\nprobe\nconfirm repair\nalter\nprobe\n", false},
		{"decline", active, "probe\nserver setup\nprobe\nconfirm repair\n", true},
		{"ownerMismatch", active, "probe\nserver setup\nprobe\n", true},
		{"sqlError", active, "probe\nserver setup\nprobe\nconfirm repair\nalter\n", true},
		{"stillBroken", active, "probe\nserver setup\nprobe\nconfirm repair\nalter\nprobe\n", true},
		{"concurrentEdit", active, "probe\nserver setup\nprobe\nconfirm repair\n", true},
		{"unavailable", active, "probe\nserver setup\n", true},
		{"tcpError", active, "probe\nserver setup\nprobe\n", true},
		{"identAuth", active, "probe\nserver setup\nprobe\n", true},
		{"tooManyClients", active, "probe\nserver setup\nprobe\n", true},
		{"badType", active + "XUI_DB_TYPE=sqlite\n", "", true},
		{"changedOwner", active, "probe\nserver setup\nprobe\nconfirm repair\n", true},
		{"customPass", strings.Replace(active, pass, "custom", 1), "", true},
		{"external", strings.Replace(active, "127.0.0.1", "db.example", 1), "", true},
		{"otherPort", strings.Replace(active, ":5432", ":5433", 1), "", true},
		{"otherDB", strings.Replace(active, "/xui?", "/other?", 1), "", true},
		{"override", strings.Replace(active, "disable", "disable&host=db.example", 1), "", true},
		{"duplicate", active + "XUI_DB_DSN=another\n", "", true},
		{"missingDSN", "XUI_DB_TYPE=postgresql\n", "", true},
		{"migrate", active, "", true},
		{"sqliteMigration", "XUI_DB_TYPE=sqlite\n", "stop\nmigration\nstart\n", true},
		{"existingDB", "XUI_DB_TYPE=sqlite\n", "server setup\nconfirm new password\nalter\n", false},
		{"existingDBDeclined", "XUI_DB_TYPE=sqlite\n", "server setup\nconfirm new password\n", true},
		{"existingDBSuperuser", "XUI_DB_TYPE=sqlite\n", "server setup\n", true},
		{"lookupFailed", "", "server setup\n", true},
		{"sqlite", "XUI_DB_TYPE=sqlite\n", "server setup\ncreate role\ncreate db\n", false},
		{"fresh", "", "server setup\ncreate role\ncreate db\n", false},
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
    if [[ "$1" == *"new password"* ]]; then
        echo 'confirm new password' >> events
        [[ "$TEST_MODE" != existingDBDeclined ]]
    elif [[ "$1" == *"value saved"* ]]; then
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
systemctl() { echo 'server setup' >> events; touch started; [[ "$1" == enable ]]; }
stop() { echo stop >> events; }
start() { echo start >> events; }
restart() { echo restart >> events; }
check_status() { return 0; }
psql() {
    [[ "$*" != *"$TEST_PASS"* ]] || { echo leaked >> events; return 1; }
    [[ "$*" == *"127.0.0.1"* && "$*" == *"5432"* && "$*" == *Panel123* && "$*" == *xui* ]] || return 1
    local given=${PGPASSWORD:-} source='' rejected='FATAL: password authentication failed for user "Panel123"'
    # Like libpq, which names the file a rejected password came from.
    if [[ -z "$given" ]]; then
        given=$(cat "$PGPASSFILE") && given=${given#127.0.0.1:5432:xui:Panel123:}
        [[ -z "$given" ]] || source="password retrieved from file \"$PGPASSFILE\""
    fi
    [[ "$TEST_MODE" != translated ]] || rejected='ВАЖНО: пользователь "Panel123" не прошёл проверку подлинности (по паролю)'
    case "$given" in
        "$TEST_PASS") echo probe >> events ;;
        "") [[ "$TEST_MODE" == identAuth ]] || rejected='fe_sendauth: no password supplied' ;;
        generated24) ;;
        *) echo "unexpected password" >> events ;;
    esac
    if [[ "$given" == "$TEST_PASS" ]]; then
        case "$TEST_MODE" in
            healthy | quoted) return 0 ;;
            stopped) [[ ! -e started ]] || return 0 ;;
            tcpError) rejected='connection refused' ;;
            tooManyClients) rejected='FATAL: sorry, too many clients already' ;;
            stillBroken) ;;
            *) [[ ! -e repaired ]] || return 0 ;;
        esac
    fi
    echo "$rejected${source:+$'\n'$source}" >&2
    return 2
}
sudo() {
    case "$*" in
        *"SELECT 1"*) [[ "$TEST_MODE" != unavailable ]] || return 1; echo 1 ;;
        *"pg_get_userbyid"*)
            if [[ "$TEST_MODE" == existingDB* ]]; then echo Panel123; fi
            [[ "$TEST_MODE" != lookupFailed ]] ;;
        *"SELECT r.rolname"*) if [[ "$TEST_MODE" != ownerMismatch && "$TEST_MODE" != existingDBSuperuser && ! -f changed ]]; then echo Panel123; fi ;;
        *"ALTER USER"*) echo unexpected-reset >> events ;;
        *"CREATE DATABASE"*) echo 'create db' >> events ;;
        *ON_ERROR_STOP*)
            read -r statement
            if [[ "$statement" == "CREATE USER "* ]]; then echo 'create role' >> events; return 0; fi
            echo alter >> events
            local new=$TEST_PASS
            if [[ "$TEST_MODE" == existingDB ]]; then new=generated24; fi
            [[ "$statement" == "ALTER USER \"Panel123\" WITH PASSWORD '$new';" && "$TEST_MODE" != sqlError ]] || return 1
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
        existingDB) [[ "$PG_LAST_DSN" == postgres://Panel123:generated24@* ]] ;;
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
