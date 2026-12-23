type Raw = Record<string, unknown>;

function firstObject(list: unknown): Raw {
  const first: unknown = Array.isArray(list) ? list[0] : undefined;
  return first && typeof first === 'object' ? (first as Raw) : {};
}

// Mirrors outboundcompat.FlattenServer: xray-core 26.12.22 (#7505) refuses the nested
// list, but pasted JSON still carries it until the save rewrites it.
export function flatServerSettings(settings: Raw): Raw {
  const { vnext, servers, ...flat } = settings;
  const nested = vnext ?? servers;
  if (nested === undefined || flat.address) return flat;
  const { users, ...server } = firstObject(nested);
  return { ...flat, ...server, ...firstObject(users) };
}
