import { z } from 'zod';

export const OutboundSubscriptionSchema = z.object({
  id: z.number(),
  remark: z.string(),
  url: z.string(),
  enabled: z.boolean(),
  allowPrivate: z.boolean(),
  allowInsecure: z.boolean(),
  userAgent: z.string(),
  tagPrefix: z.string(),
  updateInterval: z.number(),
  prepend: z.boolean(),
  lastUpdated: z.number(),
  lastError: z.string(),
  outboundCount: z.number(),
});
export type OutboundSubscription = z.infer<typeof OutboundSubscriptionSchema>;

export const OutboundSubscriptionListSchema = z.array(OutboundSubscriptionSchema);

// The server replaces every one of these on an update, so a partial body would clear the rest.
export const OutboundSubscriptionFormSchema = OutboundSubscriptionSchema.pick({
  remark: true,
  tagPrefix: true,
  userAgent: true,
  updateInterval: true,
  enabled: true,
  allowPrivate: true,
  allowInsecure: true,
  prepend: true,
}).extend({
  url: z.string().trim().min(1, 'pages.xray.outboundSub.toastUrlRequired'),
});
export type OutboundSubscriptionFormValues = z.infer<typeof OutboundSubscriptionFormSchema>;

export const OutboundSubscriptionPreviewSchema = z.array(
  z.object({ tag: z.string().optional(), protocol: z.string().optional() }),
);
