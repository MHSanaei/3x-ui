#!/usr/bin/env bash
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
# shellcheck disable=SC1090
source "${IP_SSL_TEST_HELPERS:-$ROOT/scripts/lib/ip-ssl.sh}"
TEMP=$(mktemp -d)
trap 'rm -rf "$TEMP"' EXIT
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
export ACME_LOG="$TEMP/arguments" RELOAD_LOG="$TEMP/reloads" CRON_FILE="$TEMP/crontab"
export ISSUE_MODE=ok RENEW_MODE=ok INSTALL_MODE=ok RELOAD_FAIL=0
export SSL_CERT_FILE="$TEMP/ca.pem"
ipv4=198.51.100.8
ipv6=2001:4860::1
port=$((20000+RANDOM%12000))
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 3 \
    -subj /CN=IP-fixture-CA -keyout "$TEMP/ca.key" -out "$SSL_CERT_FILE" >/dev/null 2>&1
serial=0
touch "$TEMP/ca-index"
printf '01\n' > "$TEMP/ca-serial"
cat > "$TEMP/ca.conf" <<EOF
[ca]
default_ca = fixture
[fixture]
database = $TEMP/ca-index
serial = $TEMP/ca-serial
new_certs_dir = $TEMP
default_md = sha256
policy = subject
[subject]
commonName = supplied
EOF
for name in old new later v4 dns expired; do
    san="IP:$ipv4,IP:$ipv6"
    case "$name" in
        v4) san="IP:$ipv4" ;;
        dns) san="DNS:$ipv4,DNS:$ipv6" ;;
    esac
    openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
        -subj "/CN=$name" -keyout "$TEMP/$name.key" -out "$TEMP/$name.csr" >/dev/null 2>&1
    printf 'subjectAltName=%s\n' "$san" > "$TEMP/ext"
    if [[ "$name" == expired ]]; then
        openssl ca -config "$TEMP/ca.conf" -in "$TEMP/$name.csr" -cert "$SSL_CERT_FILE" -keyfile "$TEMP/ca.key" \
            -startdate 20200101000000Z -enddate 20200102000000Z -batch -notext \
            -extfile "$TEMP/ext" -out "$TEMP/$name.pem" >/dev/null 2>&1
    else
        openssl x509 -req -in "$TEMP/$name.csr" -CA "$SSL_CERT_FILE" -CAkey "$TEMP/ca.key" \
            -set_serial "$((++serial))" -days 2 -extfile "$TEMP/ext" -out "$TEMP/$name.pem" >/dev/null 2>&1
    fi
    cat "$SSL_CERT_FILE" >> "$TEMP/$name.pem"
done

mkdir "$TEMP/mockbin" "$TEMP/acme home" "$TEMP/legacy certificates"
export PATH="$TEMP/mockbin:$PATH"
printf '13 0 * * * /unrelated-cron\n' > "$CRON_FILE"
acme="$TEMP/acme home/acme.sh"
legacy="$TEMP/legacy certificates"
cert_dir="$TEMP/cert's directory"
state="$cert_dir/.xui-ip-ssl"
runner="$state/renew-v1"
mkdir -p "$cert_dir" "$legacy/$ipv4" "$legacy/${ipv4}_ecc" "$legacy/example.net_ecc"
printf "CERT_HOME='%s'\n" "$legacy" > "${acme%/*}/account.conf"
printf 'unrelated certificate\n' > "$legacy/example.net_ecc/marker"
for suffix in '' _ecc; do
    printf "Le_Alt='no'\nLe_NextRenewTime='1'\nLe_RealKeyPath='%s/privkey.pem'\nLe_RealFullChainPath='%s/fullchain.pem'\n" \
        "$cert_dir" "$cert_dir" > "$legacy/$ipv4$suffix/$ipv4.conf"
    cp "$TEMP/old.pem" "$legacy/$ipv4$suffix/fullchain.cer"
    cp "$TEMP/old.key" "$legacy/$ipv4$suffix/$ipv4.key"
done
cp "$legacy/${ipv4}_ecc/$ipv4.conf" "$TEMP/legacy.conf"
cp "${acme%/*}/account.conf" "$TEMP/account.conf"
cp "$TEMP/old.pem" "$cert_dir/fullchain.pem"
cp "$TEMP/old.key" "$cert_dir/privkey.pem"

cat > "$TEMP/mockbin/crontab" <<'MOCK'
#!/usr/bin/env bash
case "$1" in
    -l) cat "$CRON_FILE" ;;
    -) [[ "${CRON_FAIL:-0}" == 0 ]] && cat > "$CRON_FILE" ;;
    *) exit 1 ;;
esac
MOCK
cat > "$acme" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
action=$1
printf 'CALL\n' >> "$ACME_LOG"
printf 'arg=%s\n' "$@" >> "$ACME_LOG"
shift
home='' cert_home='' account='' domain='' san='' key='' chain='' reload=''
while (($#)); do
    case "$1" in
        --home) home=$2; shift ;;
        --cert-home) cert_home=$2; shift ;;
        --accountconf) account=$2; shift ;;
        -d)
            if [[ -z "$domain" ]]; then domain=$2; else san=$2; fi
            shift ;;
        --key-file) key=$2; shift ;;
        --fullchain-file) chain=$2; shift ;;
        --reloadcmd) reload=$2; shift ;;
    esac
    shift
