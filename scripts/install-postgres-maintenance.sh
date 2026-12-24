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
APT_UPDATED=false
TMP_ENV=""
SETUP_DIR=""
PREV_TIMER_ACTIVE=false
TIMER_STOPPED_BY_US=false
PUBLISHING_BUNDLE=false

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
  local rc=$?
  if [[ "$SHOW_STATUS" != true && "$UNINSTALL" != true && -n "${staged_runner:-}" ]]; then
    rm -f -- "$staged_runner"
  fi
  if [[ -n "$TMP_ENV" ]]; then
    rm -f "$TMP_ENV"
  fi
  if [[ -n "$SETUP_DIR" ]]; then
    rm -f -- "$SETUP_DIR/panel.dsn"
    rmdir -- "$SETUP_DIR"
  fi
  if [[ $rc -ne 0 && "$TIMER_STOPPED_BY_US" == true && "$PREV_TIMER_ACTIVE" == true && "$PUBLISHING_BUNDLE" == false && -f "$STATE_DIR/enrollment.json" ]]; then
    systemctl start 3x-ui-pg-maintenance.timer >/dev/null 2>&1 || true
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

systemd_env_value() {
  local value="$2"
  value=${value//\\/\\\\}
  value=${value//\"/\\\"}
  printf '%s="%s"\n' "$1" "$value"
}

ensure_apt_updated() {
  if [[ "$APT_UPDATED" != true ]]; then
    command -v apt-get >/dev/null || die "apt-get is required to install missing packages"
    log "Refreshing configured apt package lists..."
    DEBIAN_FRONTEND=noninteractive apt-get update -qq || die "apt-get update failed"
    APT_UPDATED=true
  fi
}

safe_apt_install_no_upgrade() {
  local pkg="$1" sim_out
  ensure_apt_updated
  if ! sim_out=$(LC_ALL=C DEBIAN_FRONTEND=noninteractive apt-get install -s --no-remove --no-upgrade --no-install-recommends "$pkg" 2>&1); then
    die "cannot safely install $pkg without upgrades or side effects: $sim_out"
  fi
  if grep -Eq '^(Remv |Inst [^ ]+ \[)' <<<"$sim_out"; then
    die "refusing to install $pkg because apt would upgrade or remove existing packages"
  fi
  log "Installing $pkg from configured apt sources..."
  LC_ALL=C DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-remove --no-upgrade --no-install-recommends "$pkg" ||
    die "failed to install $pkg"
}

pg_repack_binary_version() {
  local bin="$1" out
  [[ -x "$bin" ]] || return 1
  out=$(env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin LANG=C LC_ALL=C "$bin" --version 2>/dev/null || true)
  if [[ "$out" =~ pg_repack[[:space:]]+([0-9]+(\.[0-9]+)+) ]]; then
    printf '%s' "${BASH_REMATCH[1]}"
    return 0
  fi
  return 1
}

ensure_pg_repack_package() {
  local major="$1"
  local bin="/usr/lib/postgresql/${major}/bin/pg_repack"
  local ctrl="/usr/share/postgresql/${major}/extension/pg_repack.control"
  local have_ver=""
  if [[ -x "$bin" && -f "$ctrl" ]] && have_ver=$(pg_repack_binary_version "$bin"); then
    if dpkg --compare-versions "$have_ver" ge "1.5.3"; then
      return 0
    fi
    die "installed pg_repack for PostgreSQL $major is version $have_ver, below supported minimum 1.5.3; upgrade postgresql-${major}-repack from a supported repository (such as PGDG) first"
  fi
  local pkg="postgresql-${major}-repack"
  ensure_apt_updated
  local candidate upstream_ver
  candidate=$(LC_ALL=C apt-cache policy "$pkg" 2>/dev/null | awk '/Candidate:/ {print $2; exit}')
  if [[ -z "$candidate" || "$candidate" == "(none)" ]]; then
    die "$pkg (>= 1.5.3) is not available in configured apt sources; configure the official PostgreSQL (PGDG) repository first"
  fi
  upstream_ver=${candidate#*:}
  upstream_ver=${upstream_ver%%-*}
  upstream_ver=${upstream_ver%%+*}
  if ! dpkg --compare-versions "$upstream_ver" ge "1.5.3"; then
    die "configured apt sources only offer $pkg $candidate (< 1.5.3); configure the official PostgreSQL (PGDG) repository to provide >= 1.5.3"
  fi
  safe_apt_install_no_upgrade "$pkg"
  [[ -x "$bin" && -f "$ctrl" ]] || die "$pkg installed but $bin or $ctrl is missing"
  have_ver=$(pg_repack_binary_version "$bin") || die "could not read installed pg_repack version"
  dpkg --compare-versions "$have_ver" ge "1.5.3" || die "installed pg_repack version $have_ver is below supported minimum 1.5.3"
}

ensure_pgstattuple_package() {
  local major="$1"
  local ctrl="/usr/share/postgresql/${major}/extension/pgstattuple.control"
  if [[ -f "$ctrl" ]]; then
    return 0
  fi
  local pkg="postgresql-contrib-${major}" candidate
  ensure_apt_updated
  candidate=$(LC_ALL=C apt-cache policy "$pkg" 2>/dev/null | awk '/Candidate:/ {print $2; exit}')
  if [[ -n "$candidate" && "$candidate" != "(none)" ]]; then
    safe_apt_install_no_upgrade "$pkg"
    [[ ! -f "$ctrl" ]] || return 0
  fi
  die "pgstattuple extension control file ($ctrl) is unavailable for PostgreSQL $major; install the matching contrib package from configured apt sources"
}

ensure_traverse_acl_for_path() {
  local target="$1"
  [[ "$target" == /* && -d "$target" ]] || die "cannot apply traversal ACL to non-directory path: $target"
  local real_target
  real_target=$(readlink -f -- "$target") || die "cannot resolve path: $target"
  [[ -d "$real_target" ]] || die "resolved path is not a directory: $real_target"

  local current="" part
  local IFS='/'
  read -r -a parts <<<"${real_target#/}"
  for part in "${parts[@]}"; do
    [[ -n "$part" ]] || continue
    current="${current}/${part}"
    if ! runuser -u "$RUNNER_USER" -- test -x "$current" 2>/dev/null; then
      if ! command -v setfacl >/dev/null 2>&1; then
        safe_apt_install_no_upgrade acl
      fi
      local access_acl group_bits
      access_acl=$(getfacl -cp -- "$current") || die "cannot inspect traversal ACL on $current"
      if grep -q "^user:${RUNNER_USER}:" <<<"$access_acl"; then
        die "existing runner ACL on $current does not permit traversal; adjust it explicitly"
      fi
      if grep -q '^mask::' <<<"$access_acl"; then
        grep -Eq '^mask::..x' <<<"$access_acl" ||
          die "ACL mask on $current blocks traversal; changing it could broaden other permissions"
        setfacl -n -m "u:${RUNNER_USER}:--x" "$current"
      else
        group_bits=$(awk -F: '$1 == "group" && $2 == "" {print $3; exit}' <<<"$access_acl")
        [[ "$group_bits" =~ ^[r-][w-][x-]$ ]] || die "cannot read group permissions on $current"
        setfacl -n -m "u:${RUNNER_USER}:--x,m::${group_bits:0:2}x" "$current"
      fi ||
        die "failed to apply minimal traversal ACL (--x) on $current for $RUNNER_USER"
      runuser -u "$RUNNER_USER" -- test -x "$current" 2>/dev/null ||
        die "$RUNNER_USER still cannot traverse $current after applying ACL"
    fi
  done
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
  rm -f "$RUNNER_BIN"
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
dsn_file="$SETUP_DIR/panel.dsn"
panel_dsn=""
maintain_dsn=""
target=""
expected_enabled=false
data_dir=${XUI_PG_MAINTENANCE_DATA_DIR:-}
pg_repack_path=""
pg_major=""
system_id=""
declare -a acl_paths=()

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
      acl_path) [[ -n "$val" ]] && acl_paths+=("$val") ;;
    esac
  done <<<"$preflight_kv"
  case "$pg_major" in 16|17|18) ;; *) die "unsupported PostgreSQL major version: $pg_major" ;; esac
  [[ "$data_dir" == /* && -d "$data_dir" ]] || die "verified PostgreSQL data directory is invalid"
  [[ "$system_id" =~ ^[0-9]+$ ]] || die "verified PostgreSQL system identifier is invalid"

  [[ "$target" =~ ^[0-9]+:[0-9]+:[0-9]+$ ]] || die "missing verified PostgreSQL target"
  panel_dsn=$(<"$dsn_file")
  maintain_dsn=$panel_dsn

  ensure_pg_repack_package "$pg_major"
  if [[ "$pgstattuple_installed" != true && "$pgstattuple_available" != true ]]; then
    ensure_pgstattuple_package "$pg_major"
  fi
  pg_repack_path="/usr/lib/postgresql/${pg_major}/bin/pg_repack"
  [[ -x "$pg_repack_path" ]] || die "matching pg_repack binary $pg_repack_path not found"

  id "$RUNNER_USER" >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "$RUNNER_USER"
  install -d -o root -g "$RUNNER_USER" -m 2770 "$STATE_DIR"
  ensure_traverse_acl_for_path "$(dirname "$STATE_DIR")"
  for path_item in "${acl_paths[@]}"; do
    ensure_traverse_acl_for_path "$path_item"
  done

  log "Provisioning extensions, data-directory helper, and restricted owner-mode grants..."
  if ! "$PANEL_BIN" pg-maint-setup --phase=provision --format=kv --dsn-file="$dsn_file" --expected-target="$target" --pg-repack="$pg_repack_path" --data-dir="$data_dir" >/dev/null; then
    die "database provisioning failed"
  fi
else
  "$PANEL_BIN" pg-maint-setup --phase=config --dsn-file="$dsn_file"
  panel_dsn=$(<"$dsn_file")
  maintain_dsn=${XUI_PG_MAINTENANCE_DSN:-$panel_dsn}
  status_kv=$("$PANEL_BIN" pg-maint-status --format=kv)
  if grep -qx 'setting_enabled=true' <<<"$status_kv"; then
    expected_enabled=true
  fi
  command -v pg_repack >/dev/null || die "pg_repack is not installed; provision it as the database administrator first (or pass --provision)"
  id "$RUNNER_USER" >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "$RUNNER_USER"
  install -d -o root -g "$RUNNER_USER" -m 2770 "$STATE_DIR"
  if ! runuser -u "$RUNNER_USER" -- test -x "$(dirname "$STATE_DIR")" 2>/dev/null; then
    if command -v setfacl >/dev/null 2>&1; then
      ensure_traverse_acl_for_path "$(dirname "$STATE_DIR")"
    else
      die "$RUNNER_USER cannot traverse $(dirname "$STATE_DIR"); grant minimal --x ACL or install acl first"
    fi
  fi
fi

[[ -n "$maintain_dsn" ]] || die "provide the panel's restricted PostgreSQL DSN"
[[ "$data_dir" == /* && -d "$data_dir" ]] || die "set XUI_PG_MAINTENANCE_DATA_DIR to the local cluster's data directory"
[[ "$maintain_dsn$data_dir" != *$'\n'* && "$maintain_dsn$data_dir" != *$'\r'* ]] || die "configuration must contain single-line values"

if [[ -z "$pg_repack_path" ]]; then
  read -r pg_major <"$data_dir/PG_VERSION" || die "cannot read the configured cluster version"
  case "$pg_major" in 16|17|18) ;; *) die "unsupported PostgreSQL major version" ;; esac
  if [[ -x "/usr/lib/postgresql/${pg_major}/bin/pg_repack" ]]; then
    pg_repack_path="/usr/lib/postgresql/${pg_major}/bin/pg_repack"
  else
    pg_repack_path=$(command -v pg_repack)
  fi
fi
if [[ -z "$pg_major" ]]; then
  read -r pg_major <"$data_dir/PG_VERSION" || die "cannot read the configured cluster version"
  case "$pg_major" in 16|17|18) ;; *) die "unsupported PostgreSQL major version" ;; esac
fi
if [[ -z "$system_id" ]]; then
  control="/usr/lib/postgresql/$pg_major/bin/pg_controldata"
  [[ -x "$control" ]] || die "install the matching PostgreSQL tools"
  system_id=$(LC_ALL=C "$control" "$data_dir" | awk -F ': *' '/^Database system identifier:/ {print $2}')
  [[ "$system_id" =~ ^[0-9]+$ ]] || die "cannot identify the configured data directory"
fi

if [[ -e "$UNIT_DIR/3x-ui-pg-maintenance.timer" ]]; then
  if systemctl is-active --quiet 3x-ui-pg-maintenance.timer; then
    PREV_TIMER_ACTIVE=true
  fi
  systemctl stop 3x-ui-pg-maintenance.timer || die "could not stop the previous timer"
  TIMER_STOPPED_BY_US=true
fi
assert_no_active_or_unresolved_maintenance

install -d -o root -g root -m 0755 "$(dirname "$RUNNER_BIN")"
staged_runner=$(mktemp "${RUNNER_BIN}.XXXXXX")
install -m 0755 -o root -g root "$PANEL_BIN" "$staged_runner"

TMP_ENV=$(mktemp "$STATE_DIR/.runner.env.XXXXXX")
umask 077
{
  systemd_env_value XUI_PG_MAINTENANCE_DSN "$maintain_dsn"
  systemd_env_value XUI_PG_MAINTENANCE_PGREPACK "$pg_repack_path"
  systemd_env_value XUI_PG_MAINTENANCE_DATA_DIR "$data_dir"
} >"$TMP_ENV"
chown root:"$RUNNER_USER" "$TMP_ENV"
chmod 0640 "$TMP_ENV"
(
  export XUI_PG_MAINTENANCE_DSN="$maintain_dsn"
  export XUI_PG_MAINTENANCE_PGREPACK="$pg_repack_path"
  export XUI_PG_MAINTENANCE_DATA_DIR="$data_dir"
  export XUI_PG_MAINTENANCE_PANEL_DSN="$panel_dsn"
  export XUI_PG_MAINTENANCE_SYSTEM_IDENTIFIER="$system_id"
  export XUI_PG_MAINTENANCE_EXPECTED_TARGET="$target"
  export XUI_PG_MAINTENANCE_STATE_DIR="$STATE_DIR"
  runuser -u "$RUNNER_USER" --preserve-environment -- "$staged_runner" pg-maint-enroll
)

PUBLISHING_BUNDLE=true
mv -f "$staged_runner" "$RUNNER_BIN"
mv -f "$TMP_ENV" "$STATE_DIR/runner.env"
TMP_ENV=""

install -m 0644 -o root -g root "$UNIT_SRC/3x-ui-pg-maintenance.service" "$UNIT_DIR/3x-ui-pg-maintenance.service"
install -m 0644 -o root -g root "$UNIT_SRC/3x-ui-pg-maintenance.timer" "$UNIT_DIR/3x-ui-pg-maintenance.timer"
systemctl daemon-reload
PUBLISHING_BUNDLE=false

if [[ "$ENABLE_TIMER" == true ]]; then
  systemctl enable --now 3x-ui-pg-maintenance.timer
  TIMER_STOPPED_BY_US=false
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

  log "Waiting for a healthy observation from the systemd timer..."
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
    ((SECONDS < deadline)) || die "timer has not recorded a healthy observation for this enrollment"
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
