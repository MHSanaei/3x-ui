#!/usr/bin/env bash
# Requires root on a disposable Linux test host, with ip, iptables and the pinned Xray binary.
set -euo pipefail
test_binary=$(realpath "${1:?pass the compiled service test binary}")
xray_binary=$(realpath "${XRAY_E2E_BINARY:?set the path to the pinned Xray binary}")
[[ -x "$test_binary" && -x "$xray_binary" ]]
for mode in direct snat-address snat-port snat-without-net-admin redirected; do
  printf '\n%s\n' "$mode"
  unshare --net -- bash -euo pipefail -s -- "$mode" "$test_binary" "$xray_binary" <<'BASH'
    ip link set lo up
    case "$1" in
      direct) ;;
      redirected)
        iptables -t nat -A OUTPUT -o lo -p tcp -s 127.0.0.1 -d 127.0.0.1 \
          --dport 38190 -j DNAT --to-destination 127.0.0.1:38191
        iptables -t nat -A POSTROUTING -o lo -p tcp -s 127.0.0.1 -d 127.0.0.1 \
          --dport 38191 -j SNAT --to-source 127.0.0.2
        ;;
      snat-address|snat-port|snat-without-net-admin)
        target=127.0.0.2
        # A range leaves room for the fresh dial while the readiness flow is retiring.
        if [[ "$1" == snat-port ]]; then target+=:30120-30135; fi
        iptables -t nat -A POSTROUTING -o lo -p tcp -s 127.0.0.1 -d 127.0.0.1 \
          --dport 38190 -j SNAT --to-source "$target"
        ;;
    esac
    export XUI_TEST_XRAY_LOOPBACK_SNAT="$1" XRAY_E2E_BINARY="$3"
    if [[ "$1" == snat-without-net-admin ]]; then
      exec setpriv --bounding-set=-net_admin "$2" -test.v -test.count=1 -test.run "^TestManagedXrayVerifiedStartupWithLoopbackSNAT$"
    fi
    exec "$2" -test.v -test.count=1 -test.run "^TestManagedXrayVerifiedStartupWithLoopbackSNAT$"
BASH
done
