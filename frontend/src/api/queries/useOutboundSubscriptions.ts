import { useQuery } from '@tanstack/react-query';

import { keys } from '@/api/queryKeys';
import {
  OutboundSubscriptionListSchema,
  type OutboundSubscription,
} from '@/schemas/outboundSubscription';
import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';

async function fetchOutboundSubscriptions(): Promise<OutboundSubscription[]> {
  const msg = await HttpUtil.get('/panel/api/xray/outbound-subs', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch outbound subscriptions');
  const validated = parseMsg(msg, OutboundSubscriptionListSchema, 'xray/outbound-subs');
  return Array.isArray(validated.obj) ? validated.obj : [];
}

export function useOutboundSubscriptions() {
  return useQuery({
    queryKey: keys.xray.outboundSubs(),
    queryFn: fetchOutboundSubscriptions,
    // The background job refetches subscriptions on its own schedule.
    refetchOnMount: 'always',
  });
}
