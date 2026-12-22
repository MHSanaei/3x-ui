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

export const DnsServerObjectInnerSchema = z.object({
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
    if (typeof val !== 'object' || val === null || Array.isArray(val)) return val;
    const v = val as Record<string, unknown>;
    if (v.expectIPs && !v.expectedIPs) {
      return { ...v, expectedIPs: v.expectIPs };
    }
    return val;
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

export const DnsObjectSchema = z.object({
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
export type DnsObject = z.infer<typeof DnsObjectSchema>;