done
# Like upstream, load the account config after applying command-line arguments.
CERT_HOME=${cert_home:-${home:-${0%/*}}}
if [[ -z "$account" ]]; then account="${home:-${0%/*}}/account.conf"; fi
# shellcheck disable=SC1090
if [[ -f "$account" ]]; then source "$account"; fi
entry="$CERT_HOME/${domain}_ecc"
conf="$entry/$domain.conf"
case "$action" in
    --version) printf 'v3.1.5\n' ;;
    --issue|--renew)
        mkdir -p "$entry"
        if [[ "$action" == --issue ]]; then
            printf "Le_Alt='%s'\n" "${san:-no}" > "$conf"
            case "$ISSUE_MODE" in
                fail) exit 1 ;;
                interrupt) kill -KILL "$PPID"; exit 1 ;;
            esac
        else
            if [[ "$RENEW_MODE" == skip ]]; then exit 2; fi
            if [[ -n "${RENEW_BARRIER:-}" ]]; then
                : > "$RENEW_BARRIER.ready"
                read -r _ < "$RENEW_BARRIER"
            fi
            # Renew reuses stored destinations and advances the schedule before copying.
            # shellcheck disable=SC1090
            source "$conf"
            printf "Le_NextRenewTime='advanced'\n" >> "$conf"
            cp "$ISSUED_KEY" "$Le_RealKeyPath"
            cp "$ISSUED_CERT" "$Le_RealFullChainPath"
            if [[ "$RENEW_MODE" == fail ]]; then exit 1; fi
            exit 0
        fi
        printf "Le_NextRenewTime='issued'\n" >> "$conf"
        ;;
    --upgrade|--register-account) : ;;
    --installcert)
        printf 'Le_RealKeyPath=%q\nLe_RealFullChainPath=%q\n' "$key" "$chain" >> "$conf"
        [[ -z "$account" || "$account" == */pending/account.conf ]] || exit 1
        if [[ "$INSTALL_MODE" == fail ]]; then printf 'broken chain\n' > "$chain"; exit 1; fi
        if [[ "$INSTALL_MODE" != no-key ]]; then cp "$ISSUED_KEY" "$key"; fi
        if [[ "$INSTALL_MODE" != no-chain ]]; then cp "$ISSUED_CERT" "$chain"; fi
        if [[ -n "$reload" ]]; then sh -c "$reload"; fi
        ;;
    *) printf 'Unexpected ACME operation: %s\n' "$action" >&2; exit 1 ;;
esac
MOCK
env chmod +x "$acme" "$TEMP/mockbin/crontab"
reload="test \"\$RELOAD_FAIL\" = 0 && printf 'reloaded\\n' >> '$RELOAD_LOG'"

fixture() {
    export ISSUED_CERT="$TEMP/$1.pem" ISSUED_KEY="$TEMP/${2:-$1}.key"
}

issue() {
    ip_ssl_issue_and_install "$acme" "${1:-$ipv4}" "$ipv6" "$port" "${2:-$cert_dir}" "$reload"
}

live_is() {
    cmp "$TEMP/$1.pem" "$cert_dir/fullchain.pem" && cmp "$TEMP/$1.key" "$cert_dir/privkey.pem"
}

legacy_is_intact() {
    cmp "$TEMP/legacy.conf" "$legacy/$ipv4/$ipv4.conf" &&
        cmp "$TEMP/legacy.conf" "$legacy/${ipv4}_ecc/$ipv4.conf" &&
        cmp "$TEMP/account.conf" "${acme%/*}/account.conf" &&
        grep -qx 'unrelated certificate' "$legacy/example.net_ecc/marker"
}

reject() {
    if "$@" > "$TEMP/rejected" 2>&1; then fail "unexpected success: $*"; fi
}

pointer="$TEMP/pointer"
mkdir -p "$pointer"/{pending,old,new}
ln -s old "$pointer/current"
# uutils mv -T follows both links when comparing their types, and removes an empty directory it replaces.
# shellcheck disable=SC2317,SC2329
mv() {
    local src="${*: -2:1}" dest="${!#}"
    if [[ -d "$dest" && ! -d "$src" ]]; then return 1; fi
    if [[ -d "$dest" && ! -L "$dest" ]]; then rmdir -- "$dest" || return 1; fi
    command mv "$@"
}
ip_ssl_link "$pointer" new "$pointer/current" || fail 'could not replace the link to the previous generation'
[[ "$(readlink "$pointer/current")" == new && -d "$pointer/old" ]] || fail 'generation swap changed the wrong path'
reject ip_ssl_link "$pointer" new "$pointer/old"
unset -f mv
[[ -d "$pointer/old" && ! -L "$pointer/old" ]] || fail 'generation swap replaced a real directory'
printf 'PASS: generation links resolve during promotion and real directories are preserved\n'

fixture new
: > "$ACME_LOG"
CRON_FAIL=1 reject issue
if grep -Fxq 'arg=--issue' "$ACME_LOG"; then fail 'cron registration failure reached ACME issuance'; fi
if ! live_is old || ! legacy_is_intact; then fail 'cron registration failure changed legacy state'; fi

ISSUE_MODE=interrupt reject issue
if [[ ! -d "$state/pending" || -e "$legacy/$ipv4" || -e "$legacy/${ipv4}_ecc" ]]; then
    fail 'issuance interruption did not leave retired legacy entries in the journal'
fi
cron_command=$(sed -n 's/^19 \* \* \* \* //p' "$CRON_FILE")
[[ -n "$cron_command" ]] || fail 'no recovery job was registered before retirement'
before=$(wc -l < "$ACME_LOG")
bash -c "$cron_command" || fail 'first scheduled recovery could not restore the legacy entries'
if ! live_is old || ! legacy_is_intact || [[ -e "$state/pending" || "$(wc -l < "$ACME_LOG")" != "$before" ]]; then
    fail 'scheduled recovery changed the old pair or did not restore renewal metadata'
