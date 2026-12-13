import { z } from 'zod';

export const SubBalancerStrategySchema = z.enum(['leastLoad', 'leastPing', 'random', 'roundRobin']);
export type SubBalancerStrategy = z.infer<typeof SubBalancerStrategySchema>;

export const SubBalancerProblemCodeSchema = z.enum([
  'unknown_inbound',
  'disabled_inbound',
  'json_incapable_protocol',
  'inbound_without_clients',
  'hosts_excluded_from_json',
  'no_members',
]);
export type SubBalancerProblemCode = z.infer<typeof SubBalancerProblemCodeSchema>;

export const SubBalancerProblemSchema = z.object({
  code: SubBalancerProblemCodeSchema,
  inboundIds: z.array(z.number()).optional(),
  detail: z.string().optional(),
});
export type SubBalancerProblem = z.infer<typeof SubBalancerProblemSchema>;

// Absolute http(s) URL with a host, like the Go side's strict ValidProbeURL.
// URL() is no use: it repairs hostless forms such as "http:opaque".
function isHttpUrl(value: string): boolean {
  return /^https?:\/\/[^\s/?#]+(?=[/:?#]|$)/i.test(value);
}

// Go duration strings ("90s", "1m30s") under the per-balancer floor the Go
// side enforces against flapping.
const DURATION_RE = /^(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+$/;
const DURATION_PART_RE = /(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h)/g;

function isAtLeastOneMinute(value: string): boolean {
  if (!DURATION_RE.test(value)) return false;
  const units: Record<string, number> = {
    ns: 1e-9,
    us: 1e-6,
    µs: 1e-6,
    ms: 1e-3,
    s: 1,
    m: 60,
    h: 3600,
  };
  let seconds = 0;
  for (const [, amount, unit] of value.matchAll(DURATION_PART_RE)) {
    seconds += Number(amount) * units[unit];
  }
  return seconds >= 60;
}

export const MAX_OBSERVATORY_SAMPLING = 1000;

export const SubBalancerObservatorySchema = z.object({
  destination: z.string().refine(
    // Go trims before validating, so a padded value is valid there too.
    (v) => v.trim() === '' || isHttpUrl(v.trim()),
    'pages.settings.subBalancers.errObservatoryDestination',
  ),
  interval: z
    .string()
    .refine(
      (v) => v === '' || isAtLeastOneMinute(v),
      'pages.settings.subBalancers.errObservatoryInterval',
    ),
  // Read side stays at the historical check so a row stored before the cap
  // still lists; the renderer falls back to the panel value for it.
  sampling: z.number().int().positive(),
});
export type SubBalancerObservatory = z.infer<typeof SubBalancerObservatorySchema>;

export const SubBalancerSchema = z.object({
  id: z.number(),
  remark: z.string(),
  strategy: SubBalancerStrategySchema,
  inboundIds: z.array(z.number()),
  memberWeights: z.record(z.string(), z.number()).nullish(),
  observatory: SubBalancerObservatorySchema.partial().nullish(),
  sortOrder: z.number(),
  enabled: z.boolean(),
  // Advisories from the list API; create/update responses omit them.
  problems: z.array(SubBalancerProblemSchema).optional(),
  createdAt: z.number().optional(),
  updatedAt: z.number().optional(),
});
export type SubBalancer = z.infer<typeof SubBalancerSchema>;

export const SubBalancerListSchema = z.array(SubBalancerSchema);

// An empty member keeps the panel value; undefined means "no override".
export const SubBalancerObservatoryFormSchema = z.object({
  destination: SubBalancerObservatorySchema.shape.destination.optional(),
  interval: SubBalancerObservatorySchema.shape.interval.optional(),
  // null is InputNumber's cleared value; submit drops it.
  sampling: z
    .number({ error: 'pages.settings.subBalancers.errObservatorySampling' })
    .int('pages.settings.subBalancers.errObservatorySampling')
    .min(1, 'pages.settings.subBalancers.errObservatorySampling')
    .max(MAX_OBSERVATORY_SAMPLING, 'pages.settings.subBalancers.errObservatorySampling')
    .nullish(),
});
export type SubBalancerObservatoryFormValues = z.infer<typeof SubBalancerObservatoryFormSchema>;

export const SubBalancerFormSchema = z.object({
  remark: z
    .string()
    .trim()
    .min(1, 'pages.settings.subBalancers.errRemarkRequired')
    .max(256, 'pages.settings.subBalancers.errRemarkRequired'),
  strategy: SubBalancerStrategySchema,
  inboundIds: z
    .array(z.number().int().positive())
    .min(1, 'pages.settings.subBalancers.errInboundsRequired'),
  // inboundId (stringified) -> leastLoad weight; absent members weigh 1.0.
  memberWeights: z
    .record(
      z.string(),
      z
        .number({ error: 'pages.settings.subBalancers.errWeightPositive' })
        .positive('pages.settings.subBalancers.errWeightPositive'),
    )
    .optional(),
  observatory: SubBalancerObservatoryFormSchema.optional(),
  sortOrder: z
    .number({ error: 'pages.settings.subBalancers.errSortOrder' })
    .int('pages.settings.subBalancers.errSortOrder')
    .min(1, 'pages.settings.subBalancers.errSortOrder'),
  enabled: z.boolean(),
});
export type SubBalancerFormValues = z.infer<typeof SubBalancerFormSchema>;
