import { z } from 'zod';

export const SniffingDestSchema = z.enum(['http', 'tls', 'quic', 'fakedns']);
export type SniffingDest = z.infer<typeof SniffingDestSchema>;

// Mirrors SniffingConfig.Build, which folds these spellings into the four protocols.
const DEST_ALIASES: Readonly<Record<string, SniffingDest>> = {
  https: 'tls',
  ssl: 'tls',
  'fakedns+others': 'fakedns',
};

// The core takes any letter case, and a comma-separated string in place of the list.
export function canonicalSniffingDests(value: unknown): unknown {
  const list = typeof value === 'string' ? value.split(',') : value;
  if (!Array.isArray(list)) return value;
  const dests = list.map((entry) => {
    if (typeof entry !== 'string') return entry;
    const dest = entry.trim().toLowerCase();
    return DEST_ALIASES[dest] ?? dest;
  });
  return [...new Set(dests)];
}

// Without a list the core overrides nothing; DEFAULT_SNIFFING is what the panel offers instead.
export const SniffingSchema = z.object({
  enabled: z.boolean().default(false),
  destOverride: z.preprocess(canonicalSniffingDests, z.array(SniffingDestSchema)).default([]),
  metadataOnly: z.boolean().default(false),
  routeOnly: z.boolean().default(false),
  ipsExcluded: z.array(z.string()).default([]),
  domainsExcluded: z.array(z.string()).default([]),
});
export type Sniffing = z.infer<typeof SniffingSchema>;

export const DEFAULT_SNIFFING: Sniffing = {
  enabled: false,
  destOverride: [...SniffingDestSchema.options],
  metadataOnly: false,
  routeOnly: false,
  ipsExcluded: [],
  domainsExcluded: [],
};
