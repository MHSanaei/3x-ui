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
export function foldUsersAlias(protocol: string, settings: unknown): unknown {
  const key = USERS_KEY[protocol];
  if (!key || !settings || typeof settings !== 'object' || !('users' in settings)) return settings;
  const { users, ...rest } = settings as Record<string, unknown>;
  return rest[key] == null && users != null ? { ...rest, [key]: users } : rest;
}
