type Raw = Record<string, unknown>;

// Every settings key the outbound form reads, by core protocol. Keep it next to the adapter's
// *FromWire functions: a key missing here is saved twice, a key missing there is lost.
const FORM_KEYS: Readonly<Record<string, readonly string[]>> = {
  vmess: ['address', 'port', 'id', 'security'],
  vless: ['address', 'port', 'id', 'flow', 'encryption', 'reverse', 'testpre', 'testseed'],
  trojan: ['address', 'port', 'password'],
  shadowsocks: ['address', 'port', 'password', 'method'],
  socks: ['address', 'port', 'user', 'pass'],
  http: ['address', 'port', 'user', 'pass', 'headers'],
  wireguard: ['mtu', 'secretKey', 'address', 'reserved', 'remoteDNS', 'peers', 'noKernelTun'],
  hysteria: ['address', 'port', 'version'],
  masque: ['address', 'port', 'remoteDNS'],
  freedom: [
    'redirect',
    'userLevel',
    'proxyProtocol',
    'fragment',
    'noises',
    'firewall',
    'finalRules',
  ],
  blackhole: ['response'],
  dns: ['rewriteNetwork', 'rewriteAddress', 'rewritePort', 'userLevel', 'rules'],
  loopback: ['inboundTag', 'sniffing'],
};

// Keys xray-core dropped, ignores or keeps only as an old spelling the form already migrates.
const RETIRED_KEYS: Readonly<Record<string, readonly string[]>> = {
  vmess: ['vnext', 'servers', 'users', 'alterId'],
  vless: ['vnext', 'servers', 'users', 'seed'],
  trojan: ['servers', 'users'],
  shadowsocks: ['servers', 'users', 'uot', 'UoTVersion'],
  socks: ['servers', 'users'],
  http: ['servers', 'users'],
  wireguard: ['domainStrategy', 'workers'],
  freedom: ['targetStrategy', 'domainStrategy', 'noise', 'ipsBlocked'],
  dns: ['network', 'address', 'port', 'nonIPQuery', 'blockTypes'],
};

// What a stored outbound carries that the form cannot show (`level`, VMess `experiments`, a key of
// a newer core), so that a save hands it back. Undefined when there is nothing.
export function settingsBeyondForm(protocol: string, settings: Raw): Raw | undefined {
  const formKeys = FORM_KEYS[protocol];
  if (!formKeys) return undefined;
  // The core's JSON decoder matches keys case-insensitively. The save decides on `multiplex` for
  // every protocol, so it never passes through here.
  const known = new Set(
    ['multiplex', ...formKeys, ...(RETIRED_KEYS[protocol] ?? [])].map((key) => key.toLowerCase()),
  );
  const rest = Object.entries(settings).filter(([key]) => !known.has(key.toLowerCase()));
  return rest.length > 0 ? Object.fromEntries(rest) : undefined;
}