fi
printf 'PASS: failed cron registration preserves legacy state and scheduled recovery repairs interrupted issuance\n'

ISSUE_MODE=fail
reject issue
if ! live_is old || ! legacy_is_intact; then fail 'failed dual-stack order changed prior certificate or ACME state'; fi
reject issue 198.51.100.9 "$TEMP/first"
[[ ! -e "$legacy/198.51.100.9_ecc" && ! -e "$TEMP/first/fullchain.pem" ]] || fail 'failed first order left public files or a renewable entry'
ISSUE_MODE=ok
for mode in fail no-key no-chain; do
    INSTALL_MODE="$mode"
    reject issue
    if ! live_is old || ! legacy_is_intact; then fail "$mode installation changed prior certificate or ACME state"; fi
done
INSTALL_MODE=ok
for invalid in v4 dns; do
    fixture "$invalid"
    reject issue
    if ! live_is old || ! legacy_is_intact; then fail 'missing IP SAN changed prior certificate or ACME state'; fi
done
fixture new old
reject issue
if ! live_is old || ! legacy_is_intact; then fail 'wrong key changed prior certificate or ACME state'; fi

fixture new
# The chmod and mv overrides in this suite are called by the sourced lifecycle functions.
# Older ShellCheck reports SC2317 for these calls, and newer versions report SC2329.
# shellcheck disable=SC2317,SC2329
chmod() {
    if [[ "$1" == 600 && "$*" == *'/gen.'* ]]; then return 1; fi
    command chmod "$@"
}
reject issue
unset -f chmod
if ! live_is old || ! legacy_is_intact; then fail 'chmod failure changed prior certificate or ACME state'; fi
printf 'PASS: issuance, installation, SAN, key, partial and permission failures preserve prior state\n'

# shellcheck disable=SC2317,SC2329
mv() {
    if [[ "$*" == *'.xui-retired-'* && "${!#}" == "$legacy/${ipv4}_ecc" ]]; then return 1; fi
    command mv "$@"
}
ISSUE_MODE=fail
reject issue
grep -Fq "$state/pending" "$TEMP/rejected" || fail 'journal location missing from recovery error'
compgen -G "$legacy/.xui-retired-*-${ipv4}_ecc" >/dev/null || fail 'only renewal recovery copy was discarded'
unset -f mv
reject issue
legacy_is_intact || fail 'subsequent attempt did not finish ACME recovery'
ISSUE_MODE=ok

# shellcheck disable=SC2317,SC2329
mv() {
    if [[ "${!#}" == "$cert_dir/privkey.pem" || ( "$*" == *'/pending/restore '* && "${!#}" == "$cert_dir/fullchain.pem" ) ]]; then
        return 1
    fi
    command mv "$@"
}
reject issue
grep -Fq "$state/pending" "$TEMP/rejected" || fail 'live recovery error omitted journal location'
cmp "$TEMP/old.pem" "$state/pending/live/fullchain.pem" || fail 'live recovery copy was lost'
unset -f mv
ISSUE_MODE=fail
reject issue
if ! live_is old || ! legacy_is_intact; then fail 'subsequent attempt did not finish live restoration'; fi
[[ ! -L "$cert_dir/fullchain.pem" ]] || fail 'original regular file type was not recovered'
ISSUE_MODE=ok

# shellcheck disable=SC2317,SC2329
mv() {
    command mv "$@" || return
    if [[ "${!#}" == "$cert_dir/fullchain.pem" && "$*" == *'/pending-link '* ]]; then kill -KILL "$BASHPID"; fi
}
reject issue
unset -f mv
if [[ ! -d "$state/pending" ]] || ! live_is old; then fail 'interrupted transition exposed a mixed pair'; fi
ISSUE_MODE=fail
reject issue
if ! live_is old || ! legacy_is_intact; then fail 'interrupted transition failed to recover'; fi
ISSUE_MODE=ok
printf 'PASS: restoration failures retain backups and interruptions recover on next run\n'

: > "$ACME_LOG"
RELOAD_FAIL=1
# shellcheck disable=SC2317,SC2329
rm() {
    local journal="${!#}" committed
    case "$journal" in
        "$state/pending"|"$state/pending-cleanup")
            committed=$(readlink -- "$state/current") || committed=''
            if [[ -f "$journal/live-changing" && -f "$journal/generation" &&
                "$(cat "$journal/generation")" == "$committed" ]]; then
                command rm -f -- "$journal/generation" || return 1
                kill -KILL "$BASHPID"
            fi
            ;;
    esac
    command rm "$@"
}
reject issue
unset -f rm
committed=$(readlink -- "$state/current")
if ! live_is new; then fail 'cleanup interruption changed the committed pair'; fi
recovery_status=0
RENEW_MODE=skip "$runner" || recovery_status=$?
if [[ "$(readlink -- "$state/current")" != "$committed" ||
    "$(readlink -- "$cert_dir/fullchain.pem")" != .xui-ip-ssl/current/fullchain.pem ||
    "$(readlink -- "$cert_dir/privkey.pem")" != .xui-ip-ssl/current/privkey.pem ]] || ! live_is new; then
    fail 'scheduled recovery replaced the committed aliases after interrupted cleanup'
fi
((recovery_status == 0)) || fail 'scheduled recovery did not survive interrupted journal cleanup'
printf 'PASS: interrupted post-commit cleanup preserves the active aliases and scheduled renewal\n'

mkdir -p -- "$state/pending/live"
touch "$state/pending/live-changing"
cp -- "$TEMP/old.pem" "$state/pending/live/fullchain.pem"
reject "$runner"
grep -q 'Invalid IP certificate generation journal' "$TEMP/rejected" || fail 'malformed journal was not diagnosed'
if ! live_is new || [[ ! -L "$cert_dir/fullchain.pem" || ! -L "$cert_dir/privkey.pem" ]]; then
    fail 'malformed journal changed the committed aliases'
