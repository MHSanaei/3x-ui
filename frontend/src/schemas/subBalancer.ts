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
  'invalid_observatory_destination',
  'invalid_observatory_interval',
  'invalid_observatory_sampling',
  'invalid_observatory_timing',
]);
export type SubBalancerProblemCode = z.infer<typeof SubBalancerProblemCodeSchema>;

export const SubBalancerProblemSchema = z.object({
  code: SubBalancerProblemCodeSchema,
  inboundIds: z.array(z.number()).optional(),
  detail: z.string().optional(),
});
export type SubBalancerProblem = z.infer<typeof SubBalancerProblemSchema>;

export const MAX_OBSERVATORY_SAMPLING = 1000;

// Read side is structural only: an invalid stored value must stay visible and
// editable instead of failing the whole list parse. 0/absent sampling = inherit.
export const SubBalancerObservatorySchema = z.object({
  destination: z.string().nullable().optional(),
  interval: z.string().nullable().optional(),
  sampling: z.number().int().nullable().optional(),
});
export type SubBalancerObservatory = z.infer<typeof SubBalancerObservatorySchema>;

export const SubBalancerSchema = z.object({
  id: z.number(),
  remark: z.string(),
  strategy: SubBalancerStrategySchema,
  inboundIds: z.array(z.number()),
  memberWeights: z.record(z.string(), z.number()).nullish(),
  observatory: SubBalancerObservatorySchema.nullish(),
  sortOrder: z.number(),
  enabled: z.boolean(),
  // Advisories from the list API; create/update responses omit them.
  problems: z.array(SubBalancerProblemSchema).optional(),
  createdAt: z.number().optional(),
  updatedAt: z.number().optional(),
});
export type SubBalancer = z.infer<typeof SubBalancerSchema>;

export const SubBalancerListSchema = z.array(SubBalancerSchema);

// Minimal structural checks only; the backend owns URL and Go-duration rules.
export const SubBalancerObservatoryFormSchema = z.object({
  destination: z
    .string()
    .trim()
    .refine(
      (v) => v === '' || !/\s/.test(v),
      'pages.settings.subBalancers.errObservatoryDestination',
    )
    .optional(),
  interval: z
    .string()
    .trim()
    .refine((v) => v === '' || !/\s/.test(v), 'pages.settings.subBalancers.errObservatoryInterval')
    .optional(),
  // null is InputNumber's cleared value; submit drops it (absent = inherit).
  sampling: z
    .number({ error: 'pages.settings.subBalancers.errObservatorySampling' })
    .int('pages.settings.subBalancers.errObservatorySampling')
    .min(1, 'pages.settings.subBalancers.errObservatorySampling')
    .max(MAX_OBSERVATORY_SAMPLING, 'pages.settings.subBalancers.errObservatorySampling')
    .nullish(),
});
export type SubBalancerObservatoryFormValues = z.infer<typeof SubBalancerObservatoryFormSchema>;

// Trims the text members and drops empty/zero members: absent means inherit.
export function normalizeObservatoryOverride(
  observatory: SubBalancerObservatory | SubBalancerObservatoryFormValues | null | undefined,
): SubBalancerObservatoryFormValues | undefined {
  if (!observatory) return undefined;
  const normalized: SubBalancerObservatoryFormValues = {};
  const destination = observatory.destination?.trim();
  if (destination) normalized.destination = destination;
  const interval = observatory.interval?.trim();
  if (interval) normalized.interval = interval;
  if (typeof observatory.sampling === 'number' && observatory.sampling !== 0) {
    normalized.sampling = observatory.sampling;
  }
  return Object.keys(normalized).length > 0 ? normalized : undefined;
}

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
