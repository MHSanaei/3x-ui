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
  rm -f /usr/local/libexec/3x-ui-pg-maintenance
}
trap cleanup EXIT

runuser -u postgres -- psql -qAt -d postgres -c "DROP DATABASE IF EXISTS \"$DB\" WITH (FORCE)" >/dev/null
runuser -u postgres -- psql -qAt -d postgres -c "DROP ROLE IF EXISTS \"$ROLE\"" >/dev/null
runuser -u postgres -- psql -qAt -d postgres -c "CREATE ROLE \"$ROLE\" LOGIN PASSWORD '$PASSWORD' NOSUPERUSER"
runuser -u postgres -- createdb -O "$ROLE" "$DB"
runuser -u postgres -- psql -qAt -d "$DB" -v ON_ERROR_STOP=1 <<SQL
CREATE EXTENSION pgstattuple;
CREATE EXTENSION pg_repack;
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
  bash scripts/install-postgres-maintenance.sh --enable-timer
)
[[ -f "$STATE_DIR/runner.env" ]] || { echo "runner.env missing" >&2; exit 1; }
[[ "$(stat -c '%a %U %G' "$STATE_DIR/runner.env")" == "640 root postgres" ]] || {
  echo "runner.env permissions: $(stat -c '%a %U %G' "$STATE_DIR/runner.env")" >&2; exit 1;
}
if grep -q "$PASSWORD" "$STATE_DIR/runner.env"; then
  echo "panel password leaked into runner.env" >&2
  exit 1
fi
grep -q 'host=/var/run/postgresql' "$STATE_DIR/runner.env" || {
  echo "runner did not derive the local peer socket DSN" >&2; exit 1;
}
systemctl is-enabled 3x-ui-pg-maintenance.timer >/dev/null
systemctl is-active 3x-ui-pg-maintenance.timer >/dev/null

# Disabled activation: a manual service run must not execute or alter the table.
systemctl start 3x-ui-pg-maintenance.service
size_disabled=$(runuser -u postgres -- psql -qAt -d "$DB" -c "SELECT pg_total_relation_size('public.clients')")
[[ "$size_disabled" == "$size_before" ]] || { echo "disabled run changed relation size" >&2; exit 1; }
grep -q '"outcome": "ready"' "$STATE_DIR/state.json" || { echo "disabled run changed state" >&2; exit 1; }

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
[[ "$(stat -c '%U' "$STATE_DIR/state.json")" == postgres ]] || { echo "state not owned by postgres" >&2; exit 1; }
[[ ! -e "$STATE_DIR/compaction.operation" ]] || { echo "compaction marker left behind" >&2; exit 1; }
size_after=$(runuser -u postgres -- psql -qAt -d "$DB" -c "SELECT pg_total_relation_size('public.clients')")
[[ "$size_after" -lt "$size_before" ]] || { echo "timer run did not compact clients: before=$size_before after=$size_after" >&2; exit 1; }
journalctl -u 3x-ui-pg-maintenance.service --no-pager -n 20 | grep -q 'postgres maintenance: outcome=completed_verified' || {
  echo "journal is missing the verified outcome" >&2
  journalctl -u 3x-ui-pg-maintenance.service --no-pager -n 30 >&2
  exit 1
}
echo "systemd PostgreSQL maintenance test passed: before=$size_before after=$size_after schedule=$schedule"
