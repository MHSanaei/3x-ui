import { z } from 'zod';

export const NodeLimitTotalSchema = z
  .number('pages.clients.nodeLimitInvalid')
  .int()
  .positive('pages.clients.nodeLimitInvalid');

// One row sent to POST /clients/:email/nodeLimits; total is in bytes.
export const NodeLimitInputSchema = z.object({
  nodeId: z.number().int().positive(),
  total: NodeLimitTotalSchema,
});

export const NodeLimitsFormSchema = z.object({
  nodeLimits: z.array(NodeLimitInputSchema.extend({ used: z.number(), stored: z.boolean() })),
});

export type NodeLimitInput = z.infer<typeof NodeLimitInputSchema>;
export type NodeLimitsFormValues = z.infer<typeof NodeLimitsFormSchema>;
