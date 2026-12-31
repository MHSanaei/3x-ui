#!/usr/bin/env bash
# Disposable-host integration test for manual enrollment and one-step root provisioning.
set -euo pipefail

[[ $EUID -eq 0 ]] || { echo "run as root" >&2; exit 1; }
[[ -d /run/systemd/system ]] || { echo "systemd is required" >&2; exit 1; }
[[ -x /usr/local/x-ui/x-ui ]] || { echo "stage the panel binary at /usr/local/x-ui/x-ui first" >&2; exit 1; }
command -v runuser >/dev/null
expected_major=${1:?pass the disposable PostgreSQL major}
fixture_port=${2:?pass the disposable PostgreSQL port}
fixture_socket=/var/run/postgresql
case "$expected_major" in 16|17|18) ;; *) exit 1 ;; esac
[[ "$fixture_port" =~ ^[0-9]+$ ]] || exit 1

pg_psql() {
  runuser -u postgres -- "/usr/lib/postgresql/$expected_major/bin/psql" -X -h "$fixture_socket" -p "$fixture_port" "$@"
}

pg_createdb() {
  runuser -u postgres -- "/usr/lib/postgresql/$expected_major/bin/createdb" -h "$fixture_socket" -p "$fixture_port" "$@"
}

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd)
STATE_DIR=/etc/3x-ui/postgres-maintenance
PREFIX=xui_maint_systemd
ROLE=${PREFIX}_role
DB=${PREFIX}_db
SUPER_ROLE=${PREFIX}_super
AUTO_ROLE=${PREFIX}_auto_role
AUTO_DB=${PREFIX}_auto_db
PASSWORD=MaintenancePass123
PANEL_ENV=/etc/default/x-ui
PANEL_ENV_BACKUP=""
data_dir=$(pg_psql -qAt -d postgres -c 'SHOW data_directory')
pg_major=$(pg_psql -qAt -d postgres -c "SELECT current_setting('server_version_num')::int / 10000")
[[ "$pg_major" == "$expected_major" ]] || { echo "fixture connected to unexpected PostgreSQL major: $pg_major" >&2; exit 1; }
[[ "$(pg_psql -qAt -d postgres -c "SELECT count(*) FROM pg_available_extensions WHERE name = 'pg_repack'")" == 1 ]] ||
  { echo "matching pg_repack extension is unavailable on the fixture cluster" >&2; exit 1; }

if [[ -f "$PANEL_ENV" ]]; then
  PANEL_ENV_BACKUP=$(mktemp)
  cp -a "$PANEL_ENV" "$PANEL_ENV_BACKUP"
fi

