import { asStringList } from '@/lib/xray/csv';

type Json = Record<string, unknown>;

const isObject = (value: unknown): value is Json =>
  !!value && typeof value === 'object' && !Array.isArray(value);

const lower = (value: unknown) => (typeof value === 'string' ? value.toLowerCase() : value);

function withLowerCase(value: unknown, key: string, blank: string): unknown {
  if (!isObject(value) || typeof value[key] !== 'string') return value;
  return { ...value, [key]: lower(value[key]) || blank };
}

function canonicalTlsValues(tls: Json): Json {
  const out = { ...tls };
  for (const key of ['minVersion', 'maxVersion']) if (out[key] === '') delete out[key];
  for (const key of ['alpn', 'curvePreferences']) {
    if (typeof out[key] === 'string') out[key] = asStringList(out[key]);
  }
  if (Array.isArray(out.certificates)) {
    out.certificates = out.certificates.map((c) => withLowerCase(c, 'usage', 'encipherment'));
  }
  if (isObject(out.settings)) out.settings = withLowerCase(out.settings, 'fingerprint', '');
  return out;
}

/** Rewrites, in place, the looser spellings xray-core takes for a stream's security to the panel's. */
export function canonicalizeStreamSecurity(stream: Json): void {
  if (typeof stream.security === 'string') stream.security = lower(stream.security) || 'none';
  if (isObject(stream.tlsSettings)) stream.tlsSettings = canonicalTlsValues(stream.tlsSettings);
}
