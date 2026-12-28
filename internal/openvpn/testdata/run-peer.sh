#!/usr/bin/env bash
set -euo pipefail

# Only the disposable test peer needs tun permissions in an isolated namespace.
if [[ "$(readlink /proc/self/ns/net)" == "$(readlink /proc/1/ns/net)" ]]; then
  echo 'Run the fixture in a disposable network namespace' >&2
  exit 1
fi
: "${OPENVPN_TEST_BINARY:?Set OPENVPN_TEST_BINARY to an OpenVPN Community binary}"
: "${XRAY_E2E_BINARY:?Set XRAY_E2E_BINARY to the stock Xray binary}"
: "${OPENVPN_TEST_RUNNER:?Set OPENVPN_TEST_RUNNER to the compiled Go test binary}"
: "${OPENVPN_TEST_USER:?Set OPENVPN_TEST_USER to an unprivileged fixture user}"

workspace=$(mktemp -d)
peer_pid=
cleanup() {
  if [[ -n "$peer_pid" ]]; then
    kill "$peer_pid" 2>/dev/null || true
    wait "$peer_pid" 2>/dev/null || true
  fi
  rm -r -- "$workspace"
}
trap cleanup EXIT
cd "$workspace"
ip link set lo up

openssl req -x509 -newkey rsa:2048 -noenc -days 1 -subj /CN=fixture-ca \
  -keyout ca.key -out ca.pem 2>/dev/null
for role in server client; do
  openssl req -new -newkey rsa:2048 -noenc -subj "/CN=fixture-$role" \
    -keyout "$role.key" -out "$role.csr" 2>/dev/null
  printf 'extendedKeyUsage=%sAuth\nkeyUsage=digitalSignature,keyEncipherment\nsubjectAltName=IP:127.0.0.1\n' \
    "$role" > "$role.ext"
  openssl x509 -req -days 1 -in "$role.csr" -CA ca.pem -CAkey ca.key -CAcreateserial \
    -extfile "$role.ext" -out "$role.pem" 2>/dev/null
done
cat > server.conf <<'EOF'
local 127.0.0.1
port 11946
proto udp
dev tun7196
disable-dco
topology subnet
server 10.71.96.0 255.255.255.0
ca ca.pem
cert server.pem
key server.key
dh none
remote-cert-tls client
data-ciphers AES-256-GCM
keepalive 2 10
push "dns server 0 address 10.71.96.1:1053"
verb 3
EOF
{
  printf 'client\ndev tun\nproto udp\nremote 127.0.0.1 11946\nremote-cert-tls server\ndata-ciphers AES-256-GCM\n'
  for entry in ca:ca.pem cert:client.pem key:client.key; do
    printf '<%s>\n' "${entry%:*}"
    cat "${entry#*:}"
    printf '</%s>\n' "${entry%:*}"
  done
} > client.ovpn
chmod 711 "$workspace"
chown "$OPENVPN_TEST_USER" client.ovpn
chmod 600 client.ovpn

"$OPENVPN_TEST_BINARY" --config server.conf > server.log 2>&1 &
peer_pid=$!
for _ in {1..100}; do
  if grep -q 'Initialization Sequence Completed' server.log; then
    break
  fi
  if ! kill -0 "$peer_pid" 2>/dev/null; then
    cat server.log >&2
    exit 1
  fi
  sleep 0.05
done
if ! grep -q 'Initialization Sequence Completed' server.log; then
  cat server.log >&2
  exit 1
fi
if ! runuser -u "$OPENVPN_TEST_USER" -- env XUI_OPENVPN_E2E_PROFILE="$workspace/client.ovpn" \
  XRAY_E2E_BINARY="$XRAY_E2E_BINARY" "$OPENVPN_TEST_RUNNER" -test.run '^TestOpenVPNRealPeer$' -test.v; then
  tail -30 server.log >&2
  exit 1
fi
