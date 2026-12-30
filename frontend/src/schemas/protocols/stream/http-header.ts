type Json = Record<string, unknown>;

const isObject = (value: unknown): value is Json =>
  !!value && typeof value === 'object' && !Array.isArray(value);

// Split as the core does, without trimming: a header value may start with a space.
const asList = (value: unknown) => (typeof value === 'string' ? value.split(',') : value);

function canonicalMessage(message: unknown): unknown {
  if (!isObject(message)) return message;
  const out = { ...message };
  if ('path' in out) out.path = asList(out.path);
  // The core serves "/" for an empty list.
  if (Array.isArray(out.path) && out.path.length === 0) out.path = ['/'];
  if (isObject(out.headers)) {
    out.headers = Object.fromEntries(
      Object.entries(out.headers).map(([name, value]) => [name, asList(value)]),
    );
  }
  return out;
}

/** RAW's HTTP camouflage as the panel stores it: the core also reads each list as one string. */
export function canonicalizeHttpHeader(header: unknown): unknown {
  if (!isObject(header)) return header;
  const out = { ...header };
  if (typeof out.type === 'string') out.type = out.type.toLowerCase();
  for (const key of ['request', 'response']) {
    if (key in out) out[key] = canonicalMessage(out[key]);
  }
  return out;
}
