import { z } from 'zod';

import { FlowSchema, SniffingSchema } from '@/schemas/primitives';

export const VlessFallbackSchema = z.object({
  name: z.string().default(''),
  alpn: z.string().default(''),
  path: z.string().default(''),
  dest: z.union([z.string(), z.number()]).default(''),
  xver: z.number().int().min(0).default(0),
  // Not in the form: the core works out the network of `dest` when this is absent.
  type: z.string().optional(),
});
export type VlessFallback = z.infer<typeof VlessFallbackSchema>;

export const VlessClientSchema = z.object({
  id: z.string().min(1),
  email: z.string().min(1),
  flow: FlowSchema.default(''),
  limitIp: z.number().int().min(0).default(0),
  totalGB: z.number().int().min(0).default(0),
  expiryTime: z.number().int().default(0),
  enable: z.boolean().default(true),
  tgId: z
    .union([z.number(), z.string()])
    .transform((v) => Number(v) || 0)
    .default(0),
  subId: z.string().default(''),
  comment: z.string().default(''),
  reset: z.number().int().min(0).default(0),
  reverse: z
    .object({
      tag: z.string(),
      sniffing: SniffingSchema.optional(),
    })
    .optional(),
  created_at: z.number().int().optional(),
  updated_at: z.number().int().optional(),
});
export type VlessClient = z.infer<typeof VlessClientSchema>;

export const VISION_SEED_DEFAULT = [900, 500, 900, 256];

export const VlessInboundSettingsSchema = z.object({
  clients: z.array(VlessClientSchema).default([]),
  decryption: z.string().min(1).default('none'),
  encryption: z.string().min(1).default('none'),
  fallbacks: z.array(VlessFallbackSchema).default([]),
  // Not in the form: the flow of every client that names none.
  flow: z.string().optional(),
  // Four numbers or more; the core draws a random number below the second and the fourth.
  // A cleared slot is null and takes the core's own value for that position.
  testseed: z.preprocess(
    (seed) => (Array.isArray(seed) ? seed.map((n, i) => n ?? VISION_SEED_DEFAULT[i]) : seed),
    z
      .array(z.number().int().min(0))
      .min(4)
      .refine((seed) => seed[1] > 0 && seed[3] > 0)
      .optional(),
  ),
});
export type VlessInboundSettings = z.infer<typeof VlessInboundSettingsSchema>;