fi
rm -rf -- "$state/pending"
if ! live_is new || [[ ! -f "$state/current/reload-pending" ]]; then fail 'reload failure discarded valid deployment'; fi
[[ "$(stat -Lc %a "$cert_dir/privkey.pem")" == 600 ]] || fail 'private key permissions changed'
[[ "$(stat -Lc %a "$cert_dir/fullchain.pem")" == 644 ]] || fail 'certificate permissions changed'
[[ ! -e "$legacy/$ipv4" && ! -e "$legacy/${ipv4}_ecc" ]] || fail 'old cron can still target live paths'
mkdir "$legacy/$ipv4"
cp "$TEMP/old.pem" "$legacy/$ipv4/fullchain.cer"
printf "Le_Alt='no'\n" > "$legacy/$ipv4/$ipv4.conf"
[[ "$(grep -cx 'arg=--listen-v4' "$ACME_LOG")" == 1 && "$(grep -cx 'arg=--listen-v6' "$ACME_LOG")" == 1 ]] || fail 'dual-stack flags absent'
[[ "$(grep -cx "arg=$ipv6" "$ACME_LOG")" == 1 ]] || fail 'IPv6 SAN duplicated or missing'
grep -Fq '/unrelated-cron' "$CRON_FILE" || fail 'crontab lost an unrelated entry'
[[ "$(grep -c 'x-ui managed IP certificate' "$CRON_FILE")" == 1 ]] || fail 'persistent cron missing or duplicated'
cmp "$TEMP/account.conf" "${acme%/*}/account.conf" || fail 'global account config changed'
grep -qx 'unrelated certificate' "$legacy/example.net_ecc/marker"
export RELOAD_FAIL=0 RENEW_MODE=skip
"$runner"
[[ ! -f "$state/current/reload-pending" && "$(cat "$RELOAD_LOG")" == reloaded ]] || fail 'fresh-shell reload retry failed'
printf 'PASS: validated commit preserves modes, retires old live destinations and retries panel reload\n'

working=$(readlink "$state/current")
working_conf="$state/current/acme/${ipv4}_ecc/$ipv4.conf"
cp "$working_conf" "$TEMP/working.conf"
RENEW_MODE=ok
for invalid in v4 expired; do fixture "$invalid"; reject "$runner"; live_is new || fail "$invalid renewal exposed invalid files"; done
fixture later old
reject "$runner"
live_is new || fail 'wrong renewal key replaced live pair'
fixture later
for mode in no-key no-chain; do INSTALL_MODE="$mode"; reject "$runner"; done
INSTALL_MODE=ok
if ! live_is new || ! cmp "$TEMP/working.conf" "$working_conf"; then fail 'rejected renewal committed advanced ACME state'; fi
[[ "$(readlink "$state/current")" == "$working" ]] || fail 'rejected renewal changed generation'
# Start a fresh TLS process using the unchanged panel paths after rejecting a renewal.
(
    openssl s_server -quiet -www -accept "127.0.0.1:$port" -cert "$cert_dir/fullchain.pem" \
        -key "$cert_dir/privkey.pem" > "$TEMP/tls.log" 2>&1 &
    tls_pid=$!
    trap 'if kill -0 "$tls_pid" 2>/dev/null; then kill "$tls_pid"; fi; wait "$tls_pid" 2>/dev/null || [[ $? == 143 ]]' EXIT
    for ((attempt=0; attempt<100; attempt++)); do
        kill -0 "$tls_pid" || break
        if curl --noproxy '*' --silent --fail --cacert "$SSL_CERT_FILE" --connect-timeout 1 --max-time 3 \
            --connect-to "$ipv4:$port:127.0.0.1:$port" "https://$ipv4:$port/" >/dev/null; then exit 0; fi
        sleep .01
    done
    cat "$TEMP/tls.log" >&2
    fail 'TLS restart could not load the last known-good certificate'
)
# shellcheck disable=SC2317,SC2329
mv() {
    if [[ "${!#}" == "$state/current" ]]; then return 1; fi
    command mv "$@"
}
reject ip_ssl_scheduled "$cert_dir"
unset -f mv
[[ ! -L "$state/pending-link" ]] || fail 'promotion failure left a staged link'
if ! live_is new || ! cmp "$TEMP/working.conf" "$working_conf"; then fail 'promotion failure damaged the previous generation'; fi
"$runner"
if ! live_is later || ! grep -q advanced "$working_conf"; then fail 'valid persistent renewal did not commit files and ACME state'; fi
printf 'PASS: actual TLS startup can read last known-good pair after rejected renewals; valid renewal promotes both files\n'

cp -- "$runner" "$TEMP/current-runner"
printf '#!/bin/bash\nexit 1\n' > "$runner"
ip_ssl_refresh_runner "$cert_dir" || fail 'could not refresh the installed renewal job'
if ! cmp "$TEMP/current-runner" "$runner" || [[ ! -x "$runner" ]]; then fail 'an update left the old renewal job in place'; fi
ip_ssl_refresh_runner "$TEMP/no-certificate" || fail 'a server without an IP certificate failed the refresh'
[[ ! -e "$TEMP/no-certificate" ]] || fail 'the refresh created a renewal job without a certificate'
printf 'PASS: an update replaces the installed renewal job and creates none\n'

