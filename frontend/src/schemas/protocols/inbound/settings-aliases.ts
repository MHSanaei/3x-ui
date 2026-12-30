const USERS_KEY: Record<string, string> = {
  http: 'accounts',
  mixed: 'accounts',
  vless: 'clients',
  vmess: 'clients',
  trojan: 'clients',
  shadowsocks: 'clients',
  hysteria: 'clients',
  masque: 'clients',
};

// The core also reads each account list as "users"; the panel stores it as accounts or clients.
// As in the core, a list already under that name wins.
function foldUsersAlias(protocol: string, settings: unknown): unknown {
  const key = USERS_KEY[protocol];
  if (!key || !settings || typeof settings !== 'object' || !('users' in settings)) return settings;
  const { users, ...rest } = settings as Record<string, unknown>;
  return rest[key] == null && users != null ? { ...rest, [key]: users } : rest;
}

const TUNNEL_RENAMED: Record<string, string> = {
  address: 'rewriteAddress',
  port: 'rewritePort',
  network: 'allowedNetwork',
};

// Here the core prefers the old name of a Tunnel's target when it is set.
function foldTunnelNames(settings: Record<string, unknown>): Record<string, unknown> {
  const folded = { ...settings };
  for (const [old, renamed] of Object.entries(TUNNEL_RENAMED)) {
    if (folded[old] != null && folded[old] !== 0) folded[renamed] = folded[old];
    delete folded[old];
  }
  if ('allowedNetwork' in folded) folded.allowedNetwork = foldNetworkList(folded.allowedNetwork);
  return folded;
}

// The core reads either list in any order and letter case, or as an array of names.
function foldNetworkList(value: unknown): unknown {
  const names = typeof value === 'string' ? value.split(',') : value;
  if (!Array.isArray(names)) return value;
  const given = names.map((name) => String(name).toLowerCase());
  return ['tcp', 'udp'].filter((name) => given.includes(name)).join(',') || value;
}

const SS_METHOD_ALIASES: Record<string, string> = {
  aead_aes_128_gcm: 'aes-128-gcm',
  aead_aes_256_gcm: 'aes-256-gcm',
  aead_chacha20_poly1305: 'chacha20-ietf-poly1305',
  aead_xchacha20_poly1305: 'xchacha20-ietf-poly1305',
  'xchacha20-poly1305': 'xchacha20-ietf-poly1305',
};

function foldShadowsocksValues(settings: Record<string, unknown>): Record<string, unknown> {
  const folded = { ...settings };
  if (typeof folded.method === 'string') {
    const method = folded.method.toLowerCase();
    folded.method = SS_METHOD_ALIASES[method] ?? method;
  }
  if ('network' in folded) folded.network = foldNetworkList(folded.network);
  return folded;
}

// Values the core runs as its default, which the form refuses as written.
function foldDefaultValues(protocol: string, settings: Record<string, unknown>) {
  const { mtu, ...rest } = settings;
  if (mtu === 0 && (protocol === 'wireguard' || protocol === 'masque')) return rest;
  if (protocol === 'vless' && settings.encryption === '')
    return { ...settings, encryption: 'none' };
  // Only the exact "password" asks for one.
  if (protocol === 'mixed' && typeof settings.auth === 'string' && settings.auth !== 'password') {
    return { ...settings, auth: 'noauth' };
  }
  return settings;
}

// Reads settings under every name the core accepts and returns the one the form edits.
export function foldSettingsAliases(protocol: string, settings: unknown): unknown {
  const folded = foldUsersAlias(protocol, settings);
  if (!folded || typeof folded !== 'object') return folded;
  if (protocol === 'tunnel') return foldTunnelNames(folded as Record<string, unknown>);
  if (protocol === 'shadowsocks') return foldShadowsocksValues(folded as Record<string, unknown>);
  return foldDefaultValues(protocol, folded as Record<string, unknown>);
}
