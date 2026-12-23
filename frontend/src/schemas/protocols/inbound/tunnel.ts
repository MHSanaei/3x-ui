import { z } from 'zod';

import { OptionalUserLevelSchema } from './user-level';

export const TunnelNetworkSchema = z.enum(['tcp', 'udp', 'tcp,udp']);
export type TunnelNetwork = z.infer<typeof TunnelNetworkSchema>;

// Tunnel inbound (Xray's `dokodemo-door`-style transparent forwarder).
// `portMap` is persisted as Record<string, string> on the wire — the panel
// flattens an internal array-of-{name,value} into that map via toV2Headers
// with arr=false.
export const TunnelInboundSettingsSchema = z.object({
  rewriteAddress: z.string().optional(),
  // A cleared field is null (#5516); like 0, it keeps the original port. The trailing .optional()
  // keeps the key optional in the inferred type.
  rewritePort: z
    .number()
    .int()
    .min(0)
    .max(65535)
    .nullable()
    .transform((v) => v || undefined)
    .optional(),
  portMap: z.record(z.string(), z.string()).default({}),
  allowedNetwork: TunnelNetworkSchema.default('tcp,udp'),
  followRedirect: z.boolean().default(false),
  userLevel: OptionalUserLevelSchema,
});
export type TunnelInboundSettings = z.infer<typeof TunnelInboundSettingsSchema>;
