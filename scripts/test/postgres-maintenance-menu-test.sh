#!/usr/bin/env bash
# Shell contract tests for the PostgreSQL automatic maintenance SSH menu and setup script.
set -euo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd)
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

# 1. Installer --help documents the extended opt-in flags and preserves manual contract.
help_out=$(bash "$REPO_ROOT/scripts/install-postgres-maintenance.sh" --help)
for flag in --provision --enable-timer --enable-setting --status --uninstall; do
  grep -Fq -- "$flag" <<<"$help_out" || fail "install-postgres-maintenance.sh --help missing $flag"
done
grep -Fq "Without --provision" <<<"$help_out" || fail "--help missing manual contract note"

# 2. Invalid flag combinations are rejected before any host/DB change.
if bash "$REPO_ROOT/scripts/install-postgres-maintenance.sh" --uninstall --provision >/dev/null 2>&1; then
  fail "--uninstall --provision should fail"
fi
if bash "$REPO_ROOT/scripts/install-postgres-maintenance.sh" --status --enable-timer >/dev/null 2>&1; then
  fail "--status --enable-timer should fail"
fi

# 4. x-ui.sh postgresql_menu exposes option 11 and delegates cleanly after confirmation.
grep -Fq '11.' "$REPO_ROOT/x-ui.sh" || fail "x-ui.sh missing option 11"
grep -Fq 'Setup & Enable' "$REPO_ROOT/x-ui.sh" || fail "x-ui.sh missing Setup & Enable Automatic Maintenance label"
grep -Fq 'pg_setup_auto_maintenance' "$REPO_ROOT/x-ui.sh" || fail "x-ui.sh missing pg_setup_auto_maintenance"

stub_dir="$WORK/x-ui"
mkdir -p "$stub_dir/scripts"
cat >"$stub_dir/x-ui" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod +x "$stub_dir/x-ui"
invocations="$WORK/invocations.log"
cat >"$stub_dir/scripts/install-postgres-maintenance.sh" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >>"$invocations"
exit 0
EOF
chmod +x "$stub_dir/scripts/install-postgres-maintenance.sh"

# Extract pg_setup_auto_maintenance from x-ui.sh and exercise cancel (n) vs confirm (y).
func_file="$WORK/pg_setup_func.sh"
awk '/^pg_setup_auto_maintenance\(\) \{/,/^\}/' "$REPO_ROOT/x-ui.sh" >"$func_file"
[[ -s "$func_file" ]] || fail "could not extract pg_setup_auto_maintenance from x-ui.sh"

run_menu_func() {
  local answer="$1"
  bash -c '
    set -euo pipefail
    green=""; yellow=""; red=""; plain=""
    LOGI() { printf "INFO: %s\n" "$*"; }
    LOGE() { printf "ERR: %s\n" "$*" >&2; }
    confirm() { [[ "'"$answer"'" == "y" ]]; }
    t() { printf '%s' "${1:-}"; }
    tf() { local _f="${1:-}"; shift; printf "$_f" "$@"; }
    xui_folder="'"$stub_dir"'"
    source "'"$func_file"'"
    # Override EUID check cleanly only when test runs unprivileged.
    if [[ $EUID -ne 0 ]]; then
      sed "s/\[\[ \$EUID -ne 0 \]\]/false/" "'"$func_file"'" >"'"$WORK"'/pg_setup_unpriv.sh"
      source "'"$WORK"'/pg_setup_unpriv.sh"
    fi
    pg_setup_auto_maintenance
  '
}

: >"$invocations"
run_menu_func "n" >/dev/null
grep -qx -- "--status" "$invocations" || fail "menu action did not display status before confirmation"
if grep -q -- "--provision" "$invocations"; then
  fail "declining confirmation still invoked --provision"
fi

: >"$invocations"
run_menu_func "y" >/dev/null
grep -qx -- "--provision --enable-timer --enable-setting" "$invocations" ||
  fail "confirming menu action did not invoke --provision --enable-timer --enable-setting"

# 5. Active marker / recovery_required state blocks setup before modifying anything.
state_dir="$WORK/state"
mkdir -p "$state_dir"
printf '{"version":1,"kind":"compaction","operation_id":"op-1"}\n' >"$state_dir/compaction.operation"
if bash -c '
  set -euo pipefail
  STATE_DIR="'"$state_dir"'"
  UNIT_DIR="'"$WORK/empty-units"'"
  die() { printf "error: %s\n" "$*" >&2; exit 1; }
  eval "$(awk "/^assert_no_active_or_unresolved_maintenance\(\) \{/,/^\}/" "'"$REPO_ROOT"'/scripts/install-postgres-maintenance.sh")"
  assert_no_active_or_unresolved_maintenance
' >/dev/null 2>&1; then
  fail "assert_no_active_or_unresolved_maintenance did not refuse compaction.operation marker"
fi
[[ -f "$state_dir/compaction.operation" ]] || fail "compaction.operation marker was removed"

rm -f "$state_dir/compaction.operation"
printf '{"version":1,"outcome":"recovery_required","recovery_required":true}\n' >"$state_dir/state.json"
if bash -c '
  set -euo pipefail
  STATE_DIR="'"$state_dir"'"
  UNIT_DIR="'"$WORK/empty-units"'"
  die() { printf "error: %s\n" "$*" >&2; exit 1; }
  eval "$(awk "/^assert_no_active_or_unresolved_maintenance\(\) \{/,/^\}/" "'"$REPO_ROOT"'/scripts/install-postgres-maintenance.sh")"
  assert_no_active_or_unresolved_maintenance
' >/dev/null 2>&1; then
  fail "assert_no_active_or_unresolved_maintenance did not refuse recovery_required state"
fi

# The installer's standalone call must survive errexit even when the last key is unrelated.
env_func="$WORK/pg_env_func.sh"
awk '/^clear_inherited_pg_env\(\) \{/,/^\}/' "$REPO_ROOT/scripts/install-postgres-maintenance.sh" >"$env_func"
bash -c '
  set -euo pipefail
  source "$1"
  env() {
    if [[ ${PGPORT+x} ]]; then
      printf "%s\n" "PGPORT=5433" "PGOPTIONS=-c work_mem=4MB"
    fi
    printf "%s\n" "KEEP_ME=unchanged"
  }
  export KEEP_ME=unchanged
  unset PGPORT PGOPTIONS
  clear_inherited_pg_env
  export PGPORT=5433 PGOPTIONS="-c work_mem=4MB"
  clear_inherited_pg_env
  [[ $KEEP_ME == unchanged && ! ${PGPORT+x} && ! ${PGOPTIONS+x} ]]
' _ "$env_func"

echo "postgres-maintenance-menu-test passed"
