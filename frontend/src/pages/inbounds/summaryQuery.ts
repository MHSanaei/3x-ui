import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';

import { HttpUtil } from '@/utils';

const count = z.number().int().nonnegative();
const summaryRowSchema = z.object({
  id: z.number().int().positive(),
  remark: z.string(),
  enable: z.boolean(),
  port: z.number().int(),
  protocol: z.string(),
  nodeId: z.number().int().nullable(),
  originNodeGuid: z.string(),
  up: count,
  down: count,
  total: count,
  expiryTime: z.number().int(),
  counts: z.object({
    total: count,
    active: count,
    disabled: count,
    depleted: count,
    expiring: count,
  }),
  online: count.nullable(),
  onlineAttribution: z.enum(['pending', 'unavailable', 'inbound', 'node', 'unsupported']),
});

export const inboundSummarySchema = z.array(summaryRowSchema);
export type InboundSummaryRow = z.infer<typeof summaryRowSchema>;

export function summaryTableState(hasRows: boolean, pending: boolean, failed: boolean) {
  if (hasRows) return 'ready';
  if (failed) return 'error';
  return pending ? 'loading' : 'ready';
}

export function hostActionReady(hostsFetched: boolean, hostsFailed: boolean) {
  return hostsFetched && !hostsFailed;
}

// Draft: leave disabled until the backend contract and action inventory are complete.
// Use a separate cache key so a hydrated edit row cannot overwrite a summary.
export function useInboundSummary(enabled: boolean) {
  return useQuery({
    queryKey: ['inbounds', 'summary-v1'],
    enabled,
    queryFn: async () => {
      const msg = await HttpUtil.get('/panel/api/inbounds/summary', undefined, { silent: true });
      if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch inbound summary');
      return inboundSummarySchema.parse(msg.obj);
    },
  });
}
