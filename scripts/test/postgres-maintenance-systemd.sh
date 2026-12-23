#!/usr/bin/env bash
# Disposable-host integration test for the explicit systemd enrollment path.
set -euo pipefail

[[ $EUID -eq 0 ]] || { echo "run as root" >&2; exit 1; }
[[ -d /run/systemd/system ]] || { echo "systemd is required" >&2; exit 1; }
[[ -x /usr/local/x-ui/x-ui ]] || { echo "stage the panel binary at /usr/local/x-ui/x-ui first" >&2; exit 1; }
command -v pg_repack >/dev/null
command -v runuser >/dev/null

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd)
STATE_DIR=/etc/3x-ui/postgres-maintenance
PREFIX=xui_maint_systemd
ROLE=${PREFIX}_role
DB=${PREFIX}_db
PASSWORD=MaintenancePass123
PANEL_ENV=/etc/default/x-ui
PANEL_ENV_BACKUP=""
id xui-pg-maintenance >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin xui-pg-maintenance
data_dir=$(runuser -u postgres -- psql -qAt -d postgres -c 'SHOW data_directory')
setfacl -m u:xui-pg-maintenance:--x "$data_dir"
if [[ -f "$PANEL_ENV" ]]; then
  PANEL_ENV_BACKUP=$(mktemp)
  cp -a "$PANEL_ENV" "$PANEL_ENV_BACKUP"
fi

cleanup() {
  bash "$REPO_ROOT/scripts/install-postgres-maintenance.sh" --uninstall >/dev/null 2>&1 || true
  runuser -u postgres -- psql -qAt -d postgres -c "DROP DATABASE IF EXISTS \"$DB\" WITH (FORCE)" >/dev/null 2>&1 || true
  runuser -u postgres -- psql -qAt -d postgres -c "DROP ROLE IF EXISTS \"$ROLE\"" >/dev/null 2>&1 || true
  if [[ -n "$PANEL_ENV_BACKUP" ]]; then
    cp -a "$PANEL_ENV_BACKUP" "$PANEL_ENV"
    rm -f "$PANEL_ENV_BACKUP"
  else
    rm -f "$PANEL_ENV"
  fi
  setfacl -x u:xui-pg-maintenance "$data_dir" || true
}
trap cleanup EXIT

runuser -u postgres -- psql -qAt -d postgres -c "DROP DATABASE IF EXISTS \"$DB\" WITH (FORCE)" >/dev/null
runuser -u postgres -- psql -qAt -d postgres -c "DROP ROLE IF EXISTS \"$ROLE\"" >/dev/null
runuser -u postgres -- psql -qAt -d postgres -c "CREATE ROLE \"$ROLE\" LOGIN PASSWORD '$PASSWORD' NOSUPERUSER"
runuser -u postgres -- createdb -O "$ROLE" "$DB"
runuser -u postgres -- psql -qAt -d "$DB" -v ON_ERROR_STOP=1 <<SQL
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
CREATE TABLE public.settings (id bigserial PRIMARY KEY, key text NOT NULL, value text NOT NULL);
CREATE TABLE public.clients (
  id bigserial PRIMARY KEY,
  email text NOT NULL UNIQUE,
  sub_id text NOT NULL,
  uuid text NOT NULL,
  comment text NOT NULL,
  enable boolean NOT NULL DEFAULT true
);
ALTER TABLE public.settings OWNER TO "$ROLE";
ALTER TABLE public.clients OWNER TO "$ROLE";
ALTER SEQUENCE public.clients_id_seq OWNER TO "$ROLE";
ALTER SEQUENCE public.settings_id_seq OWNER TO "$ROLE";
INSERT INTO public.settings(key, value) VALUES
  ('postgresAutoMaintenanceEnabled', 'false'),
  ('postgresAutoMaintenanceTime', '03:00');
INSERT INTO public.clients(email, sub_id, uuid, comment, enable)
SELECT 'client-' || i || '@example.test', 'sub-' || i,
       '00000000-0000-4000-8000-' || lpad(i::text, 12, '0'),
       (SELECT string_agg(md5(i::text || ':' || g::text), '') FROM generate_series(1, 48) AS g),
       true
