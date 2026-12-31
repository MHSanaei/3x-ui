#!/usr/bin/env bash
# Requires root on a disposable Linux test host, with ip, iptables and the pinned Xray binary.
# go test -c -race ./internal/web/service -o /tmp/xray-service.test
# go test -c -race ./internal/xray -o /tmp/xray-socket.test
# sudo env XRAY_E2E_BINARY=/path/to/pinned/xray bash scripts/test/xray-readiness-snat.sh /tmp/xray-service.test /tmp/xray-socket.test
set -euo pipefail
service_tests=$(realpath "${1:?pass the compiled service test binary}")
socket_tests=$(realpath "${2:?pass the compiled xray package test binary}")
xray_binary=$(realpath "${XRAY_E2E_BINARY:?set the path to the pinned Xray binary}")
[[ -x "$service_tests" && -x "$socket_tests" && -x "$xray_binary" ]]
run_fixture() {
  local mode="$1" binary="$2" pattern="$3"
  printf '\n%s %s\n' "$mode" "$pattern"
  unshare --net -- bash -euo pipefail -s -- "$mode" "$binary" "$xray_binary" "$pattern" <<'BASH'
    ip link set lo up
    case "$1" in
      direct|direct-without-net-admin) ;;
      redirected)
        iptables -t nat -A OUTPUT -o lo -p tcp -s 127.0.0.1 -d 127.0.0.1 \
          --dport 38190 -j DNAT --to-destination 127.0.0.1:38191
        iptables -t nat -A POSTROUTING -o lo -p tcp -s 127.0.0.1 -d 127.0.0.1 \
          --dport 38191 -j SNAT --to-source 127.0.0.2
        ;;
      snat-address|snat-port|snat-local-address|snat-nondefault-zone|snat-without-net-admin)
        target=127.0.0.2
        if [[ "$1" == snat-local-address ]]; then
          ip addr add 192.0.2.11/32 dev lo
          target=192.0.2.11
        fi
        if [[ "$1" == snat-nondefault-zone ]]; then
          iptables -t raw -A OUTPUT -o lo -p tcp --dport 38190 -j CT --zone 7
          iptables -t raw -A OUTPUT -o lo -p tcp --sport 38190 -j CT --zone 7
        fi
        # A range leaves room for the fresh dial while the readiness flow is retiring.
        if [[ "$1" == snat-port ]]; then target+=:30120-30135; fi
        iptables -t nat -A POSTROUTING -o lo -p tcp -s 127.0.0.1 -d 127.0.0.1 \
          --dport 38190 -j SNAT --to-source "$target"
        ;;
    esac
    export XUI_TEST_XRAY_LOOPBACK_SNAT="$1" XRAY_E2E_BINARY="$3"
    if [[ "$1" == *-without-net-admin ]]; then
      exec setpriv --bounding-set=-net_admin "$2" -test.v -test.count=1 -test.run "$4"
    fi
    exec "$2" -test.v -test.count=1 -test.run "$4"
BASH
}
run_fixture direct-without-net-admin "$socket_tests" '^TestKernelDirectProofSettlesWithoutNetAdmin$'
for mode in snat-address snat-port snat-local-address snat-nondefault-zone; do
  run_fixture "$mode" "$socket_tests" '^TestKernelLoopbackSNATMapping$'
done
for mode in direct snat-address snat-port snat-local-address snat-without-net-admin redirected; do
  run_fixture "$mode" "$service_tests" '^TestManagedXrayVerifiedStartupWithLoopbackSNAT$'
done
