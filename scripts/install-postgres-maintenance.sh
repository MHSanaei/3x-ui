#!/usr/bin/env bash
# Explicit host-administrator enrollment for optional PostgreSQL maintenance.
set -euo pipefail

STATE_DIR=/etc/3x-ui/postgres-maintenance
RUNNER_BIN=/usr/local/libexec/3x-ui-pg-maintenance
UNIT_DIR=/etc/systemd/system
PANEL_ENV=/etc/default/x-ui
SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
UNIT_SRC="$SCRIPT_DIR/../deploy/postgres-maintenance"
ENABLE_TIMER=false
UNINSTALL=false

usage() {
  cat <<'EOF'
Usage: sudo scripts/install-postgres-maintenance.sh [--enable-timer] [--uninstall]

This explicit host-administration command installs the independent PostgreSQL
maintenance runner and its fixed systemd timer on supported Debian/Ubuntu hosts.
It never installs packages, extensions, roles, or changes PostgreSQL settings.

  --enable-timer  enable and start the timer after verifying enrollment
  --uninstall     stop/disable the timer and remove runner files and state
EOF
}

die() { printf 'error: %s\n' "$*" >&2; exit 1; }
log() { printf '%s\n' "$*"; }

while (($#)); do
  case "$1" in
    --enable-timer) ENABLE_TIMER=true ;;
    --uninstall) UNINSTALL=true ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown argument: $1" ;;
  esac
  shift
done

[[ $EUID -eq 0 ]] || die "run as root"
[[ $(uname -s) == Linux ]] || die "only Linux Debian/Ubuntu systemd hosts are supported"
[[ ! -f /.dockerenv && ! -f /run/.containerenv ]] || die "containers are unsupported"
if [[ -f /run/systemd/container ]]; then
  container_type=$(tr -d '[:space:]' </run/systemd/container)
  case "$container_type" in
    docker|podman|lxc|lxc-libvirt|systemd-nspawn) die "containers are unsupported ($container_type)" ;;
  esac
fi

if [[ "$UNINSTALL" == true ]]; then
  systemctl disable --now 3x-ui-pg-maintenance.timer 2>/dev/null || true
  systemctl stop 3x-ui-pg-maintenance.service 2>/dev/null || true
  rm -f "$UNIT_DIR/3x-ui-pg-maintenance.service" "$UNIT_DIR/3x-ui-pg-maintenance.timer"
  systemctl daemon-reload
  rm -f "$RUNNER_BIN"
  rm -f "$STATE_DIR/runner.env" "$STATE_DIR/enrollment.json" "$STATE_DIR/state.json" \
    "$STATE_DIR/compaction.operation" "$STATE_DIR/.compaction.operation"*
  rm -f /var/lib/3x-ui-postgres-maintenance/backup.operation /var/lib/3x-ui-postgres-maintenance/.backup.operation*
  rmdir /var/lib/3x-ui-postgres-maintenance 2>/dev/null || true
  rmdir "$STATE_DIR" 2>/dev/null || true
  rmdir /etc/3x-ui 2>/dev/null || true
  log "PostgreSQL automatic maintenance runner uninstalled; database objects were left untouched."
  exit 0
fi

[[ -d /run/systemd/system ]] || die "systemd is required"
if [[ -r /etc/os-release ]]; then
  # shellcheck disable=SC1091
  . /etc/os-release
  case "${ID:-} ${ID_LIKE:-}" in
    *debian*|*ubuntu*) ;;
    *) die "officially supported hosts are Debian and Ubuntu with systemd" ;;
  esac
else
  die "cannot identify Debian/Ubuntu host"
fi

command -v systemctl >/dev/null || die "systemctl is required"
command -v runuser >/dev/null || die "runuser is required"
command -v pg_repack >/dev/null || die "pg_repack is not installed; provision it as the database administrator first"
[[ -x /usr/local/x-ui/x-ui ]] || die "installed panel binary /usr/local/x-ui/x-ui not found"
[[ -f "$UNIT_SRC/3x-ui-pg-maintenance.service" && -f "$UNIT_SRC/3x-ui-pg-maintenance.timer" ]] ||
  die "systemd unit templates not found under $UNIT_SRC"
id postgres >/dev/null 2>&1 || die "postgres operating-system account is required"

# Clear inherited PG* variables; runner deliberately rejects them.
while IFS='=' read -r key _; do
  [[ "$key" == PG* ]] && unset "$key"
done < <(env)

install -d -o root -g postgres -m 2770 "$STATE_DIR"
install -d -o root -g postgres -m 2770 /var/lib/3x-ui-postgres-maintenance
install -d -o root -g root -m 0755 "$(dirname "$RUNNER_BIN")"
install -m 0755 -o root -g root /usr/local/x-ui/x-ui "$RUNNER_BIN"

