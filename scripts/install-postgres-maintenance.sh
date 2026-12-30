#!/usr/bin/env bash
# Explicit host-administrator setup and enrollment for optional PostgreSQL maintenance.
set -euo pipefail

STATE_DIR=${XUI_PG_MAINTENANCE_STATE_DIR:-/etc/3x-ui/postgres-maintenance}
RUNNER_BIN=/usr/local/libexec/3x-ui-pg-maintenance
PANEL_BIN=/usr/local/x-ui/x-ui
UNIT_DIR=/etc/systemd/system
RUNNER_USER=xui-pg-maintenance
SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
UNIT_SRC="$SCRIPT_DIR/../deploy/postgres-maintenance"
PROVISION=false
ENABLE_TIMER=false
ENABLE_SETTING=false
SHOW_STATUS=false
UNINSTALL=false
SETUP_DIR=""

usage() {
  cat <<'EOF'
Usage: sudo scripts/install-postgres-maintenance.sh [--provision] [--enable-timer] [--enable-setting]
       sudo scripts/install-postgres-maintenance.sh --status
       sudo scripts/install-postgres-maintenance.sh --uninstall

This explicit host-administration command installs and enrolls the independent
PostgreSQL maintenance runner and its fixed systemd timer on supported
Debian/Ubuntu hosts.

  --provision       preflight the active local PostgreSQL 16-18 panel backend,
                    install missing matching pg_repack (>=1.5.3) and pgstattuple
                    from configured apt sources, apply restricted owner-mode
                    grants and minimal traversal ACLs, then enroll the runner
  --enable-timer    enable and start 3x-ui-pg-maintenance.timer after enrollment
  --enable-setting  verify a fresh runner observation for the active target and
                    enable only postgresAutoMaintenanceEnabled via the panel CLI
                    (preserves schedule and all unrelated settings)
  --status          show host setup, enrollment, timer, and runner readiness status
  --uninstall       remove units and binary after stopping the runner, preserving
                    cooldown and recovery evidence

Without --provision, this command never installs packages, extensions, roles, or
database grants, and requires XUI_PG_MAINTENANCE_DATA_DIR and pg_repack already
configured by the database administrator.
EOF
}

die() { printf 'error: %s\n' "$*" >&2; exit 1; }
log() { printf '%s\n' "$*"; }

cleanup_on_exit() {
  if [[ -n "$SETUP_DIR" ]]; then
    rm -f -- "$SETUP_DIR/panel.dsn" "$SETUP_DIR/maintain.dsn"
    rmdir -- "$SETUP_DIR" 2>/dev/null || true
  fi
}
trap cleanup_on_exit EXIT

while (($#)); do
  case "$1" in
    --provision) PROVISION=true ;;
    --enable-timer) ENABLE_TIMER=true ;;
    --enable-setting) ENABLE_SETTING=true ;;
    --status) SHOW_STATUS=true ;;
    --uninstall) UNINSTALL=true ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown argument: $1" ;;
  esac
  shift
done

if [[ "$UNINSTALL" == true && ( "$PROVISION" == true || "$ENABLE_TIMER" == true || "$ENABLE_SETTING" == true || "$SHOW_STATUS" == true ) ]]; then
  die "--uninstall cannot be combined with setup or status flags"
fi
if [[ "$SHOW_STATUS" == true && ( "$PROVISION" == true || "$ENABLE_TIMER" == true || "$ENABLE_SETTING" == true ) ]]; then
  die "--status cannot be combined with setup flags"
fi

check_host_platform() {
  [[ $(uname -s) == Linux ]] || die "only Linux Debian/Ubuntu systemd hosts are supported"
  [[ ! -f /.dockerenv && ! -f /run/.containerenv ]] || die "containers are unsupported"
  if [[ -f /run/systemd/container ]]; then
    local container_type
    container_type=$(tr -d '[:space:]' </run/systemd/container)
    case "$container_type" in
      docker|podman|lxc|lxc-libvirt|systemd-nspawn) die "containers are unsupported ($container_type)" ;;
    esac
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
}

clear_inherited_pg_env() {
  local key
  while IFS='=' read -r key _; do
    if [[ "$key" == PG* ]]; then
      unset "$key" || return 1
    fi
  done < <(env)
}

