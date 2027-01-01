// port is 0 when the entry carries none, as the backend's parseHostAndPort reads it.
export function splitHostEntry(entry: string): { address: string; port: number } {
  const value = entry.trim();
  if (value.startsWith('[')) {
    const close = value.indexOf(']');
    if (close === -1) return { address: value, port: 0 };
    const [, prefix = '', port = ''] = /^(\/\d+)?(?::(\d+))?$/.exec(value.slice(close + 1)) ?? [];
    return { address: value.slice(1, close) + prefix, port: Number(port) };
  }
  if (value.split(':').length > 2) return { address: value, port: 0 };
  const colon = value.lastIndexOf(':');
  return colon !== -1 && /^\d+$/.test(value.slice(colon + 1))
    ? { address: value.slice(0, colon), port: Number(value.slice(colon + 1)) }
    : { address: value, port: 0 };
}

// Port 0 means "inherit the inbound port", so it leaves the addresses bare.
export function withHostPort(entries: string[], port: number): string[] {
  return entries.map((entry) => {
    const { address } = splitHostEntry(entry);
    if (!port || port <= 0) return address;
    return address.includes(':') ? `[${address}]:${port}` : `${address}:${port}`;
  });
}
