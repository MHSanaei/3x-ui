// One entry of POST /panel/api/clients/ips/:email. `node` is the node the IP connects
// through, '' for this panel or when unknown.
export type ClientIpInfo = {
  ip: string;
  time: string;
  node: string;
};

// Also accepts the legacy shape, a plain array of "ip (time)" strings from older panels.
export function normalizeClientIps(obj: unknown): ClientIpInfo[] {
  if (!Array.isArray(obj)) return [];
  const out: ClientIpInfo[] = [];
  for (const x of obj) {
    if (typeof x === 'string') {
      if (x.length > 0) out.push({ ip: x, time: '', node: '' });
      continue;
    }
    if (x && typeof x === 'object') {
      const o = x as Record<string, unknown>;
      const ip = typeof o.ip === 'string' ? o.ip : '';
      if (!ip) continue;
      out.push({
        ip,
        time: typeof o.time === 'string' ? o.time : '',
        node: typeof o.node === 'string' ? o.node : '',
      });
    }
  }
  return out;
}