if [[ ! -f "$STATE_DIR/runner.env" ]]; then
  maintain_dsn=${XUI_PG_MAINTENANCE_DSN:-}
  if [[ -z "$maintain_dsn" ]]; then
    [[ -f "$PANEL_ENV" ]] || die "$PANEL_ENV is missing; pass XUI_PG_MAINTENANCE_DSN for the local superuser maintenance identity"
    pg_type="" pg_dsn=""
    while IFS= read -r line || [[ -n "$line" ]]; do
      case "$line" in
        XUI_DB_TYPE=*) pg_type=${line#XUI_DB_TYPE=} ;;
        XUI_DB_DSN=*) pg_dsn=${line#XUI_DB_DSN=} ;;
      esac
    done <"$PANEL_ENV"
    pg_type=${pg_type%\"}; pg_type=${pg_type#\"}; pg_type=${pg_type%\'}; pg_type=${pg_type#\'}
    pg_dsn=${pg_dsn%\"}; pg_dsn=${pg_dsn#\"}; pg_dsn=${pg_dsn%\'}; pg_dsn=${pg_dsn#\'}
    [[ "$pg_type" == postgres ]] || die "XUI_DB_TYPE=postgres is required in $PANEL_ENV or pass XUI_PG_MAINTENANCE_DSN"
    [[ "$pg_dsn" == postgres://* || "$pg_dsn" == postgresql://* ]] || die "XUI_DB_DSN is not a PostgreSQL URL; pass XUI_PG_MAINTENANCE_DSN"
    rest=${pg_dsn#*://}
    rest=${rest%%\?*}
    rest=${rest%%#*}
    host_path=${rest##*@}
    hostport=${host_path%%/*}
    pg_db=${host_path#*/}
    [[ "$hostport" != "$host_path" ]] || die "XUI_DB_DSN is missing a database name; pass XUI_PG_MAINTENANCE_DSN"
    case "$hostport" in
      \[*\]:*) pg_host=${hostport%%]*}; pg_host=${pg_host#\[}; pg_port=${hostport##*\]:} ;;
      \[*\]) pg_host=${hostport#\[}; pg_host=${pg_host%\]}; pg_port=5432 ;;
      *:*) pg_host=${hostport%%:*}; pg_port=${hostport##*:} ;;
      *) pg_host=$hostport; pg_port=5432 ;;
    esac
    case "$pg_host" in
      127.0.0.1|localhost|::1) ;;
      *) die "panel PostgreSQL DSN is not loopback; pass XUI_PG_MAINTENANCE_DSN for the local maintenance identity" ;;
    esac
    [[ "$pg_port" =~ ^[0-9]+$ && "$pg_port" -ge 1 && "$pg_port" -le 65535 ]] || die "panel PostgreSQL DSN port is invalid"
    [[ "$pg_db" =~ ^[A-Za-z0-9_.-]+$ ]] || die "panel PostgreSQL database name needs explicit XUI_PG_MAINTENANCE_DSN"
    # Debian/Ubuntu peer authentication lets the postgres OS account use the
    # local superuser role without storing a database password.
    maintain_dsn="postgres://postgres@/${pg_db}?host=/var/run/postgresql&port=${pg_port}&sslmode=disable"
  fi
  if [[ "$maintain_dsn" == *$'\n'* || "$maintain_dsn" == *$'\r'* ]]; then
    die "maintenance DSN must be a single line"
  fi
  pg_repack_path=$(command -v pg_repack)
  [[ -x "$pg_repack_path" ]] || die "pg_repack executable is missing"
  [[ -d "$(dirname "$pg_repack_path")" ]] || die "pg_repack path is invalid"
else
  log "Keeping existing protected $STATE_DIR/runner.env"
  maintain_dsn="" pg_repack_path=""
  while IFS= read -r line || [[ -n "$line" ]]; do
    case "$line" in
      XUI_PG_MAINTENANCE_DSN=*) maintain_dsn=${line#XUI_PG_MAINTENANCE_DSN=} ;;
      XUI_PG_MAINTENANCE_PGREPACK=*) pg_repack_path=${line#XUI_PG_MAINTENANCE_PGREPACK=} ;;
    esac
  done <"$STATE_DIR/runner.env"
  [[ -n "$maintain_dsn" && -n "$pg_repack_path" ]] || die "existing $STATE_DIR/runner.env is incomplete"
fi

# Validate prerequisites read-only and write enrollment/state as the postgres account.
(
  while IFS='=' read -r key _; do
    [[ "$key" == PG* ]] && unset "$key"
  done < <(env)
  export XUI_PG_MAINTENANCE_DSN="$maintain_dsn"
  export XUI_PG_MAINTENANCE_PGREPACK="$pg_repack_path"
  runuser -u postgres --preserve-environment -- "$RUNNER_BIN" pg-maint-enroll
)

if [[ ! -f "$STATE_DIR/runner.env" ]]; then
  tmp_env=$(mktemp "$STATE_DIR/.runner.env.XXXXXX")
  trap 'rm -f "$tmp_env"' EXIT
  umask 077
  {
    printf 'XUI_PG_MAINTENANCE_DSN=%s\n' "$maintain_dsn"
    printf 'XUI_PG_MAINTENANCE_PGREPACK=%s\n' "$pg_repack_path"
  } >"$tmp_env"
  chown root:postgres "$tmp_env"
  chmod 0640 "$tmp_env"
  mv -f "$tmp_env" "$STATE_DIR/runner.env"
  trap - EXIT
fi

install -m 0644 -o root -g root "$UNIT_SRC/3x-ui-pg-maintenance.service" "$UNIT_DIR/3x-ui-pg-maintenance.service"
install -m 0644 -o root -g root "$UNIT_SRC/3x-ui-pg-maintenance.timer" "$UNIT_DIR/3x-ui-pg-maintenance.timer"
systemctl daemon-reload

if [[ "$ENABLE_TIMER" == true ]]; then
  systemctl enable --now 3x-ui-pg-maintenance.timer
  log "Enabled 3x-ui-pg-maintenance.timer; activation still requires the panel setting."
else
  log "Installed runner and enrollment; timer is not enabled. Run systemctl enable --now 3x-ui-pg-maintenance.timer."
fi
log "Enrollment complete. Enable automatic maintenance in Panel Settings only after reviewing the documented procedure."