# Pause renewal while it holds the destination lock. An unrelated destination
# completes during the wait, while two competing manual requests share the lock.
export RENEW_BARRIER="$TEMP/renewal"
mkfifo "$RENEW_BARRIER"
fixture v4
"$runner" > "$TEMP/concurrent-renewal" 2>&1 &
renew_pid=$!
for ((attempt=0; attempt<500; attempt++)); do
    [[ ! -f "$RENEW_BARRIER.ready" ]] || break
    sleep .01
done
[[ -f "$RENEW_BARRIER.ready" ]] || fail 'renewal did not reach the deterministic barrier'
if flock -n "$state/lock" true; then fail 'renewal was not holding the destination lock'; fi
fixture old
issue "$ipv4" > "$TEMP/concurrent-manual" 2>&1 &
manual_pid=$!
fixture new
issue 198.51.100.9 > "$TEMP/concurrent-invalid" 2>&1 &
invalid_pid=$!
issue "$ipv4" "$TEMP/independent"
live_is later || fail 'a competing request changed live files while renewal held the lock'
printf 'continue\n' > "$RENEW_BARRIER"
if wait "$renew_pid"; then fail 'invalid concurrent renewal succeeded'; fi
wait "$manual_pid" || { cat "$TEMP/concurrent-manual"; fail 'concurrent manual issuance failed'; }
if wait "$invalid_pid"; then fail 'wrong identifier unexpectedly committed'; fi
live_is old || fail 'failed operation rolled back newer successful deployment'
unset RENEW_BARRIER
printf 'PASS: manual, renewal and shared-destination promotion serialize; unrelated destination progresses\n'

# Fail the first pointer swap while a second valid operation is waiting to
# promote. Its new state must survive cleanup of the earlier transaction.
promotion="$TEMP/promotion"
mkfifo "$promotion"
# shellcheck disable=SC2317,SC2329
mv() {
    if [[ "${!#}" == "$state/current" && "${FAIL_PROMOTION:-0}" == 1 ]]; then
        : > "$promotion.ready"
        read -r _ < "$promotion"
        return 1
    fi
    command mv "$@"
}
fixture new
FAIL_PROMOTION=1 issue > "$TEMP/failed-promotion" 2>&1 &
failed_pid=$!
for ((attempt=0; attempt<500; attempt++)); do
    [[ ! -f "$promotion.ready" ]] || break
    sleep .01
done
[[ -f "$promotion.ready" ]] || fail 'first operation did not reach promotion'
fixture later
issue > "$TEMP/waiting-promotion" 2>&1 &
waiting_pid=$!
if flock -n "$state/lock" true; then fail 'promotion was not holding the destination lock'; fi
live_is old || fail 'uncommitted promotion changed live files'
printf 'continue\n' > "$promotion"
if wait "$failed_pid"; then fail 'injected promotion failure reported success'; fi
wait "$waiting_pid" || { cat "$TEMP/waiting-promotion"; fail 'second promotion failed'; }
unset -f mv
live_is later || fail 'rollback overwrote a newer promotion'
cmp "$TEMP/old.pem" "$legacy/$ipv4/fullchain.cer" || fail 'an unrelated certificate using the same IP was retired'
printf 'PASS: a failed promotion cannot roll back another operation on the same paths\n'

before=$(wc -l < "$ACME_LOG")
reject ip_ssl_issue_and_install "$acme" "$ipv4" "$ipv6;touch $TEMP/injected" "$port" "$cert_dir" "$reload"
[[ ! -e "$TEMP/injected" && "$(wc -l < "$ACME_LOG")" == "$before" ]] || fail 'invalid IP reached shell or ACME'
printf 'PASS: invalid SAN never reaches ACME or a shell command\n'

source_function() {
    source /dev/stdin < <(awk -v name="$2" '$0==name"() {" {body=1} body {print} body && /^}/ {exit}' "$1")
}
export HOME="$TEMP/home"
mkdir -p "$HOME/.acme.sh" "$TEMP/panel" "$TEMP/mockbin"
cp "$acme" "$HOME/.acme.sh/acme.sh"
cat > "$TEMP/mockbin/ss" <<'SS'
#!/usr/bin/env bash
printf 'State Recv-Q Send-Q Local Address:Port Peer Address:Port\n'
for busy in ${MOCK_SS_BUSY_PORTS:-}; do
    printf 'LISTEN 0 128 0.0.0.0:%s 0.0.0.0:*\n' "$busy"
    printf 'LISTEN 0 128 [::]:%s [::]:*\n' "$busy"
