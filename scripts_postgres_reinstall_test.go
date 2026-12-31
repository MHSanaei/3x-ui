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
		"pg_password_rejected", "pg_create_panel_database", "pg_offer_panel_start", "pg_reinstall_local", "pg_install_local", "pg_install_server_action", "pg_write_env", "migrate_to_postgres",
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
		{"stopped", active, "probe\nserver start\nprobe\n", false},
		{"notInstalled", active, "probe\nserver start\nserver setup\nprobe\n", false},
		{"panelDown", active, "probe\nserver start\nprobe\nconfirm start\nreset-failed\nrestart\n", false},
		{"stale", active, "probe\nprobe\nconfirm repair\nalter\nprobe\n", false},
		{"translated", active, "probe\nprobe\nconfirm repair\nalter\nprobe\n", false},
		{"decline", active, "probe\nprobe\nconfirm repair\n", true},
		{"ownerMismatch", active, "probe\nprobe\n", true},
		{"sqlError", active, "probe\nprobe\nconfirm repair\nalter\n", true},
		{"stillBroken", active, "probe\nprobe\nconfirm repair\nalter\nprobe\n", true},
		{"concurrentDSN", active, "probe\nprobe\nconfirm repair\n", true},
		{"concurrentEdit", active, "probe\nprobe\nconfirm repair\n", true},
		{"unavailable", active, "probe\nserver start\nserver setup\n", true},
		{"tcpError", active, "probe\nprobe\npassword rule\nprobe\n", true},
		{"identAuth", active, "probe\nprobe\npassword rule\nprobe\n", false},
		{"tooManyClients", active, "probe\nprobe\npassword rule\nprobe\n", true},
		{"emptyServer", active, "probe\nconfirm create\ncreate role\ncreate db\nprobe\n", false},
		{"emptyServerDeclined", active, "probe\nconfirm create\n", true},
		{"databaseGone", active, "probe\nconfirm create\ncreate db\nprobe\n", false},
		{"underscoreUser", strings.Replace(active, "Panel123", "xui_admin", 1), "probe\n", false},
		{"badType", active + "XUI_DB_TYPE=sqlite\n", "", true},
		{"changedOwner", active, "probe\nprobe\nconfirm repair\n", true},
		{"customPass", strings.Replace(active, pass, "custom", 1), "", true},
		{"external", strings.Replace(active, "127.0.0.1", "db.example", 1), "", true},
		{"otherPort", strings.Replace(active, ":5432", ":5433", 1), "", true},
		{"otherDB", strings.Replace(active, "/xui?", "/other?", 1), "", true},
		{"override", strings.Replace(active, "disable", "disable&host=db.example", 1), "", true},
		{"duplicate", active + "XUI_DB_DSN=another\n", "", true},
		{"typeFromEnvironment", "", "", true},
		{"missingDSN", "XUI_DB_TYPE=postgresql\n", "", true},
		{"migrate", active, "", true},
		{"sqliteMigration", "XUI_DB_TYPE=sqlite\n", "stop\nmigration\nstart\n", true},
		{"unwritable", "XUI_DB_TYPE=sqlite\n", "stop\nmigration\nstart\n", true},
		{"existingDB", "XUI_DB_TYPE=sqlite\n", "server setup\nconfirm new password\nalter\n", false},
		{"existingDBDeclined", "XUI_DB_TYPE=sqlite\n", "server setup\nconfirm new password\n", true},
		{"existingDBSuperuser", "XUI_DB_TYPE=sqlite\n", "server setup\n", true},
		{"existingDBNoLogin", "XUI_DB_TYPE=sqlite\n", "server setup\n", true},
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
			writeInstallerTestExecutable(t, filepath.Join(dir, "x-ui"), "#!/bin/sh\necho migration >> events\n[ \"$TEST_MODE\" = unwritable ]\n")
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
    elif [[ "$1" == *"Start it now"* ]]; then
        echo 'confirm start' >> events
    elif [[ "$1" == *"Create it empty"* ]]; then
        echo 'confirm create' >> events
        [[ "$TEST_MODE" != emptyServerDeclined ]]
    elif [[ "$1" == *"value saved"* ]]; then
        echo 'confirm repair' >> events
        if [[ "$TEST_MODE" == concurrentEdit ]]; then echo "XUI_DB_TYPE=sqlite" > "$TEST_FILE"; fi
        if [[ "$TEST_MODE" == concurrentDSN ]]; then echo "XUI_DB_TYPE=postgres" > "$TEST_FILE"; fi
        if [[ "$TEST_MODE" == changedOwner ]]; then touch changed; fi
        [[ "$TEST_MODE" != decline ]]
    else
        [[ "$TEST_MODE" != cancel ]]
    fi
}
apt-get() { :; }
pg_has_debian_cluster() { return 0; }
pg_ensure_hba_password_auth() { [[ "$TEST_MODE" == fresh || "$TEST_MODE" == sqlite || "$TEST_MODE" == existingDB ]] || echo 'password rule' >> events; touch rule; }
pg_ensure_client() { :; }
sleep() { :; }
systemctl() {
    if [[ "$1" == reset-failed ]]; then echo reset-failed >> events; return 0; fi
    echo 'server setup' >> events; touch started; [[ "$1" == enable ]]
}
postgresql_start() {
    echo 'server start' >> events
    [[ "$TEST_MODE" == notInstalled || "$TEST_MODE" == unavailable ]] || touch started
}
pg_port_open() {
    case "$TEST_MODE" in stopped | panelDown | notInstalled | unavailable) [[ -e started ]] ;; esac
}
stop() { echo stop >> events; }
start() { echo start >> events; }
restart() { echo restart >> events; }
check_status() { [[ "$TEST_MODE" != panelDown ]]; }
psql() {
    [[ "$*" != *"$TEST_PASS"* ]] || { echo leaked >> events; return 1; }
    [[ "$*" == *"127.0.0.1"* && "$*" == *"5432"* && "$*" == *"$TEST_USER"* && "$*" == *xui* ]] || return 1
    local given=${PGPASSWORD:-} source='' rejected='FATAL: password authentication failed for user "Panel123"'
    # Like libpq, which names the file a rejected password came from.
    if [[ -z "$given" ]]; then
        given=$(cat "$PGPASSFILE") && given=${given#127.0.0.1:5432:xui:Panel123:}
        [[ -z "$given" ]] || source="password retrieved from file \"$PGPASSFILE\""
    fi
    [[ "$TEST_MODE" != translated ]] || rejected='ВАЖНО: пользователь "Panel123" не прошёл проверку подлинности (по паролю)'
    case "$given" in
        "$TEST_PASS") echo probe >> events ;;
        "") [[ "$TEST_MODE" == identAuth || "$TEST_MODE" == tcpError || "$TEST_MODE" == tooManyClients ]] || rejected='fe_sendauth: no password supplied' ;;
        generated24) ;;
        *) echo "unexpected password" >> events ;;
    esac
    if [[ "$given" == "$TEST_PASS" ]]; then
        case "$TEST_MODE" in
            healthy | quoted | underscoreUser) return 0 ;;
            identAuth) [[ ! -e rule ]] || return 0; rejected='FATAL: Ident authentication failed for user "Panel123"' ;;
            emptyServer | databaseGone) [[ ! -e created ]] || return 0 ;;
            stopped | panelDown | notInstalled) [[ ! -e started ]] || { echo 'WARNING: database "xui" has a collation version mismatch' >&2; return 0; } ;;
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
        *"SELECT datname"*) [[ "$TEST_MODE" == emptyServer* || "$TEST_MODE" == databaseGone ]] || echo xui ;;
        *"SELECT rolname"*) [[ "$TEST_MODE" != databaseGone ]] || echo Panel123 ;;
        *"SELECT 1"*) [[ "$TEST_MODE" != unavailable ]] || return 1; echo 1 ;;
        *"pg_get_userbyid"*)
            if [[ "$TEST_MODE" == existingDB* ]]; then echo Panel123; fi
            [[ "$TEST_MODE" != lookupFailed ]] ;;
        *"SELECT r.rolname"*)
            if [[ "$TEST_MODE" == ownerMismatch || -f changed ]]; then echo other; return 0; fi
            [[ "$TEST_MODE" == existingDBSuperuser && "$*" == *"AND NOT r.rolsuper"* ]] && return 0
            [[ "$TEST_MODE" == existingDBNoLogin && "$*" == *"AND r.rolcanlogin"* ]] && return 0
            echo Panel123 ;;
        *"ALTER USER"*) echo unexpected-reset >> events ;;
        *"CREATE DATABASE"*)
            [[ "$TEST_MODE" == fresh || "$TEST_MODE" == sqlite || "$*" == *'"xui" OWNER "Panel123"'* ]] || return 1
            echo 'create db' >> events; touch created ;;
        *ON_ERROR_STOP*)
            read -r statement
            if [[ "$statement" == "CREATE USER "* ]]; then
                [[ "$TEST_MODE" != emptyServer || "$statement" == "CREATE USER \"Panel123\" WITH PASSWORD '$TEST_PASS';" ]] || return 1
                echo 'create role' >> events; return 0
            fi
            echo alter >> events
            local new=$TEST_PASS
            if [[ "$TEST_MODE" == existingDB ]]; then new=generated24; fi
            [[ "$statement" == "ALTER USER \"Panel123\" WITH PASSWORD '$new';" && "$TEST_MODE" != sqlError ]] || return 1
            touch repaired ;;
        *) return 99 ;;
    esac
}
[[ "$TEST_MODE" != unwritable ]] || mv() { return 1; }
if [[ "$TEST_MODE" == migrate || "$TEST_MODE" == sqliteMigration || "$TEST_MODE" == unwritable ]]; then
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
			user := "Panel123"
			if tc.name == "underscoreUser" {
				user = "xui_admin"
			}
			var extra []string
			if tc.name == "typeFromEnvironment" {
				extra = append(extra, "XUI_DB_TYPE=postgres")
			}
			out, exit := runInstallerDriver(t, bash, driver, "", dir, isolatedInstallerEnv(t, "", dir,
				append(extra, "TEST_MODE="+tc.name, "TEST_FILE="+file, "TEST_PASS="+pass, "TEST_USER="+user)...))
			if (exit != 0) != tc.fail {
				t.Errorf("exit %d, want failure %v: %s", exit, tc.fail, out)
			}
			if got := readInstallerLog(t, filepath.Join(dir, "events")); got != tc.events {
				t.Errorf("events %q, want %q", got, tc.events)
			}
			switch tc.name {
			case "concurrentEdit":
				seed = "XUI_DB_TYPE=sqlite\n"
			case "concurrentDSN":
				seed = "XUI_DB_TYPE=postgres\n"
			}
			if got := readInstallerLog(t, file); got != seed {
				t.Errorf("env = %q, want %q", got, seed)
			}
			if left, _ := filepath.Glob(file + ".*"); len(left) > 0 {
				t.Errorf("left %v behind", left)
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

func TestPostgresMenuLeavesOneDatabaseSetting(t *testing.T) {
	bash := requireBash(t)
	dir := realTempDir(t)
	file := filepath.Join(dir, "env")
	seed := "XUI_PORT=2053\nexport XUI_DB_TYPE=sqlite\n  XUI_DB_DSN = 'old'\n# XUI_DB_TYPE=note\nXUI_DB_TYPE=sqlite\n"
	if err := os.WriteFile(file, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	driver := scriptFunction(t, "x-ui.sh", "pg_write_env") +
		"xui_env_file_path() { echo \"$TEST_FILE\"; }\npg_write_env 'postgres://new'\n"
	if out, exit := runInstallerDriver(t, bash, driver, "", dir, isolatedInstallerEnv(t, "", dir, "TEST_FILE="+file)); exit != 0 {
		t.Fatalf("exit %d: %s", exit, out)
	}
	want := "XUI_PORT=2053\n# XUI_DB_TYPE=note\nXUI_DB_TYPE=postgres\nXUI_DB_DSN=postgres://new\n"
	if got := readInstallerLog(t, file); got != want {
		t.Errorf("env = %q, want %q", got, want)
	}
}
