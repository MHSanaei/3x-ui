import { z } from 'zod';

import { PortSchema } from '@/schemas/primitives';

export const DnsQueryStrategySchema = z.enum(['UseIP', 'UseIPv4', 'UseIPv6', 'UseSystem']);
export type DnsQueryStrategy = z.infer<typeof DnsQueryStrategySchema>;

const DnsHostValueSchema = z.union([z.string(), z.array(z.string())]);
export const DnsHostsSchema = z.record(z.string(), DnsHostValueSchema);
export type DnsHosts = z.infer<typeof DnsHostsSchema>;

// The schemes Xray dials as a URL; udp:// and udp+local:// came with xray-core 26.12.22 (#7420).
export function isDnsUrlAddress(address: string): boolean {
  return /^((https|h2c|tcp|udp)(\+local)?|quic\+local):\/\//i.test(address.trim());
}

export function isSpecialDnsAddress(address: string): boolean {
  return /^(localhost|fakedns)$/i.test(address.trim());
}

// Xray takes a URL server's port from the URL and ignores the "port" key, and localhost and
// fakedns have none; only a plain address uses it.
export function defaultDnsPortForAddress(address: string): number | undefined {
  const trimmed = address.trim();
  if (isDnsUrlAddress(trimmed) || isSpecialDnsAddress(trimmed)) return undefined;
  return 53;
}

// Go matches JSON keys in any case, so the core still obeys a key stored in another spelling.
// Renaming it keeps one object from holding both.
export function renameToKnownKeys(val: unknown, known: string[]): unknown {
  if (typeof val !== 'object' || val === null || Array.isArray(val)) return val;
  const source = val as Record<string, unknown>;
  const byLowerCase = new Map(known.map((key) => [key.toLowerCase(), key]));
  const out: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(source)) {
    const name = byLowerCase.get(key.toLowerCase()) ?? key;
    if (name === key || !(name in source)) out[name] = value;
  }
  return out;
}

export const DnsServerObjectInnerSchema = z.looseObject({
  id: z.string().optional(),
  address: z.string(),
  port: PortSchema.optional(),
  domains: z.array(z.string()).optional(),
  expectedIPs: z.array(z.string()).optional(),
  unexpectedIPs: z.array(z.string()).optional(),
  skipFallback: z.boolean().optional(),
  finalQuery: z.boolean().optional(),
  tag: z.string().optional(),
  clientIP: z.string().optional(),
  queryStrategy: DnsQueryStrategySchema.optional(),
  disableCache: z.boolean().optional(),
  timeoutMs: z.number().int().min(0).default(4000),
  serveStale: z.boolean().optional(),
  serveExpiredTTL: z.number().int().min(0).optional(),
});

export const DnsServerObjectSchema = z
  .preprocess((val) => {
    const known = [...Object.keys(DnsServerObjectInnerSchema.shape), 'expectIPs'];
    const renamed = renameToKnownKeys(val, known);
    if (typeof renamed !== 'object' || renamed === null || !('expectIPs' in renamed)) {
      return renamed;
    }
    const { expectIPs, ...rest } = renamed as Record<string, unknown>;
    const expected = rest.expectedIPs;
    const hasExpected = Array.isArray(expected) ? expected.length > 0 : Boolean(expected);
    return hasExpected ? rest : { ...rest, expectedIPs: expectIPs };
  }, DnsServerObjectInnerSchema)
  .transform((v) => {
    if (v.port === undefined) {
      const def = defaultDnsPortForAddress(v.address);
      if (def !== undefined) {
        return { ...v, port: def };
      }
    }
    return v;
  });
export type DnsServerObject = z.infer<typeof DnsServerObjectSchema>;

export const DnsServerEntrySchema = z.union([z.string(), DnsServerObjectSchema]);
export type DnsServerEntry = z.infer<typeof DnsServerEntrySchema>;

const DnsObjectInnerSchema = z.looseObject({
  tag: z.string().optional(),
  hosts: DnsHostsSchema.optional(),
  servers: z.array(DnsServerEntrySchema).optional(),
  script: z.string().optional(),
  clientIp: z.string().optional(),
  queryStrategy: DnsQueryStrategySchema.default('UseIP'),
  disableCache: z.boolean().default(false),
  disableFallback: z.boolean().default(false),
  disableFallbackIfMatch: z.boolean().default(false),
  enableParallelQuery: z.boolean().default(false),
  useSystemHosts: z.boolean().default(false),
  serveStale: z.boolean().default(false),
  serveExpiredTTL: z.number().int().min(0).default(0),
});

export const DnsObjectSchema = z.preprocess(
  (val) => renameToKnownKeys(val, Object.keys(DnsObjectInnerSchema.shape)),
  DnsObjectInnerSchema,
);
export type DnsObject = z.infer<typeof DnsObjectSchema>;