cleanup() {
  bash "$REPO_ROOT/scripts/install-postgres-maintenance.sh" --uninstall >/dev/null 2>&1 || true
  rm -rf "$STATE_DIR"
  for db_name in "$DB" "$AUTO_DB"; do
    pg_psql -qAt -d postgres -c "DROP DATABASE IF EXISTS \"$db_name\" WITH (FORCE)" >/dev/null 2>&1 || true
  done
  for role_name in "$ROLE" "$AUTO_ROLE" "$SUPER_ROLE"; do
    pg_psql -qAt -d postgres -c "DROP ROLE IF EXISTS \"$role_name\"" >/dev/null 2>&1 || true
  done
  if [[ -n "$PANEL_ENV_BACKUP" ]]; then
    cp -a "$PANEL_ENV_BACKUP" "$PANEL_ENV"
    rm -f "$PANEL_ENV_BACKUP"
  else
    rm -f "$PANEL_ENV"
  fi
  if command -v setfacl >/dev/null 2>&1; then
    setfacl -x u:xui-pg-maintenance "$data_dir" >/dev/null 2>&1 || true
    setfacl -x u:xui-pg-maintenance /etc/3x-ui >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

seed_bloated_tables() {
  local target_db="$1" owner_role="$2" schedule="$3"
  pg_psql -qAt -d "$target_db" -v ON_ERROR_STOP=1 <<SQL
CREATE TABLE public.settings (id bigserial PRIMARY KEY, key text NOT NULL, value text NOT NULL);
CREATE TABLE public.clients (
  id bigserial PRIMARY KEY,
  email text NOT NULL UNIQUE,
  sub_id text NOT NULL,
  uuid text NOT NULL,
  comment text NOT NULL,
  enable boolean NOT NULL DEFAULT true
) WITH (autovacuum_enabled = false, toast.autovacuum_enabled = false);
ALTER TABLE public.settings OWNER TO "$owner_role";
ALTER TABLE public.clients OWNER TO "$owner_role";
ALTER SEQUENCE public.clients_id_seq OWNER TO "$owner_role";
ALTER SEQUENCE public.settings_id_seq OWNER TO "$owner_role";
INSERT INTO public.settings(key, value) VALUES
  ('postgresAutoMaintenanceEnabled', 'false'),
  ('postgresAutoMaintenanceTime', '$schedule'),
  ('remarkModel', '-keep-systemd-setting');
INSERT INTO public.clients(email, sub_id, uuid, comment, enable)
SELECT 'client-' || i || '@example.test', 'sub-' || i,
       '00000000-0000-4000-8000-' || lpad(i::text, 12, '0'),
       (SELECT string_agg(md5(i::text || ':' || g::text), '') FROM generate_series(1, 48) AS g),
       true
FROM generate_series(1, 52000) AS i;
DELETE FROM public.clients WHERE id <= (SELECT max(id) * 95 / 100 FROM public.clients);
VACUUM (ANALYZE) public.clients;
SQL
}

snapshot_clients_metrics() {
  local target_db="$1"
  pg_psql -qAt -d "$target_db" -c "SELECT
    pg_total_relation_size('public.clients'),
    pg_relation_size('public.clients'),
    pg_indexes_size('public.clients'),
    pg_relation_filenode('public.clients'::regclass),
    COALESCE(pg_relation_filenode(c.reltoastrelid), 0),
    COALESCE((SELECT string_agg(i.indexrelid::regclass::text || '=' || pg_relation_filenode(i.indexrelid), ',' ORDER BY i.indexrelid::regclass::text)
              FROM pg_index i WHERE i.indrelid = c.oid), '')
  FROM pg_class c WHERE c.oid = 'public.clients'::regclass"
}

dump_safe_maintenance_diagnostics() {
  local label="$1" before_m="$2" after_m="$3" sched="$4"
  echo "DIAG [$label] local_time=$(date '+%Y-%m-%d %H:%M:%S %Z') schedule=$sched" >&2
  echo "DIAG [$label] before(total|heap|idx|filenode|toast_node|idx_nodes)=$before_m" >&2
  echo "DIAG [$label] after(total|heap|idx|filenode|toast_node|idx_nodes)=$after_m" >&2
  echo "DIAG [$label] compaction_marker_present=$([[ -e "$STATE_DIR/compaction.operation" ]] && echo true || echo false)" >&2
  if [[ -f "$STATE_DIR/state.json" ]]; then
    echo "DIAG [$label] state.json:" >&2
    grep -E '"(outcome|reason|last_attempt_utc|last_attempt_local_date|last_success_utc|last_observed_utc|recovery_required)"' "$STATE_DIR/state.json" >&2 || true
  fi
  journalctl -u 3x-ui-pg-maintenance.service --no-pager -n 30 >&2 || true
}

assert_no_compaction_attempt() {
  python3 - "$STATE_DIR" <<'PYTHON'
import json
from pathlib import Path
import sys

directory = Path(sys.argv[1])
try:
    state = json.loads((directory / "state.json").read_text(encoding="utf-8"))
except (OSError, ValueError):
    sys.exit("cannot read maintenance state as JSON")
if not isinstance(state, dict):
    sys.exit("maintenance state must be a JSON object")

zero_time = "0001-01-01T00:00:00Z"
for field in ("last_attempt_utc", "last_success_utc"):
    if state.get(field, zero_time) != zero_time:
        sys.exit(f"maintenance state recorded {field}")
if state.get("last_attempt_local_date", "") != "":
    sys.exit("maintenance state recorded last_attempt_local_date")

try:
    (directory / "compaction.operation").lstat()
except FileNotFoundError:
    pass
except OSError:
    sys.exit("cannot inspect the compaction marker")
else:
    sys.exit("a compaction marker exists")
PYTHON
}

wait_for_compaction() {
  local completed=false
  for _ in $(seq 1 75); do
    if grep -q '"outcome": "completed_verified"' "$STATE_DIR/state.json" 2>/dev/null; then
      completed=true
      break
    fi
    sleep 2
  done
  if [[ "$completed" != true ]]; then
    echo "systemd timer did not complete maintenance in time" >&2
    journalctl -u 3x-ui-pg-maintenance.service --no-pager -n 30 >&2 || true
    exit 1
  fi
}

# === Phase 1: Preserve existing manual low-level enrollment contract ===
id xui-pg-maintenance >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin xui-pg-maintenance
setfacl -m u:xui-pg-maintenance:--x "$data_dir"
pg_psql -qAt -d postgres -c "DROP DATABASE IF EXISTS \"$DB\" WITH (FORCE)" >/dev/null
pg_psql -qAt -d postgres -c "DROP ROLE IF EXISTS \"$ROLE\"" >/dev/null
pg_psql -qAt -d postgres -c "CREATE ROLE \"$ROLE\" LOGIN PASSWORD '$PASSWORD' NOSUPERUSER"
pg_createdb -O "$ROLE" "$DB"
pg_psql -qAt -d "$DB" -v ON_ERROR_STOP=1 <<SQL
CREATE EXTENSION pgstattuple;
CREATE EXTENSION pg_repack;
CREATE FUNCTION pg_catalog.xui_maintenance_data_directory() RETURNS text
  LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
  RETURN pg_catalog.current_setting('data_directory');
REVOKE ALL ON FUNCTION pg_catalog.xui_maintenance_data_directory() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pg_catalog.pg_control_system(), pg_catalog.xui_maintenance_data_directory(),
  public.pgstattuple_approx(regclass) TO "$ROLE";
REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA repack FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA repack TO "$ROLE";
GRANT SELECT ON repack.tables, repack.primary_keys TO "$ROLE";
GRANT EXECUTE ON FUNCTION repack.version(), repack.version_sql(), repack.oid2text(oid),
  repack.get_index_columns(oid), repack.get_order_by(oid,oid), repack.create_log_table(oid),
  repack.create_table(oid,name), repack.create_index_type(oid,oid), repack.get_create_index_type(oid,name),
  repack.get_create_trigger(oid,oid), repack.get_enable_trigger(oid), repack.get_assign(oid,text),
  repack.get_compare_pkey(oid,text), repack.get_columns_for_create_as(oid), repack.get_drop_columns(oid,text),
  repack.get_storage_param(oid), repack.get_alter_col_storage(oid), repack.repack_indexdef(oid,oid,name,bool),
  repack.repack_trigger(), repack.conflicted_triggers(oid), repack.disable_autovacuum(regclass),
  repack.repack_apply(cstring,cstring,cstring,cstring,cstring,integer), repack.repack_swap(oid),
  repack.repack_drop(oid,int), repack.get_table_and_inheritors(regclass) TO "$ROLE";
SQL
seed_bloated_tables "$DB" "$ROLE" "03:00"

cat >"$PANEL_ENV" <<EOF
XUI_DB_TYPE=postgres
XUI_DB_DSN=postgres://$ROLE:$PASSWORD@127.0.0.1:$fixture_port/$DB?sslmode=disable
EOF
phase1_before=$(snapshot_clients_metrics "$DB")
IFS='|' read -r size_before heap_before _ filenode_before toast_before idx_nodes_before <<<"$phase1_before"
[[ "$size_before" -ge 67108864 ]] || { echo "phase 1 fixture not bloated: $size_before" >&2; exit 1; }

(
  cd "$REPO_ROOT"
  XUI_PG_MAINTENANCE_DATA_DIR="$data_dir" bash scripts/install-postgres-maintenance.sh --enable-timer
)
[[ -f "$STATE_DIR/runner.env" ]] || { echo "runner.env missing" >&2; exit 1; }
[[ "$(stat -c '%a %U %G' "$STATE_DIR/runner.env")" == "640 root xui-pg-maintenance" ]] || {
  echo "runner.env permissions: $(stat -c '%a %U %G' "$STATE_DIR/runner.env")" >&2; exit 1;
}
grep -Eq "^XUI_PG_MAINTENANCE_DSN=\"?postgres://$ROLE:" "$STATE_DIR/runner.env" || {
  echo "runner did not use the restricted fixture role" >&2; exit 1;
}
[[ "$(systemctl show --property=User --value 3x-ui-pg-maintenance.service)" == xui-pg-maintenance ]] || {
  echo "runner service did not use its unprivileged OS account" >&2; exit 1;
}
systemctl is-enabled 3x-ui-pg-maintenance.timer >/dev/null
systemctl is-active 3x-ui-pg-maintenance.timer >/dev/null

systemctl start 3x-ui-pg-maintenance.service
phase1_disabled=$(snapshot_clients_metrics "$DB")
IFS='|' read -r size_disabled heap_disabled _ filenode_disabled toast_disabled idx_nodes_disabled <<<"$phase1_disabled"
if [[ "$filenode_disabled" != "$filenode_before" || "$toast_disabled" != "$toast_before" || "$idx_nodes_disabled" != "$idx_nodes_before" || "$heap_disabled" != "$heap_before" || "$size_disabled" != "$size_before" ]]; then
  dump_safe_maintenance_diagnostics "phase1-disabled" "$phase1_before" "$phase1_disabled" "03:00"
  echo "disabled run changed relation filenode or size" >&2
  exit 1
fi
grep -q '"outcome": "ready"' "$STATE_DIR/state.json" || { echo "disabled run overwrote enrollment state" >&2; exit 1; }
grep -Eq '"last_observed_utc": "[1-9][0-9]{3}-' "$STATE_DIR/state.json" || { echo "disabled timer observation missing" >&2; exit 1; }
if ! assert_no_compaction_attempt; then
  dump_safe_maintenance_diagnostics "phase1-disabled-attempt" "$phase1_before" "$phase1_disabled" "03:00"
  echo "disabled run recorded an attempt or success unexpectedly" >&2
  exit 1
fi

if [[ "$(date +%H%M)" -ge 2355 ]]; then
  sleep_until=$(( $(date -d 'tomorrow 00:00:05' +%s) ))
  while (( $(date +%s) < sleep_until )); do sleep 2; done
fi
schedule=$(date +%H:%M)
pg_psql -qAt -d "$DB" -v ON_ERROR_STOP=1 -c \
  "UPDATE public.settings SET value = 'true' WHERE key = 'postgresAutoMaintenanceEnabled'" \
  -c "UPDATE public.settings SET value = '$schedule' WHERE key = 'postgresAutoMaintenanceTime'"
wait_for_compaction
[[ "$(stat -c '%U' "$STATE_DIR/state.json")" == xui-pg-maintenance ]] || { echo "state not owned by runner" >&2; exit 1; }
[[ ! -e "$STATE_DIR/compaction.operation" ]] || { echo "compaction marker left behind" >&2; exit 1; }
phase1_after=$(snapshot_clients_metrics "$DB")
IFS='|' read -r size_after _ _ filenode_after _ _ <<<"$phase1_after"
if [[ "$filenode_after" == "$filenode_before" || "$size_after" -ge "$size_before" ]]; then
  dump_safe_maintenance_diagnostics "phase1-compaction" "$phase1_before" "$phase1_after" "$schedule"
  echo "phase 1 did not rewrite/compact clients: before=$size_before after=$size_after filenode=$filenode_before->$filenode_after" >&2
  exit 1
fi
journalctl -u 3x-ui-pg-maintenance.service --no-pager -n 20 | grep -q 'postgres maintenance: outcome=completed_verified' || {
  echo "journal missing verified outcome" >&2; exit 1;
}
echo "Phase 1 (manual enrollment) passed on PG $pg_major: before=$size_before after=$size_after"

# === Phase 2: One-step --provision --enable-timer --enable-setting workflow ===
bash "$REPO_ROOT/scripts/install-postgres-maintenance.sh" --uninstall
rm -rf "$STATE_DIR"
setfacl -x u:xui-pg-maintenance "$data_dir" >/dev/null 2>&1 || true
install -d -o root -g root -m 0700 /etc/3x-ui
setfacl -x u:xui-pg-maintenance /etc/3x-ui >/dev/null 2>&1 || true

# 2a. Legacy superuser role must be rejected before provisioning without modifying DB or settings.
pg_psql -qAt -d postgres -c "DROP DATABASE IF EXISTS \"$AUTO_DB\" WITH (FORCE)" >/dev/null
pg_psql -qAt -d postgres -c "DROP ROLE IF EXISTS \"$SUPER_ROLE\"" >/dev/null
pg_psql -qAt -d postgres -c "DROP ROLE IF EXISTS \"$AUTO_ROLE\"" >/dev/null
pg_psql -qAt -d postgres -c "CREATE ROLE \"$SUPER_ROLE\" LOGIN SUPERUSER PASSWORD '$PASSWORD'"
pg_createdb -O "$SUPER_ROLE" "$AUTO_DB"
seed_bloated_tables "$AUTO_DB" "$SUPER_ROLE" "04:30"
cat >"$PANEL_ENV" <<EOF
XUI_DB_TYPE=postgres
XUI_DB_DSN=postgres://$SUPER_ROLE:$PASSWORD@127.0.0.1:$fixture_port/$AUTO_DB?sslmode=disable
EOF
if super_err=$(bash "$REPO_ROOT/scripts/install-postgres-maintenance.sh" --provision --enable-timer --enable-setting 2>&1); then
  echo "superuser role was unexpectedly accepted" >&2
  exit 1
fi
grep -q 'privileged_role_rejected' <<<"$super_err" || { echo "missing privileged_role_rejected reason: $super_err" >&2; exit 1; }
if grep -q "$PASSWORD" <<<"$super_err"; then
  echo "superuser failure output leaked DSN password" >&2
  exit 1
fi
[[ ! -e "$STATE_DIR/enrollment.json" ]] || { echo "failed superuser setup wrote enrollment.json" >&2; exit 1; }
ext_count=$(pg_psql -qAt -d "$AUTO_DB" -c "SELECT count(*) FROM pg_extension WHERE extname IN ('pg_repack','pgstattuple')")
[[ "$ext_count" == "0" ]] || { echo "failed superuser setup installed extensions: $ext_count" >&2; exit 1; }

# 2b. Clean restricted owner without extensions, grants, or traversal ACLs (including restrictive 0700 /etc/3x-ui).
if [[ "${XUI_TEST_REMOVE_REPACK_BEFORE_PROVISION:-0}" == "1" ]]; then
  DEBIAN_FRONTEND=noninteractive apt-get remove -y -qq "postgresql-${pg_major}-repack" >/dev/null
  [[ ! -x "/usr/lib/postgresql/${pg_major}/bin/pg_repack" ]] || { echo "failed to remove pg_repack before provision test" >&2; exit 1; }
fi
pg_psql -qAt -d postgres -c "DROP DATABASE IF EXISTS \"$AUTO_DB\" WITH (FORCE)" >/dev/null
pg_psql -qAt -d postgres -c "DROP ROLE IF EXISTS \"$SUPER_ROLE\"" >/dev/null
pg_psql -qAt -d postgres -c "CREATE ROLE \"$AUTO_ROLE\" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD '$PASSWORD'"
pg_createdb -O "$AUTO_ROLE" "$AUTO_DB"
custom_sched=$(date -d '+3 hours' +%H:%M)
seed_bloated_tables "$AUTO_DB" "$AUTO_ROLE" "$custom_sched"
cat >"$PANEL_ENV" <<EOF
XUI_DB_TYPE=postgres
XUI_DB_DSN=postgres://$AUTO_ROLE:$PASSWORD@127.0.0.1:$fixture_port/$AUTO_DB?sslmode=disable
EOF
auto_before=$(snapshot_clients_metrics "$AUTO_DB")
IFS='|' read -r auto_size_before auto_heap_before _ auto_filenode_before auto_toast_before auto_idx_nodes_before <<<"$auto_before"
[[ "$auto_size_before" -ge 67108864 ]] || { echo "phase 2 fixture not bloated: $auto_size_before" >&2; exit 1; }

setup_out=$(bash "$REPO_ROOT/scripts/install-postgres-maintenance.sh" --provision --enable-timer --enable-setting)
if grep -q "$PASSWORD" <<<"$setup_out"; then
  echo "setup output leaked DSN password" >&2
  exit 1
fi
auto_after_setup=$(snapshot_clients_metrics "$AUTO_DB")
IFS='|' read -r auto_size_after_setup auto_heap_after_setup _ auto_filenode_after_setup auto_toast_after_setup auto_idx_nodes_after_setup <<<"$auto_after_setup"
if [[ "$auto_filenode_after_setup" != "$auto_filenode_before" || "$auto_toast_after_setup" != "$auto_toast_before" || "$auto_idx_nodes_after_setup" != "$auto_idx_nodes_before" || "$auto_heap_after_setup" != "$auto_heap_before" || "$auto_size_after_setup" != "$auto_size_before" ]]; then
  dump_safe_maintenance_diagnostics "phase2-after-setup" "$auto_before" "$auto_after_setup" "$custom_sched"
  echo "one-step setup altered clients filenode or size unexpectedly" >&2
  exit 1
fi
if ! assert_no_compaction_attempt; then
  dump_safe_maintenance_diagnostics "phase2-attempt-check" "$auto_before" "$auto_after_setup" "$custom_sched"
  echo "one-step setup recorded an unexpected compaction attempt or marker" >&2
  exit 1
fi

enabled_val=$(pg_psql -qAt -d "$AUTO_DB" -c "SELECT value FROM public.settings WHERE key = 'postgresAutoMaintenanceEnabled'")
sched_val=$(pg_psql -qAt -d "$AUTO_DB" -c "SELECT value FROM public.settings WHERE key = 'postgresAutoMaintenanceTime'")
remark_val=$(pg_psql -qAt -d "$AUTO_DB" -c "SELECT value FROM public.settings WHERE key = 'remarkModel'")
[[ "$enabled_val" == "true" ]] || { echo "setting not enabled: $enabled_val" >&2; exit 1; }
[[ "$sched_val" == "$custom_sched" ]] || { echo "custom schedule altered: got=$sched_val want=$custom_sched" >&2; exit 1; }
[[ "$remark_val" == "-keep-systemd-setting" ]] || { echo "unrelated setting altered: $remark_val" >&2; exit 1; }

status_kv=$(/usr/local/x-ui/x-ui pg-maint-status --format=kv)
grep -qx 'panel_status=ready' <<<"$status_kv" || { printf 'expected panel_status=ready, got:\n%s\n' "$status_kv" >&2; exit 1; }
grep -qx 'runner_observed_fresh=true' <<<"$status_kv" || { printf 'expected fresh runner observation, got:\n%s\n' "$status_kv" >&2; exit 1; }

# 2c. Repeat one-step setup is idempotent and preserves schedule, filenode, and fresh readiness.
bash "$REPO_ROOT/scripts/install-postgres-maintenance.sh" --provision --enable-timer --enable-setting >/dev/null
sched_val_repeat=$(pg_psql -qAt -d "$AUTO_DB" -c "SELECT value FROM public.settings WHERE key = 'postgresAutoMaintenanceTime'")
[[ "$sched_val_repeat" == "$custom_sched" ]] || { echo "repeat setup altered schedule: $sched_val_repeat" >&2; exit 1; }
auto_pre_compact=$(snapshot_clients_metrics "$AUTO_DB")
IFS='|' read -r pre_compact_size _ _ pre_compact_filenode _ _ <<<"$auto_pre_compact"
if [[ "$pre_compact_filenode" != "$auto_filenode_before" ]]; then
  dump_safe_maintenance_diagnostics "phase2-repeat-setup" "$auto_before" "$auto_pre_compact" "$custom_sched"
  echo "repeat setup rewrote public.clients unexpectedly" >&2
  exit 1
fi

if ! assert_no_compaction_attempt; then
  dump_safe_maintenance_diagnostics "phase2-repeat-attempt-check" "$auto_before" "$auto_pre_compact" "$custom_sched"
  echo "repeat setup recorded an unexpected compaction attempt or marker" >&2
  exit 1
fi

# 2d. Positive control: trigger scheduled compaction on the next minute via the active systemd timer.
if [[ "$(date +%H%M)" -ge 2355 ]]; then
  sleep_until=$(( $(date -d 'tomorrow 00:00:05' +%s) ))
  while (( $(date +%s) < sleep_until )); do sleep 2; done
fi
now_sched=$(date +%H:%M)
pg_psql -qAt -d "$AUTO_DB" -v ON_ERROR_STOP=1 -c \
  "UPDATE public.settings SET value = '$now_sched' WHERE key = 'postgresAutoMaintenanceTime'"
wait_for_compaction
auto_after_compact=$(snapshot_clients_metrics "$AUTO_DB")
IFS='|' read -r auto_size_after _ _ auto_filenode_after _ _ <<<"$auto_after_compact"
if [[ "$auto_filenode_after" == "$pre_compact_filenode" || "$auto_size_after" -ge "$pre_compact_size" ]]; then
  dump_safe_maintenance_diagnostics "phase2-compaction" "$auto_pre_compact" "$auto_after_compact" "$now_sched"
  echo "phase 2 did not rewrite/compact clients: before=$pre_compact_size after=$auto_size_after filenode=$pre_compact_filenode->$auto_filenode_after" >&2
  exit 1
fi

echo "systemd PostgreSQL maintenance test passed on PG $pg_major: phase1=($size_before->$size_after) phase2=($auto_size_before->$auto_size_after)"