done
SS
cat > "$TEMP/panel/x-ui" <<'PANEL'
#!/usr/bin/env bash
if [[ "$1" == setting ]]; then printf 'webBasePath: /test/\nport: 2053\n'; else printf 'configured\n' >> "$RELOAD_LOG.panel"; fi
PANEL
cat > "$TEMP/mockbin/systemctl" <<'SERVICE'
#!/usr/bin/env bash
printf 'systemctl %s\n' "$*" >> "$RELOAD_LOG"
SERVICE
chmod +x "$TEMP/panel/x-ui" "$TEMP/mockbin/systemctl" "$TEMP/mockbin/ss"
export PATH="$TEMP/mockbin:$PATH"
export MOCK_SS_BUSY_PORTS=""
export xui_folder="$TEMP/panel" release=ubuntu running_in_docker=false
export red='' green='' yellow='' blue='' plain=''
LOGI() { printf '%s\n' "$*"; }
LOGE() { printf '%s\n' "$*" >&2; }
apt-get() { :; }
restart() { printf 'restarted\n' >> "$RELOAD_LOG.panel"; }
curl() {
    if [[ "$*" == *https://* ]]; then printf '198.51.100.8\n200'; else command curl "$@"; fi
}
ip() {
    [[ "$*" != '-6 route get '* ]] || return 0
    printf '2: eth0 inet6 2001:4860::1/64 scope global valid_lft forever preferred_lft forever\n'
}
fixture new
source_function "$ROOT/x-ui.sh" is_port_in_use
declare -F is_port_in_use > /dev/null || fail 'x-ui is_port_in_use was not extracted'
source_function "$ROOT/x-ui.sh" confirm
source_function "$ROOT/x-ui.sh" ssl_cert_issue_for_ip
if ! ssl_cert_issue_for_ip "$TEMP/menu-cert" <<< "$(printf 'y\ny\n%s\ny\n' "$port")" > "$TEMP/menu-output" 2>&1; then
    cat "$TEMP/menu-output"; fail 'management menu issuance failed'
fi
grep -Fq 'https://[2001:4860::1]:2053/test/' "$TEMP/menu-output" || fail 'IPv6 access URL is not bracketed'
if ! grep -q configured "$RELOAD_LOG.panel" || ! grep -q restarted "$RELOAD_LOG.panel"; then fail 'menu did not configure and restart panel after consent'; fi
printf 'PASS: real menu function installs both IP SANs and configures panel paths (existing fixture)\n'
reset_menu_case() {
    local cert_dir=$1
    : > "$ACME_LOG"
    : > "$RELOAD_LOG"
    : > "$RELOAD_LOG.panel"
    printf '13 0 * * * /unrelated-cron\n' > "$CRON_FILE"
    export MOCK_SS_BUSY_PORTS=""
    fixture new
    rm -rf -- "$cert_dir"
    mkdir -p -- "$cert_dir"
}

assert_menu_abort_state() {
    local label=$1 cert_dir=$2
    [[ ! -e "$cert_dir/.xui-ip-ssl" ]] || fail "$label created certificate transaction state"
    [[ ! -s "$ACME_LOG" ]] || { cat "$ACME_LOG"; fail "$label contacted ACME"; }
    [[ "$(cat "$CRON_FILE")" == '13 0 * * * /unrelated-cron' ]] || fail "$label changed renewal registration"
    [[ ! -s "$RELOAD_LOG" && ! -s "$RELOAD_LOG.panel" ]] || fail "$label changed panel or service state"
    [[ "$(cat "$cert_dir/fullchain.pem")" == 'existing-cert' &&
        "$(cat "$cert_dir/privkey.pem")" == 'existing-key' ]] || fail "$label changed existing certificate files"
}

run_menu_abort() {
    local label=$1 cert_dir=$2 input_file=$3 busy=$4
    reset_menu_case "$cert_dir"
    export MOCK_SS_BUSY_PORTS="$busy"
    printf 'existing-cert\n' > "$cert_dir/fullchain.pem"
    printf 'existing-key\n' > "$cert_dir/privkey.pem"
    local status=0
    if ssl_cert_issue_for_ip "$cert_dir" < "$input_file" > "$TEMP/menu-output" 2>&1; then
        status=0
    else
        status=$?
    fi
    [[ "$status" != 0 ]] || { cat "$TEMP/menu-output"; fail "$label unexpectedly succeeded"; }
    assert_menu_abort_state "$label" "$cert_dir"
}

run_menu_success() {
    local label=$1 cert_dir=$2 input_file=$3 busy=$4
    reset_menu_case "$cert_dir"
    export MOCK_SS_BUSY_PORTS="$busy"
    local status=0
    if ssl_cert_issue_for_ip "$cert_dir" < "$input_file" > "$TEMP/menu-output" 2>&1; then
        status=0
    else
        status=$?
    fi
    [[ "$status" == 0 ]] || { cat "$TEMP/menu-output"; fail "$label failed"; }
}

assert_menu_success_state() {
    local label=$1 cert_dir=$2 final_port=$3
    [[ -f "$cert_dir/fullchain.pem" && -f "$cert_dir/privkey.pem" ]] || fail "$label did not install certificate files"
    cmp "$TEMP/new.pem" "$cert_dir/fullchain.pem" || fail "$label changed installed certificate"
    cmp "$TEMP/new.key" "$cert_dir/privkey.pem" || fail "$label changed installed private key"
    grep -Fq "Using port ${final_port} to issue certificate for IP: $ipv4" "$TEMP/menu-output" || fail "$label omitted final selected port"
    grep -Fq "forward external port 80 to ${final_port} for validation" "$TEMP/menu-output" || fail "$label omitted final-port forwarding reminder"
    grep -Fq 'https://[2001:4860::1]:2053/test/' "$TEMP/menu-output" || fail "$label lost IPv6 access URL"
    grep -q configured "$RELOAD_LOG.panel" || fail "$label did not configure panel certificate paths"
    grep -q restarted "$RELOAD_LOG.panel" || fail "$label did not restart panel after consent"
    grep -Fq 'x-ui managed IP certificate' "$CRON_FILE" || fail "$label did not register renewal"
    grep -Fq '/unrelated-cron' "$CRON_FILE" || fail "$label disturbed unrelated cron"
}

assert_menu_acme_port() {
    local label=$1 want=$2 busy=$3 count busy_port
    count=$(grep -Fxc 'arg=--httpport' "$ACME_LOG" || true)
    [[ "$count" == 1 ]] || fail "$label issued $count httpport arguments, want 1"
    [[ "$(awk 'prev == "arg=--httpport" {print; exit} {prev=$0}' "$ACME_LOG")" == "arg=$want" ]] ||
        fail "$label ACME httpport did not receive final port $want"
    for busy_port in $busy; do
        if grep -Fqx "arg=$busy_port" "$ACME_LOG"; then fail "$label sent occupied port $busy_port to ACME"; fi
    done
}

printf 'y\ny\n\n%s\ny\n' "$port" > "$TEMP/menu-input-80"
run_menu_success 'default busy port 80' "$TEMP/menu-80" "$TEMP/menu-input-80" '80'
grep -Fq 'Port 80 is currently in use.' "$TEMP/menu-output" || fail 'busy port 80 warning missing'
assert_menu_acme_port 'default busy port 80' "$port" '80'
assert_menu_success_state 'default busy port 80' "$TEMP/menu-80" "$port"

printf 'y\ny\n\n8081\n8082\n%s\ny\n' "$port" > "$TEMP/menu-input-multi"
run_menu_success 'multiple busy alternatives' "$TEMP/menu-multi" "$TEMP/menu-input-multi" '80 8081 8082'
for busy_port in 80 8081 8082; do
    grep -Fq "Port ${busy_port} is currently in use." "$TEMP/menu-output" || fail "busy warning missing for $busy_port"
done
assert_menu_acme_port 'multiple busy alternatives' "$port" '80 8081 8082'
assert_menu_success_state 'multiple busy alternatives' "$TEMP/menu-multi" "$port"

printf 'y\ny\n\n\n' > "$TEMP/menu-input-empty-alt"
run_menu_abort 'empty alternative port' "$TEMP/menu-empty-alt" "$TEMP/menu-input-empty-alt" '80'
grep -Fq 'Port 80 is busy; cannot proceed with issuance.' "$TEMP/menu-output" || fail 'empty alternative did not report busy abort'

printf 'y\ny\n\n' > "$TEMP/menu-input-eof-alt"
run_menu_abort 'EOF at alternative port' "$TEMP/menu-eof-alt" "$TEMP/menu-input-eof-alt" '80'
grep -Fq 'Port 80 is busy; cannot proceed with issuance.' "$TEMP/menu-output" || fail 'EOF at alternative did not report busy abort'

printf 'y\ny\n\nabc\n' > "$TEMP/menu-input-invalid-alt"
run_menu_abort 'invalid alternative port' "$TEMP/menu-invalid-alt" "$TEMP/menu-input-invalid-alt" '80'
grep -Fq 'Invalid port provided.' "$TEMP/menu-output" || fail 'invalid alternative did not report validation failure'

cat > "$TEMP/mockbin/x-ui" <<'PANEL'
#!/usr/bin/env bash
running_in_docker=true
LOGI() { :; }
LOGE() { :; }
sleep() { :; }
check_status() { :; }
signal_xui() { printf 'signal %s\n' "$1" >> "$RELOAD_LOG"; [[ "${PANEL_GONE:-0}" == 0 ]]; }
source /dev/stdin < <(awk '/^restart\(\) \{/,/^\}/' "$ROOT/x-ui.sh")
"$@" 0
PANEL
chmod +x "$TEMP/mockbin/x-ui"
apk() { :; }
ps() { :; }
crond() { :; }
export ROOT release=alpine XUI_IN_DOCKER=true
printf 'y\ny\n%s\ny\n' "$port" > "$TEMP/menu-input-docker"
run_menu_success 'container issuance' "$TEMP/menu-docker" "$TEMP/menu-input-docker" ''
assert_menu_success_state 'container issuance' "$TEMP/menu-docker" "$port"
[[ "$(cat "$RELOAD_LOG")" == $'signal HUP\nsignal USR1' ]] || { cat "$RELOAD_LOG"; fail 'container issuance did not signal the panel'; }
[[ ! -e "$TEMP/menu-docker/.xui-ip-ssl/current/reload-pending" ]] || fail 'container reload stayed pending after it succeeded'
PANEL_GONE=1 run_menu_success 'container issuance without a panel' "$TEMP/menu-docker" "$TEMP/menu-input-docker" ''
[[ -f "$TEMP/menu-docker/.xui-ip-ssl/current/reload-pending" ]] || fail 'a container reload that reached no panel was not kept for retry'
printf 'PASS: container issuance reloads the panel by signal and retries when none is running\n'

# A new container has the volumes but no crontab, and the certificate may come from a server.
docker_state="$TEMP/menu-docker/.xui-ip-ssl"
source_function "$ROOT/x-ui.sh" restore_ip_ssl_job
printf "managed_reload='systemctl restart x-ui || rc-service x-ui restart'\n" >> "$docker_state/current/config"
printf '13 0 * * * /unrelated-cron\n' > "$CRON_FILE"
: > "$RELOAD_LOG"
restore_ip_ssl_job "$TEMP/menu-docker" "${acme%/*}" || fail 'the renewal job was not restored'
[[ "$(cat "$CRON_FILE")" == "13 0 * * * /unrelated-cron"$'\n'"19 * * * * '$docker_state/renew-v1' # x-ui managed IP certificate" ]] ||
    { cat "$CRON_FILE"; fail 'a recreated container lost its renewal job'; }
"$docker_state/renew-v1" || fail 'the restored renewal job failed'
grep -qx 'signal HUP' "$RELOAD_LOG" || { cat "$RELOAD_LOG"; fail 'the restored job reloads the panel with a command the image lacks'; }
[[ ! -e "$docker_state/current/reload-pending" ]] || fail 'the restored job left its reload pending'
printf 'PASS: a recreated container renews again and reloads its own panel\n'

unset XUI_IN_DOCKER
running_in_docker=true run_menu_success 'container with its own init' "$TEMP/menu-init" "$TEMP/menu-input-docker" ''
grep -qx 'systemctl restart x-ui' "$RELOAD_LOG" || { cat "$RELOAD_LOG"; fail 'a container with its own init does not reload through it'; }
export release=ubuntu
printf 'PASS: a container with its own init reloads the panel through it\n'

export MOCK_SS_BUSY_PORTS=""
unset -f is_port_in_use
source_function "$ROOT/install.sh" is_port_in_use
declare -F is_port_in_use > /dev/null || fail 'install.sh is_port_in_use was not extracted'
source_function "$ROOT/install.sh" prompt_or_default
source_function "$ROOT/install.sh" setup_ip_certificate
export NONINTERACTIVE=1 XUI_ACME_HTTP_PORT="$port" XUI_ACME_EMAIL=ssl-test@example.invalid
if ! setup_ip_certificate 198.51.100.8 '2001:4860::1' "$TEMP/installer-cert" </dev/null > "$TEMP/install-output" 2>&1; then
    cat "$TEMP/install-output"; fail 'installer issuance failed'
fi
openssl verify -trusted "$TEMP/installer-cert/fullchain.pem" -partial_chain -verify_ip 2001:4860::1 "$TEMP/installer-cert/fullchain.pem" > /dev/null
grep -qx 'arg=--upgrade' "$ACME_LOG" || fail 'auto-upgrade registration lost'
grep -qx 'arg=--register-account' "$ACME_LOG" || fail 'configured account email ignored'
printf 'PASS: real installer function installs both IP SANs and retains renewal setup\n'

installer_busy=18443
export NONINTERACTIVE=1 XUI_ACME_HTTP_PORT="$installer_busy" MOCK_SS_BUSY_PORTS="$installer_busy"
: > "$ACME_LOG"
: > "$RELOAD_LOG"
: > "$RELOAD_LOG.panel"
printf '13 0 * * * /unrelated-cron\n' > "$CRON_FILE"
installer_busy_dir="$TEMP/installer-busy-cert"
rm -rf -- "$installer_busy_dir"
mkdir -p -- "$installer_busy_dir"
printf 'existing-cert\n' > "$installer_busy_dir/fullchain.pem"
printf 'existing-key\n' > "$installer_busy_dir/privkey.pem"
installer_busy_status=0
if setup_ip_certificate 198.51.100.8 '2001:4860::1' "$installer_busy_dir" </dev/null > "$TEMP/installer-busy-output" 2>&1; then
    installer_busy_status=0
else
    installer_busy_status=$?
fi
[[ "$installer_busy_status" != 0 ]] || { cat "$TEMP/installer-busy-output"; fail 'noninteractive busy installer issuance unexpectedly succeeded'; }
grep -Fq "Port $installer_busy is in use." "$TEMP/installer-busy-output" || fail 'installer busy warning missing'
grep -Fq 'cannot proceed in non-interactive mode' "$TEMP/installer-busy-output" || fail 'installer noninteractive refusal missing'
! grep -Fq 'Enter another port' "$TEMP/installer-busy-output" || fail 'noninteractive installer prompted for a port'
if grep -Fq 'arg=--issue' "$ACME_LOG"; then fail 'noninteractive busy installer contacted ACME'; fi
[[ "$(cat "$CRON_FILE")" == '13 0 * * * /unrelated-cron' ]] || fail 'noninteractive busy installer changed renewal registration'
[[ ! -s "$RELOAD_LOG" && ! -s "$RELOAD_LOG.panel" ]] || fail 'noninteractive busy installer changed panel or service state'
[[ ! -e "$installer_busy_dir/.xui-ip-ssl" ]] || fail 'noninteractive busy installer created certificate transaction state'
[[ "$(cat "$installer_busy_dir/fullchain.pem")" == 'existing-cert' &&
    "$(cat "$installer_busy_dir/privkey.pem")" == 'existing-key' ]] || fail 'noninteractive busy installer changed existing certificate files'

# Route regressions here to fail before the default /root/cert/ip destination is touched.
ip_ssl_issue_and_install() { fail 'occupied-port recovery unexpectedly reached certificate transaction'; }

source_function "$ROOT/install.sh" prompt_and_setup_ssl
: > "$ACME_LOG"
: > "$RELOAD_LOG"
: > "$RELOAD_LOG.panel"
printf '13 0 * * * /unrelated-cron\n' > "$CRON_FILE"
export XUI_SSL_MODE=ip XUI_SSL_IPV6="" XUI_ACME_HTTP_PORT="$installer_busy" MOCK_SS_BUSY_PORTS="$installer_busy"
SSL_HOST=""
if ! prompt_and_setup_ssl 2053 /test 198.51.100.8 </dev/null > "$TEMP/prompt-busy-output" 2>&1; then
    cat "$TEMP/prompt-busy-output"; fail 'failed occupied-port IP certificate aborted installer recovery path'
fi
[[ "$SSL_HOST" == 198.51.100.8 ]] || fail 'failed occupied-port certificate lost installer access host'
grep -Fq 'IP certificate setup failed' "$TEMP/prompt-busy-output" || fail 'failed occupied-port certificate was not reported'
! grep -Fq 'Enter another port' "$TEMP/prompt-busy-output" || fail 'noninteractive prompt_and_setup_ssl prompted for a port'
if grep -Fq 'arg=--issue' "$ACME_LOG"; then fail 'prompt_and_setup_ssl busy port contacted ACME'; fi
[[ "$(cat "$CRON_FILE")" == '13 0 * * * /unrelated-cron' ]] || fail 'prompt_and_setup_ssl busy port changed renewal registration'
[[ ! -s "$RELOAD_LOG.panel" ]] || fail 'prompt_and_setup_ssl busy port modified panel certificate paths'
! grep -q restart "$RELOAD_LOG" || fail 'prompt_and_setup_ssl busy port restarted the panel service'
export MOCK_SS_BUSY_PORTS=""
printf 'PASS: occupied port issuance retries/aborts and noninteractive installer recovery remain safe\n'
