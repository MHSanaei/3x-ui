#!/usr/bin/env bash
# Explicit host-administrator enrollment for optional PostgreSQL maintenance.
set -euo pipefail

STATE_DIR=/etc/3x-ui/postgres-maintenance
RUNNER_BIN=/usr/local/libexec/3x-ui-pg-maintenance
UNIT_DIR=/etc/systemd/system
PANEL_ENV=/etc/default/x-ui
RUNNER_USER=xui-pg-maintenance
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
  --uninstall     remove units and binary after stopping the runner, preserving recovery evidence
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
  if [[ -e "$UNIT_DIR/3x-ui-pg-maintenance.timer" ]]; then
    systemctl disable --now 3x-ui-pg-maintenance.timer || die "could not stop the timer; state preserved"
  fi
  if [[ -e "$UNIT_DIR/3x-ui-pg-maintenance.service" ]]; then
    systemctl stop 3x-ui-pg-maintenance.service || die "could not stop maintenance; state preserved"
  fi
  if [[ -e "$STATE_DIR/compaction.operation" ]] ||
     grep -Eq '"recovery_required": true|"outcome": "running"' "$STATE_DIR/state.json" 2>/dev/null; then
    die "maintenance is stopped but recovery is unresolved; runner and evidence were preserved"
  fi
  rm -f "$UNIT_DIR/3x-ui-pg-maintenance.service" "$UNIT_DIR/3x-ui-pg-maintenance.timer"
  systemctl daemon-reload
  rm -f "$RUNNER_BIN"
  log "PostgreSQL maintenance uninstalled. Enrollment, cooldown and recovery evidence were preserved in $STATE_DIR."
  if [[ -e "$STATE_DIR/compaction.operation" ]]; then
    log "Resolve the retained compaction marker using the host recovery procedure before reenrolling."
  fi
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
id "$RUNNER_USER" >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "$RUNNER_USER"
if [[ -e "$UNIT_DIR/3x-ui-pg-maintenance.timer" ]]; then
  systemctl stop 3x-ui-pg-maintenance.timer || die "could not stop the previous timer"
fi
if [[ -e "$UNIT_DIR/3x-ui-pg-maintenance.service" ]]; then
  systemctl stop 3x-ui-pg-maintenance.service || die "could not stop the previous maintenance runner"
fi

# Clear inherited PG* variables; runner deliberately rejects them.
while IFS='=' read -r key _; do
  [[ "$key" == PG* ]] && unset "$key"
done < <(env)

install -d -o root -g "$RUNNER_USER" -m 2770 "$STATE_DIR"
install -d -o root -g root -m 0755 "$(dirname "$RUNNER_BIN")"
install -m 0755 -o root -g root /usr/local/x-ui/x-ui "$RUNNER_BIN"

panel_dsn=""
if [[ -r "$PANEL_ENV" ]]; then
  while IFS= read -r line || [[ -n "$line" ]]; do
    case "$line" in
      XUI_DB_DSN=*) panel_dsn=${line#XUI_DB_DSN=} ;;
    esac
  done <"$PANEL_ENV"
  panel_dsn=${panel_dsn%\"}; panel_dsn=${panel_dsn#\"}; panel_dsn=${panel_dsn%\'}; panel_dsn=${panel_dsn#\'}
fi
maintain_dsn=${XUI_PG_MAINTENANCE_DSN:-$panel_dsn}
data_dir=${XUI_PG_MAINTENANCE_DATA_DIR:-}
[[ -n "$maintain_dsn" ]] || die "provide the panel's restricted PostgreSQL DSN"
[[ "$data_dir" == /* && -d "$data_dir" ]] || die "set XUI_PG_MAINTENANCE_DATA_DIR to the local cluster's data directory"
[[ "$maintain_dsn$data_dir" != *$'\n'* && "$maintain_dsn$data_dir" != *$'\r'* ]] || die "configuration must contain single-line values"
pg_repack_path=$(command -v pg_repack)
read -r pg_major <"$data_dir/PG_VERSION" || die "cannot read the configured cluster version"
case "$pg_major" in 16|17|18) ;; *) die "unsupported PostgreSQL major version" ;; esac
control="/usr/lib/postgresql/$pg_major/bin/pg_controldata"
[[ -x "$control" ]] || die "install the matching PostgreSQL tools"
system_id=$(LC_ALL=C "$control" "$data_dir" | awk -F ': *' '/^Database system identifier:/ {print $2}')
[[ "$system_id" =~ ^[0-9]+$ ]] || die "cannot identify the configured data directory"
(
  export XUI_PG_MAINTENANCE_DSN="$maintain_dsn"
  export XUI_PG_MAINTENANCE_PGREPACK="$pg_repack_path"
  export XUI_PG_MAINTENANCE_DATA_DIR="$data_dir"
  export XUI_PG_MAINTENANCE_PANEL_DSN="$panel_dsn"
  export XUI_PG_MAINTENANCE_SYSTEM_IDENTIFIER="$system_id"
  runuser -u "$RUNNER_USER" --preserve-environment -- "$RUNNER_BIN" pg-maint-enroll
)

tmp_env=$(mktemp "$STATE_DIR/.runner.env.XXXXXX")
trap 'rm -f "$tmp_env"' EXIT
umask 077
{
  printf 'XUI_PG_MAINTENANCE_DSN=%s\n' "$maintain_dsn"
  printf 'XUI_PG_MAINTENANCE_PGREPACK=%s\n' "$pg_repack_path"
  printf 'XUI_PG_MAINTENANCE_DATA_DIR=%s\n' "$data_dir"
} >"$tmp_env"
chown root:"$RUNNER_USER" "$tmp_env"
chmod 0640 "$tmp_env"
mv -f "$tmp_env" "$STATE_DIR/runner.env"
trap - EXIT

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
