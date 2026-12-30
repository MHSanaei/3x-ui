import { z } from 'zod';

import { InboundPortSchema, SniffingSchema } from '@/schemas/primitives';
import { InboundSettingsSchema } from '@/schemas/protocols/inbound';
import { SecuritySettingsSchema } from '@/schemas/protocols/security';
import { NetworkSettingsSchema, StreamExtrasSchema } from '@/schemas/protocols/stream';

export const StreamSettingsSchema =
  NetworkSettingsSchema.and(SecuritySettingsSchema).and(StreamExtrasSchema);
export type StreamSettings = z.infer<typeof StreamSettingsSchema>;

// The int64 counters arrive as JS numbers, so one past Number.MAX_SAFE_INTEGER loses precision.
export const InboundCoreSchema = z.object({
  id: z.number().int().optional(),
  up: z.number().int().min(0).default(0),
  down: z.number().int().min(0).default(0),
  total: z.number().int().min(0).default(0),
  remark: z.string().default(''),
  enable: z.boolean().default(true),
  expiryTime: z.number().int().default(0),
  listen: z.string().default(''),
  port: InboundPortSchema,
  tag: z.string().default(''),
  shareAddrStrategy: z.enum(['node', 'listen', 'custom']).default('node'),
  shareAddr: z.string().default(''),
  sniffing: SniffingSchema.default({
    enabled: false,
    destOverride: ['http', 'tls', 'quic', 'fakedns'],
    metadataOnly: false,
    routeOnly: false,
    ipsExcluded: [],
    domainsExcluded: [],
  }),
  streamSettings: StreamSettingsSchema.optional(),
  clientStats: z.string().optional(),
});
export type InboundCore = z.infer<typeof InboundCoreSchema>;

// Full Inbound = core fields + the protocol/settings discriminated union.
// Consumers narrow on `.protocol` to access the matching `.settings`
// branch with full type safety.
export const InboundSchema = InboundCoreSchema.and(InboundSettingsSchema);
export type Inbound = z.infer<typeof InboundSchema>;
