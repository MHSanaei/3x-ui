import { useMutation, useQueryClient } from '@tanstack/react-query';

import { HttpUtil, Msg } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';
import { keys } from '@/api/queryKeys';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { ProbeResultSchema, type ProbeResult } from '@/schemas/node';

export type { ProbeResult };

export interface NodeUpdateResult {
  id: number;
  name?: string;
  ok: boolean;
  error?: string;
}

export type NodeUpdateChannelChoice = 'preserve' | 'stable' | 'dev';

export interface RemoteInboundOption {
  tag: string;
  remark?: string;
  protocol?: string;
  port?: number;
}

export function useNodeMutations() {
  const queryClient = useQueryClient();
  const invalidate = () => {
    queryClient.invalidateQueries({ queryKey: keys.nodes.root() });
    queryClient.invalidateQueries({ queryKey: keys.inbounds.options() });
  };

  const createMut = useMutation({
    mutationFn: (payload: Partial<NodeRecord>) => HttpUtil.post('/panel/api/nodes/add', payload),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const updateMut = useMutation({
    mutationFn: ({ id, payload }: { id: number; payload: Partial<NodeRecord> }) =>
      // A url-encoded body leaves empty lists out, and no selection is not the same as an unknown one.
      HttpUtil.post(`/panel/api/nodes/update/${id}`, payload, {
        headers: { 'Content-Type': 'application/json' },
      }),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const removeMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/nodes/del/${id}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const setEnableMut = useMutation({
    mutationFn: ({ id, enable }: { id: number; enable: boolean }) =>
      HttpUtil.post(`/panel/api/nodes/setEnable/${id}`, { enable }),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const probeMut = useMutation({
    mutationFn: async (id: number): Promise<Msg<ProbeResult>> => {
      const raw = await HttpUtil.post(`/panel/api/nodes/probe/${id}`);
      return parseMsg(raw, ProbeResultSchema, 'nodes/probe');
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const updatePanelsMut = useMutation({
    mutationFn: ({ ids, channel }: { ids: number[]; channel: NodeUpdateChannelChoice }) =>
      HttpUtil.post<NodeUpdateResult[]>(
        '/panel/api/nodes/updatePanel',
        { ids, channel },
        {
          headers: { 'Content-Type': 'application/json' },
        },
      ),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const restartMut = useMutation({
    mutationFn: ({ id, target }: { id: number; target: 'xray' | 'panel' }) =>
      HttpUtil.post(
        `/panel/api/nodes/${target === 'xray' ? 'restartXray' : 'restartPanel'}/${id}`,
        undefined,
        {
          silent: true,
          timeout: 12000,
        },
      ),
    retry: false,
    onSuccess: (msg) => {
      if (msg?.success) queryClient.invalidateQueries({ queryKey: keys.nodes.root() });
    },
  });

  return {
    create: (payload: Partial<NodeRecord>) => createMut.mutateAsync(payload),
    update: (id: number, payload: Partial<NodeRecord>) => updateMut.mutateAsync({ id, payload }),
    remove: (id: number) => removeMut.mutateAsync(id),
    setEnable: (id: number, enable: boolean) => setEnableMut.mutateAsync({ id, enable }),
    probe: (id: number) => probeMut.mutateAsync(id),
    restart: (id: number, target: 'xray' | 'panel') => restartMut.mutateAsync({ id, target }),
    updatePanels: (
      ids: number[],
      channel: NodeUpdateChannelChoice = 'preserve',
    ): Promise<Msg<NodeUpdateResult[]>> => updatePanelsMut.mutateAsync({ ids, channel }),
    testConnection: async (payload: Partial<NodeRecord>): Promise<Msg<ProbeResult>> => {
      const raw = await HttpUtil.post('/panel/api/nodes/test', payload);
      return parseMsg(raw, ProbeResultSchema, 'nodes/test');
    },
    fetchFingerprint: (payload: Partial<NodeRecord>): Promise<Msg<string>> =>
      HttpUtil.post<string>('/panel/api/nodes/certFingerprint', payload),
    fetchInbounds: (payload: Partial<NodeRecord>): Promise<Msg<RemoteInboundOption[]>> =>
      HttpUtil.post<RemoteInboundOption[]>('/panel/api/nodes/inbounds', payload),
  };
}
