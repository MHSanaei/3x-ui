import { useMutation, useQueryClient } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { keys } from '@/api/queryKeys';

const JSON_HEADERS = { headers: { 'Content-Type': 'application/json' } };

export interface VirtualTunnelPayload {
  name: string;
  protocol: string;
  config: string;
  autoStart: boolean;
}

export function useVirtualTunnelMutations() {
  const queryClient = useQueryClient();
  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: keys.virtualTunnels.root() });
  };
  const startMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/virtualTunnels/start/${id}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const stopMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/virtualTunnels/stop/${id}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const restartMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/virtualTunnels/restart/${id}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const addMut = useMutation({
    mutationFn: (payload: VirtualTunnelPayload) =>
      HttpUtil.post('/panel/api/virtualTunnels/add', payload, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const updateMut = useMutation({
    mutationFn: ({ id, payload }: { id: number; payload: VirtualTunnelPayload }) =>
      HttpUtil.post(`/panel/api/virtualTunnels/update/${id}`, payload, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const removeMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/virtualTunnels/del/${id}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  return {
    start: (id: number) => startMut.mutateAsync(id),
    stop: (id: number) => stopMut.mutateAsync(id),
    restart: (id: number) => restartMut.mutateAsync(id),
    add: (payload: VirtualTunnelPayload) => addMut.mutateAsync(payload),
    update: (id: number, payload: VirtualTunnelPayload) => updateMut.mutateAsync({ id, payload }),
    remove: (id: number) => removeMut.mutateAsync(id),
  };
}
