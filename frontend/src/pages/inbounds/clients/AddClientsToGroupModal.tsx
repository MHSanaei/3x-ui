import { lazy } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';

import { keys } from '@/api/queryKeys';
import { GroupSummaryListSchema } from '@/schemas/client';
import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';

const BulkAddToGroupModal = lazy(() => import('@/pages/clients/BulkAddToGroupModal'));

interface AddClientsToGroupModalProps {
  open: boolean;
  inboundId: number;
  count: number;
  onClose: () => void;
  onAdded?: () => void;
}

export default function AddClientsToGroupModal({
  open,
  inboundId,
  count,
  onClose,
  onAdded,
}: AddClientsToGroupModalProps) {
  const queryClient = useQueryClient();
  const groups = useQuery({
    queryKey: keys.clients.groups(),
    enabled: open,
    queryFn: async ({ signal }) => {
      const response = await HttpUtil.get('/panel/api/clients/groups', undefined, {
        signal,
        silent: true,
      });
      const result = parseMsg(response, GroupSummaryListSchema, 'clients/groups');
      if (!result.success) throw new Error(result.msg);
      return result.obj ?? [];
    },
  });
  return (
    <BulkAddToGroupModal
      open={open}
      count={count}
      groups={groups.data?.map((group) => group.name) ?? []}
      onOpenChange={(value) => {
        if (!value) onClose();
      }}
      onSubmit={async (group) => {
        const response = await HttpUtil.post<{ affected?: number }>(
          '/panel/api/clients/groups/bulkAdd',
          { inboundId, group },
          { headers: { 'Content-Type': 'application/json' } },
        );
        if (!response?.success) return null;
        void queryClient.invalidateQueries({ queryKey: keys.clients.root() });
        onAdded?.();
        return response.obj ?? { affected: 0 };
      }}
    />
  );
}
