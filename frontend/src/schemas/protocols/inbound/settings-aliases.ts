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
  return folded;
}

// Reads settings under every name the core accepts and returns the one the form edits.
export function foldSettingsAliases(protocol: string, settings: unknown): unknown {
  if (protocol !== 'tunnel') return foldUsersAlias(protocol, settings);
  if (!settings || typeof settings !== 'object') return settings;
  return foldTunnelNames(settings as Record<string, unknown>);
}
