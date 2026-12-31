import { z } from 'zod';

export const RuleProtocolSchema = z.enum(['http', 'tls', 'quic', 'bittorrent']);
export type RuleProtocol = z.infer<typeof RuleProtocolSchema>;

const PortValueSchema = z.union([z.number().int().min(0).max(65535), z.string()]);

// The core reads a list from an array or from one comma separated string.
const CoreStringListSchema = z.preprocess(
  (val) => (typeof val === 'string' ? val.split(',') : val),
  z.array(z.string()),
);

export const RuleWebhookSchema = z.looseObject({
  url: z.string(),
  deduplication: z.number().int().min(0).optional(),
  headers: z.record(z.string(), z.string()).optional(),
});
export type RuleWebhook = z.infer<typeof RuleWebhookSchema>;

export const RuleObjectSchema = z
  .object({
    type: z.literal('field').default('field'),
    enabled: z.boolean().optional(),
    comment: z.string().optional(),
    domain: z.union([z.array(z.string()), z.string()]).nullish(),
    domains: z.union([z.array(z.string()), z.string()]).nullish(),
    ip: z.union([z.array(z.string()), z.string()]).nullish(),
    port: PortValueSchema.optional(),
    sourcePort: PortValueSchema.optional(),
    localPort: PortValueSchema.optional(),
    network: z
      .preprocess((val) => (Array.isArray(val) ? val.join(',') : val), z.string())
      .optional(),
    sourceIP: z.union([z.array(z.string()), z.string()]).nullish(),
    source: z.union([z.array(z.string()), z.string()]).nullish(),
    localIP: CoreStringListSchema.optional(),
    user: CoreStringListSchema.optional(),
    vlessRoute: PortValueSchema.optional(),
    inboundTag: CoreStringListSchema.optional(),
    protocol: CoreStringListSchema.optional(),
    attrs: z.record(z.string(), z.string()).optional(),
    process: CoreStringListSchema.optional(),
    localOS: CoreStringListSchema.optional(),
    outboundTag: z.string().optional(),
    balancerTag: z.string().optional(),
    ruleTag: z.string().optional(),
    webhook: RuleWebhookSchema.optional(),
  })
  .loose();
export type RuleObject = z.infer<typeof RuleObjectSchema>;

export const BalancerStrategyTypeSchema = z.enum([
  'random',
  'roundRobin',
  'leastPing',
  'leastLoad',
]);
export type BalancerStrategyType = z.infer<typeof BalancerStrategyTypeSchema>;

// The core lower-cases the name and takes an empty one as random.
export function normalizeStrategyType(type: unknown): unknown {
  if (type === '') return 'random';
  if (typeof type !== 'string') return type;
  const name = type.toLowerCase();
  return BalancerStrategyTypeSchema.options.find((option) => option.toLowerCase() === name) ?? type;
}

export const BalancerCostObjectSchema = z.object({
  regexp: z.boolean().default(false),
  match: z.string(),
  value: z.number().optional(),
});
export type BalancerCostObject = z.infer<typeof BalancerCostObjectSchema>;

export const BalancerStrategySettingsSchema = z.object({
  expected: z.number().int().min(0).optional(),
  maxRTT: z.string().optional(),
  tolerance: z.number().min(0).max(1).optional(),
  baselines: z.array(z.string()).optional(),
  costs: z.array(BalancerCostObjectSchema).optional(),
});
export type BalancerStrategySettings = z.infer<typeof BalancerStrategySettingsSchema>;

export const BalancerStrategySchema = z.object({
  type: z.preprocess(normalizeStrategyType, BalancerStrategyTypeSchema.default('random')),
  settings: BalancerStrategySettingsSchema.optional(),
});
export type BalancerStrategy = z.infer<typeof BalancerStrategySchema>;

export const BalancerObjectSchema = z.object({
  tag: z.string().trim().min(1),
  selector: CoreStringListSchema.pipe(z.array(z.string()).min(1)),
  fallbackTag: z.string().optional(),
  strategy: BalancerStrategySchema.optional(),
});
export type BalancerObject = z.infer<typeof BalancerObjectSchema>;
