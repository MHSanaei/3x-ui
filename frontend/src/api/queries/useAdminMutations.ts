import { useMutation, useQueryClient } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { keys } from '@/api/queryKeys';

const JSON_HEADERS = { headers: { 'Content-Type': 'application/json' } };

export interface AdminPayload {
  username: string;
  password?: string;
  role: 'full_access' | 'sudo' | 'reseller' | 'standard';
  permissions: string[];
}

export function useAdminMutations() {
  const queryClient = useQueryClient();
  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: keys.admins.root() });
  };

  const addMut = useMutation({
    mutationFn: (payload: AdminPayload) =>
      HttpUtil.post('/panel/api/admins/add', payload, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const updateMut = useMutation({
    mutationFn: ({ id, payload }: { id: number; payload: AdminPayload }) =>
      HttpUtil.post(`/panel/api/admins/update/${id}`, payload, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const removeMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/admins/del/${id}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  return {
    add: (payload: AdminPayload) => addMut.mutateAsync(payload),
    update: (id: number, payload: AdminPayload) => updateMut.mutateAsync({ id, payload }),
    remove: (id: number) => removeMut.mutateAsync(id),
    saving: addMut.isPending || updateMut.isPending || removeMut.isPending,
  };
}