print_systemd_status() {
  local timer_enabled="not-installed" timer_active="inactive" svc_active="inactive"
  if [[ -e "$UNIT_DIR/3x-ui-pg-maintenance.timer" ]]; then
    timer_enabled=$(systemctl is-enabled 3x-ui-pg-maintenance.timer 2>/dev/null || true)
    timer_active=$(systemctl is-active 3x-ui-pg-maintenance.timer 2>/dev/null || true)
  fi
  if [[ -e "$UNIT_DIR/3x-ui-pg-maintenance.service" ]]; then
    svc_active=$(systemctl is-active 3x-ui-pg-maintenance.service 2>/dev/null || true)
  fi
  log "Timer unit: enabled=${timer_enabled:-unknown} active=${timer_active:-unknown}"
  log "Runner service: active=${svc_active:-unknown}"
}

assert_no_active_or_unresolved_maintenance() {
  if [[ -e "$UNIT_DIR/3x-ui-pg-maintenance.service" ]]; then
    local svc_state
    svc_state=$(systemctl show --property=ActiveState --value 3x-ui-pg-maintenance.service 2>/dev/null || true)
    case "$svc_state" in
      active|activating|deactivating|reloading)
        die "PostgreSQL maintenance is currently running ($svc_state); wait for it to finish before repeating setup"
        ;;
    esac
  fi
  if [[ -e "$STATE_DIR/compaction.operation" ]]; then
    die "maintenance compaction marker exists in $STATE_DIR; wait for active work or complete explicit recovery first"
  fi
  if [[ -f "$STATE_DIR/state.json" ]] &&
     grep -Eq '"recovery_required":[[:space:]]*true|"outcome":[[:space:]]*"(recovery_required|running)"' "$STATE_DIR/state.json" 2>/dev/null; then
    die "maintenance state indicates active work or unresolved recovery; resolve explicitly before repeating setup"
  fi
}

if [[ "$SHOW_STATUS" == true ]]; then
  [[ -x "$PANEL_BIN" ]] || die "installed panel binary $PANEL_BIN not found"
  clear_inherited_pg_env
  "$PANEL_BIN" pg-maint-status
  if [[ -d /run/systemd/system ]] && command -v systemctl >/dev/null 2>&1; then
    print_systemd_status
  fi
  exit 0
fi

[[ $EUID -eq 0 ]] || die "run as root"
[[ "$STATE_DIR" == /etc/3x-ui/postgres-maintenance ]] || die "systemd setup requires the default state directory"

command -v flock >/dev/null || die "flock is required"
exec 9>/run/3x-ui-pg-maintenance-setup.lock
flock -w 5 9 || die "another maintenance setup is in progress"

if [[ "$UNINSTALL" == true ]]; then
  [[ $(uname -s) == Linux ]] || die "only Linux Debian/Ubuntu systemd hosts are supported"
  [[ ! -f /.dockerenv && ! -f /run/.containerenv ]] || die "containers are unsupported"
  if [[ -f /run/systemd/container ]]; then
    container_type=$(tr -d '[:space:]' </run/systemd/container)
    case "$container_type" in
      docker|podman|lxc|lxc-libvirt|systemd-nspawn) die "containers are unsupported ($container_type)" ;;
    esac
  fi
  if [[ -e "$UNIT_DIR/3x-ui-pg-maintenance.timer" ]]; then
    systemctl disable --now 3x-ui-pg-maintenance.timer || die "could not stop the timer; state preserved"
  fi
  if [[ -e "$UNIT_DIR/3x-ui-pg-maintenance.service" ]]; then
    systemctl stop 3x-ui-pg-maintenance.service || die "could not stop maintenance; state preserved"
  fi
  if [[ -e "$STATE_DIR/compaction.operation" ]] ||
     grep -Eq '"recovery_required":[[:space:]]*true|"outcome":[[:space:]]*"(recovery_required|running)"' "$STATE_DIR/state.json" 2>/dev/null; then
    die "maintenance is stopped but recovery is unresolved; runner and evidence were preserved"
  fi
  rm -f "$UNIT_DIR/3x-ui-pg-maintenance.service" "$UNIT_DIR/3x-ui-pg-maintenance.timer"
  systemctl daemon-reload
  rm -f "$RUNNER_BIN" "$STATE_DIR/publication.in_progress"
  log "PostgreSQL maintenance uninstalled. Enrollment, cooldown and recovery evidence were preserved in $STATE_DIR."
  if [[ -e "$STATE_DIR/compaction.operation" ]]; then
    log "Resolve the retained compaction marker using the host recovery procedure before reenrolling."
  fi
  exit 0
