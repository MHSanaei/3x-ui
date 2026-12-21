import { useMutation, useQueryClient } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { keys } from '@/api/queryKeys';

const JSON_HEADERS = { headers: { 'Content-Type': 'application/json' } };

export interface ExternalAppPayload {
  name: string;
  command: string;
  args: string;
  workDir: string;
  env: string;
  autoStart: boolean;
}

export function useExternalAppMutations() {
  const queryClient = useQueryClient();
  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: keys.externalApps.root() });
  };
  const startMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/externalApps/start/${id}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const stopMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/externalApps/stop/${id}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const restartMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/externalApps/restart/${id}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const addMut = useMutation({
    mutationFn: (payload: ExternalAppPayload) =>
      HttpUtil.post('/panel/api/externalApps/add', payload, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const updateMut = useMutation({
    mutationFn: ({ id, payload }: { id: number; payload: ExternalAppPayload }) =>
      HttpUtil.post(`/panel/api/externalApps/update/${id}`, payload, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  const removeMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/externalApps/del/${id}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });
  return {
    start: (id: number) => startMut.mutateAsync(id),
    stop: (id: number) => stopMut.mutateAsync(id),
    restart: (id: number) => restartMut.mutateAsync(id),
    add: (payload: ExternalAppPayload) => addMut.mutateAsync(payload),
    update: (id: number, payload: ExternalAppPayload) => updateMut.mutateAsync({ id, payload }),
    remove: (id: number) => removeMut.mutateAsync(id),
    saving:
      startMut.isPending ||
      stopMut.isPending ||
      restartMut.isPending ||
      addMut.isPending ||
      updateMut.isPending ||
      removeMut.isPending,
  };
}
