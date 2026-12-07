import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';

import { keys } from '@/api/queryKeys';
import { InboundSummaryRowSchema } from '@/generated/zod';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil } from '@/utils';

const count = z.number().int().nonnegative();
const summaryRowSchema = InboundSummaryRowSchema.extend({
  online: count.nullable(),
  onlineAttribution: z.enum(['pending', 'unavailable', 'inbound', 'node', 'unsupported']),
});

export const inboundSummarySchema = z.array(summaryRowSchema);
export type InboundSummaryRow = z.infer<typeof summaryRowSchema>;
export const SUMMARY_REFRESH_INTERVAL_MS = 30_000;

export function summaryTableState(hasRows: boolean, pending: boolean, failed: boolean) {
  if (hasRows) return 'ready';
  if (failed) return 'error';
  return pending ? 'loading' : 'ready';
}

export function summaryToInbound(row: InboundSummaryRow) {
  return new DBInbound({
    ...row,
    settings: { network: row.network, allowedNetwork: row.network, udp: row.udpSupported },
    streamSettings: { network: row.network, security: row.security },
  });
}

export function useInboundSummary(enabled: boolean) {
  return useQuery({
    queryKey: keys.inbounds.summary(),
    enabled,
    queryFn: async ({ signal }) => {
      const msg = await HttpUtil.get('/panel/api/inbounds/summary', undefined, {
        silent: true,
        signal,
      });
      if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch inbound summary');
      return inboundSummarySchema.parse(msg.obj);
    },
    staleTime: 10000,
    // Refresh time-based classifications and presence without reacting to every traffic event.
    refetchInterval: SUMMARY_REFRESH_INTERVAL_MS,
    refetchIntervalInBackground: false,
  });
}