fi

check_host_platform
command -v systemctl >/dev/null || die "systemctl is required"
command -v runuser >/dev/null || die "runuser is required"
[[ -x "$PANEL_BIN" ]] || die "installed panel binary $PANEL_BIN not found"
[[ -f "$UNIT_SRC/3x-ui-pg-maintenance.service" && -f "$UNIT_SRC/3x-ui-pg-maintenance.timer" ]] ||
  die "systemd unit templates not found under $UNIT_SRC"

# Refuse before changing packages, DB objects, or stopping the timer if maintenance is active or unresolved.
assert_no_active_or_unresolved_maintenance
clear_inherited_pg_env

SETUP_DIR=$(mktemp -d /run/3x-ui-pg-maintenance.XXXXXX)
chmod 0700 "$SETUP_DIR"
dsn_file="$SETUP_DIR/panel.dsn"
maintain_dsn_file=""
target=""
expected_enabled=false
data_dir=${XUI_PG_MAINTENANCE_DATA_DIR:-}
pg_major=0
system_id=""
pgstattuple_ready=false
acl_paths_joined=""

if [[ "$PROVISION" == true ]]; then
  [[ -z "${XUI_PG_MAINTENANCE_DSN:-}" ]] || die "unset XUI_PG_MAINTENANCE_DSN for automated provisioning"
  preflight_args=(pg-maint-setup --phase=preflight --format=kv --dsn-file="$dsn_file")
  if [[ -n "$data_dir" ]]; then
    preflight_args+=(--data-dir "$data_dir")
  fi
  log "Verifying host, active PostgreSQL target, and restricted panel role..."
  if ! preflight_kv=$("$PANEL_BIN" "${preflight_args[@]}"); then
    die "preflight failed; no host or database changes were made"
  fi
  pgstattuple_installed=false
  pgstattuple_available=false
  while IFS='=' read -r key val; do
    case "$key" in
      target) target="$val" ;;
      setting_enabled) expected_enabled="$val" ;;
      pg_major) pg_major="$val" ;;
      data_dir) data_dir="$val" ;;
      system_identifier) system_id="$val" ;;
      pgstattuple_installed) pgstattuple_installed="$val" ;;
      pgstattuple_available) pgstattuple_available="$val" ;;
      acl_path)
        if [[ -n "$val" ]]; then
          acl_paths_joined+="${acl_paths_joined:+$'\n'}${val}"
        fi
        ;;
    esac
  done <<<"$preflight_kv"
  case "$pg_major" in 16|17|18) ;; *) die "unsupported PostgreSQL major version: $pg_major" ;; esac
  [[ "$data_dir" == /* && -d "$data_dir" ]] || die "verified PostgreSQL data directory is invalid"
  [[ "$system_id" =~ ^[0-9]+$ ]] || die "verified PostgreSQL system identifier is invalid"
  [[ "$target" =~ ^[0-9]+:[0-9]+:[0-9]+$ ]] || die "missing verified PostgreSQL target"
  if [[ "$pgstattuple_installed" == true || "$pgstattuple_available" == true ]]; then
    pgstattuple_ready=true
  fi
else
  "$PANEL_BIN" pg-maint-setup --phase=config --dsn-file="$dsn_file"
  status_kv=$("$PANEL_BIN" pg-maint-status --format=kv)
  if grep -qx 'setting_enabled=true' <<<"$status_kv"; then
    expected_enabled=true
  fi
  [[ "$data_dir" == /* && -d "$data_dir" ]] || die "set XUI_PG_MAINTENANCE_DATA_DIR to the local cluster's data directory"
  if [[ -n "${XUI_PG_MAINTENANCE_DSN:-}" ]]; then
    [[ "$XUI_PG_MAINTENANCE_DSN" != *$'\n'* && "$XUI_PG_MAINTENANCE_DSN" != *$'\r'* ]] || die "configuration must contain single-line values"
    maintain_dsn_file="$SETUP_DIR/maintain.dsn"
    (
      umask 077
      printf '%s' "$XUI_PG_MAINTENANCE_DSN" >"$maintain_dsn_file"
    )
  fi
fi

# Run preparation, SQL provisioning, runner enrollment validation, and atomic bundle publication
# under one continuous host-first + exclusive PostgreSQL coordination lease.
apply_args=(
  pg-maint-setup
  --phase=apply
  --dsn-file="$dsn_file"
  --data-dir="$data_dir"
  --panel-bin="$PANEL_BIN"
  --runner-bin="$RUNNER_BIN"
  --unit-src="$UNIT_SRC"
  --unit-dir="$UNIT_DIR"
  --runner-user="$RUNNER_USER"
)
if [[ -n "$maintain_dsn_file" ]]; then
  apply_args+=(--maintain-dsn-file="$maintain_dsn_file")
fi
if [[ -n "$target" ]]; then
  apply_args+=(--expected-target="$target")
fi
if [[ -n "$system_id" ]]; then
  apply_args+=(--system-id="$system_id")
fi
if [[ "$pg_major" != "0" ]]; then
  apply_args+=(--pg-major="$pg_major")
fi
if [[ "$PROVISION" == true ]]; then
  log "Provisioning extensions, traversal ACLs, runner enrollment, and systemd bundle..."
  apply_args+=(--provision --pgstattuple-ready="$pgstattuple_ready")
  if [[ -n "$acl_paths_joined" ]]; then
    apply_args+=(--acl-paths="$acl_paths_joined")
  fi
else
  log "Validating manual enrollment and installing systemd bundle..."
fi

"$PANEL_BIN" "${apply_args[@]}" || die "maintenance setup failed"

if [[ "$ENABLE_TIMER" == true ]]; then
  systemctl enable --now 3x-ui-pg-maintenance.timer
  if [[ "$ENABLE_SETTING" != true ]]; then
    log "Enabled 3x-ui-pg-maintenance.timer; activation still requires the panel setting."
  fi
else
  if [[ "$ENABLE_SETTING" == true ]]; then
    if ! systemctl is-active --quiet 3x-ui-pg-maintenance.timer; then
      die "--enable-setting requires an active 3x-ui-pg-maintenance.timer (pass --enable-timer)"
    fi
  else
    log "Installed runner and enrollment; timer is not enabled. Run systemctl enable --now 3x-ui-pg-maintenance.timer."
  fi
fi

if [[ "$ENABLE_SETTING" == true ]]; then
  systemctl is-enabled --quiet 3x-ui-pg-maintenance.timer || die "3x-ui-pg-maintenance.timer is not enabled"
  systemctl is-active --quiet 3x-ui-pg-maintenance.timer || die "3x-ui-pg-maintenance.timer is not active"

  log "Waiting for a verified sandbox readiness observation from the systemd timer..."
  deadline=$((SECONDS + 80))
  while true; do
    status_kv=$("$PANEL_BIN" pg-maint-status --format=kv)
    if grep -qx 'recovery_required=true' <<<"$status_kv"; then
      die "runner requires recovery; inspect the journal before enabling maintenance"
    fi
    if grep -qx 'enrolled_matches_panel=true' <<<"$status_kv" &&
       grep -qx 'runner_observed_fresh=true' <<<"$status_kv"; then
      break
    fi
    if grep -qx 'last_outcome=preflight_failed' <<<"$status_kv" &&
       grep -Eq '^last_observed_utc=[1-9][0-9]{3}-' <<<"$status_kv"; then
      fail_reason=$(awk -F= '$1 == "last_reason" {print $2; exit}' <<<"$status_kv")
      die "runner sandbox readiness verification failed (${fail_reason:-preflight_failed}); inspect journalctl -u 3x-ui-pg-maintenance.service"
    fi
    ((SECONDS < deadline)) || die "timer has not recorded a healthy sandbox observation for this enrollment"
    sleep 2
  done

  log "Enabling automatic PostgreSQL maintenance setting (preserving schedule)..."
  "$PANEL_BIN" pg-maint-setup --phase=enable --dsn-file="$dsn_file" \
    --expected-target="$target" --expected-enabled="$expected_enabled" ||
    die "failed to enable postgresAutoMaintenanceEnabled"

  log ""
  "$PANEL_BIN" pg-maint-status
  print_systemd_status
  log "Automatic PostgreSQL maintenance setup is complete."
  exit 0
fi

log "Enrollment complete. Enable automatic maintenance in Panel Settings only after reviewing the documented procedure."