FROM generate_series(1, 52000) AS i;
DELETE FROM public.clients WHERE id <= (SELECT max(id) * 95 / 100 FROM public.clients);
VACUUM (ANALYZE) public.clients;
SQL

cat >"$PANEL_ENV" <<EOF
XUI_DB_TYPE=postgres
XUI_DB_DSN=postgres://$ROLE:$PASSWORD@127.0.0.1:5432/$DB?sslmode=disable
EOF

size_before=$(runuser -u postgres -- psql -qAt -d "$DB" -c "SELECT pg_total_relation_size('public.clients')")
[[ "$size_before" -ge 67108864 ]] || { echo "fixture not bloated: $size_before" >&2; exit 1; }

(
  cd "$REPO_ROOT"
  XUI_PG_MAINTENANCE_DATA_DIR="$data_dir" bash scripts/install-postgres-maintenance.sh --enable-timer
)
[[ -f "$STATE_DIR/runner.env" ]] || { echo "runner.env missing" >&2; exit 1; }
[[ "$(stat -c '%a %U %G' "$STATE_DIR/runner.env")" == "640 root xui-pg-maintenance" ]] || {
  echo "runner.env permissions: $(stat -c '%a %U %G' "$STATE_DIR/runner.env")" >&2; exit 1;
}
grep -q "^XUI_PG_MAINTENANCE_DSN=postgres://$ROLE:" "$STATE_DIR/runner.env" || {
  echo "runner did not use the restricted fixture role" >&2
  exit 1
}
[[ "$(systemctl show --property=User --value 3x-ui-pg-maintenance.service)" == xui-pg-maintenance ]] || {
  echo "runner service did not use its unprivileged OS account" >&2
  exit 1
}
systemctl is-enabled 3x-ui-pg-maintenance.timer >/dev/null
systemctl is-active 3x-ui-pg-maintenance.timer >/dev/null

# Disabled activation: a manual service run must not execute or alter the table.
systemctl start 3x-ui-pg-maintenance.service
size_disabled=$(runuser -u postgres -- psql -qAt -d "$DB" -c "SELECT pg_total_relation_size('public.clients')")
[[ "$size_disabled" == "$size_before" ]] || { echo "disabled run changed relation size" >&2; exit 1; }
grep -q '"outcome": "ready"' "$STATE_DIR/state.json" || { echo "disabled run overwrote enrollment state" >&2; exit 1; }
grep -Eq '"last_observed_utc": "[1-9][0-9]{3}-' "$STATE_DIR/state.json" || { echo "disabled timer observation missing" >&2; exit 1; }

if [[ "$(date +%H%M)" -ge 2355 ]]; then
  echo "waiting for local date rollover before scheduling the timer..."
  sleep_until=$(( $(date -d 'tomorrow 00:00:05' +%s) ))
  while (( $(date +%s) < sleep_until )); do sleep 2; done
fi
schedule=$(date +%H:%M)
runuser -u postgres -- psql -qAt -d "$DB" -v ON_ERROR_STOP=1 -c \
  "UPDATE public.settings SET value = 'true' WHERE key = 'postgresAutoMaintenanceEnabled'" \
  -c "UPDATE public.settings SET value = '$schedule' WHERE key = 'postgresAutoMaintenanceTime'"

completed=false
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
[[ "$(stat -c '%U' "$STATE_DIR/state.json")" == xui-pg-maintenance ]] || { echo "state not owned by postgres" >&2; exit 1; }
[[ ! -e "$STATE_DIR/compaction.operation" ]] || { echo "compaction marker left behind" >&2; exit 1; }
size_after=$(runuser -u postgres -- psql -qAt -d "$DB" -c "SELECT pg_total_relation_size('public.clients')")
[[ "$size_after" -lt "$size_before" ]] || { echo "timer run did not compact clients: before=$size_before after=$size_after" >&2; exit 1; }
journalctl -u 3x-ui-pg-maintenance.service --no-pager -n 20 | grep -q 'postgres maintenance: outcome=completed_verified' || {
  echo "journal is missing the verified outcome" >&2
  journalctl -u 3x-ui-pg-maintenance.service --no-pager -n 30 >&2
  exit 1
}
echo "systemd PostgreSQL maintenance test passed: before=$size_before after=$size_after schedule=$schedule"
