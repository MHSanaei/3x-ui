type Json = Record<string, unknown>;

const isObject = (value: unknown): value is Json =>
  !!value && typeof value === 'object' && !Array.isArray(value);

// Split as the core does, without trimming: a header value may start with a space.
const asList = (value: unknown) => (typeof value === 'string' ? value.split(',') : value);

function canonicalMessage(message: unknown): unknown {
  if (!isObject(message)) return message;
  const out = { ...message };
  if ('path' in out) out.path = asList(out.path);
  if (Array.isArray(out.path)) {
    // The core serves "/" for an empty list, and the path field leaves a blank entry behind.
    const paths = out.path.filter((path) => path !== '');
    out.path = paths.length > 0 ? paths : ['/'];
  }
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
