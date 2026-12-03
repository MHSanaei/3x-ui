import { act, renderHook, waitFor } from '@testing-library/react';
import { QueryClientProvider, useQuery } from '@tanstack/react-query';
import type { ReactNode } from 'react';
import { expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import { getSharedWebSocketClient } from '@/api/websocket';
import { useWebSocketBridge } from '@/api/websocketBridge';

import { makeTestQueryClient } from './test-utils';

it('refreshes inbounds and clients when a mutation invalidates both resources', async () => {
  const sockets: EventTarget[] = [];
  class FixtureSocket extends EventTarget {
    static readonly CONNECTING = 0;
    static readonly OPEN = 1;
    readyState = FixtureSocket.CONNECTING;
    constructor() {
      super();
      sockets.push(this);
    }
    close() {}
  }
  vi.stubGlobal('WebSocket', FixtureSocket);
  const queryClient = makeTestQueryClient();
  let rows = [{ id: 1, remark: 'Before update' }];
  const fetchInbounds = vi.fn(async () => rows);
  const fetchClients = vi.fn(async () => []);
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  const { result, unmount } = renderHook(
    () => {
      useWebSocketBridge();
      useQuery({ queryKey: keys.clients.all(), queryFn: fetchClients });
      return useQuery({ queryKey: keys.inbounds.slim(), queryFn: fetchInbounds });
    },
    { wrapper },
  );

  try {
    await waitFor(() => expect(result.current.data).toEqual(rows));
    const [connected] = sockets;
    if (!connected) throw new Error('WebSocket was not connected');
    rows = [{ id: 1, remark: 'After update' }];
    act(() => {
      for (const type of ['inbounds', 'inbounds', 'clients']) {
        connected.dispatchEvent(
          new MessageEvent('message', {
            data: JSON.stringify({ type: 'invalidate', payload: { type } }),
          }),
        );
      }
    });
    await waitFor(() => expect(result.current.data).toEqual(rows));
    expect(fetchInbounds).toHaveBeenCalledTimes(2);
    expect(fetchClients).toHaveBeenCalledTimes(2);
  } finally {
    unmount();
    getSharedWebSocketClient().disconnect();
    vi.unstubAllGlobals();
  }
});
