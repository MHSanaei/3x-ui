import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';

import { keys } from '@/api/queryKeys';
import { OutboundTrafficCheckSchema, type OutboundTrafficRequest } from '@/generated/zod';
import { HttpUtil } from '@/utils';

export type { OutboundTrafficCheck } from '@/generated/zod';

const path = '/panel/api/xray/trafficChecks';

export function useOutboundTrafficChecks() {
  return useQuery({
    queryKey: keys.xray.trafficChecks(),
    queryFn: async () => {
      const msg = await HttpUtil.get(path, undefined, { silent: true });
      if (!msg.success) throw new Error(msg.msg || 'Request failed');
      return OutboundTrafficCheckSchema.array().parse(msg.obj ?? []);
    },
    refetchInterval: 15000,
  });
}

export function useSaveOutboundTrafficCheck() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: async (payload: OutboundTrafficRequest) => {
      const msg = await HttpUtil.post(path, payload, {
        headers: { 'Content-Type': 'application/json' },
      });
      if (!msg.success) throw new Error(msg.msg || 'Request failed');
    },
    onSuccess: () => client.invalidateQueries({ queryKey: keys.xray.trafficChecks() }),
  });
}
