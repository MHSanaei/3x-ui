import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';

import { keys } from '@/api/queryKeys';
import { InboundSummaryRowSchema } from '@/generated/zod';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil } from '@/utils';
import { useSummaryLive } from './useSummaryLive';

const count = z.number().int().nonnegative();
const summaryRowSchema = InboundSummaryRowSchema.extend({
  online: count.nullable(),
  onlineAttribution: z.enum(['pending', 'unavailable', 'inbound', 'node', 'unsupported']),
});

export const inboundSummarySchema = z.array(summaryRowSchema);
export type InboundSummaryRow = z.infer<typeof summaryRowSchema>;
export { SUMMARY_REFRESH_INTERVAL_MS } from './summaryInvalidation';

export function summaryTableState(hasRows: boolean, pending: boolean, failed: boolean) {
  if (hasRows) return 'ready';
  if (failed) return 'error';
  return pending ? 'loading' : 'ready';
}

export function summaryToInbound(row: InboundSummaryRow) {
  return new DBInbound({
    ...row,
    tsubasaAvailable: row.tsubasaAvailable ?? undefined,
    tsubasaRunning: row.tsubasaRunning ?? undefined,
    tsubasaPortEnd: row.tsubasaPortEnd ?? undefined,
    tsubasaCarryPort: row.tsubasaCarryPort ?? undefined,
    tsubasaCarryPortEnd: row.tsubasaCarryPortEnd ?? undefined,
    settings: { network: row.network, allowedNetwork: row.network, udp: row.udpSupported },
    streamSettings: { network: row.network, security: row.security },
  });
}

export function useInboundSummary(enabled: boolean, onReset?: () => void) {
  const query = useQuery({
    queryKey: keys.inbounds.summary(),
    enabled,
    queryFn: async ({ signal }) => {
      const msg = await HttpUtil.get('/panel/api/inbounds/summary', undefined, {
        silent: true,
        timeout: 30_000,
        signal,
      });
      if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch inbound summary');
      return inboundSummarySchema.parse(msg.obj);
    },
    staleTime: 10_000,
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  useSummaryLive(enabled, query.data, query.dataUpdatedAt, onReset);
  return query;
}
