import type { ReactNode } from 'react';
import { act, renderHook, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider, focusManager } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { useClientTunnelConfigs } from '@/hooks/useClientTunnelConfigs';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import { makeTestQueryClient } from '@/test/test-utils';
import { HttpUtil, Msg } from '@/utils';

afterEach(() => {
  vi.restoreAllMocks();
});

const inboundsById: Record<number, InboundOption> = {
  1: { id: 1, tag: 'wg', protocol: 'wireguard', port: 51820 } as InboundOption,
  2: { id: 2, tag: 'awg', protocol: 'amneziawg', port: 51821 } as InboundOption,
  3: { id: 3, tag: 'vless', protocol: 'vless', port: 443 } as InboundOption,
};

const served = [
  { inboundId: 1, deviceId: 'primary', deviceName: '', enabled: true, endpoint: '', text: 'wg' },
  {
    inboundId: 1,
    deviceId: 'phone',
    deviceName: 'Phone',
    enabled: false,
    endpoint: 'edge.example.test:443',
    text: 'wg phone',
  },
  { inboundId: 2, deviceId: 'primary', deviceName: '', enabled: true, endpoint: '', text: 'awg' },
  // An inbound the page has not loaded yet has nothing to label the config with.
  { inboundId: 9, deviceId: 'primary', deviceName: '', enabled: true, endpoint: '', text: 'gone' },
];

function wrapper({ children }: { children: ReactNode }) {
  return <QueryClientProvider client={makeTestQueryClient()}>{children}</QueryClientProvider>;
}

// The panel's defaults: queries stay fresh for 30 s and refetch on window focus.
function panelWrapper() {
  const panelClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 30_000, refetchOnWindowFocus: true } },
  });
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={panelClient}>{children}</QueryClientProvider>
  );
}

function client(inboundIds: number[]): ClientRecord {
  return { email: 'alice@example.test', inboundIds } as ClientRecord;
}

describe('useClientTunnelConfigs', () => {
  it('shows the configs the panel renders, labelled by device and Host', async () => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', served));
    const { result } = renderHook(
      () => useClientTunnelConfigs(client([1, 2, 3]), inboundsById, true),
      { wrapper },
    );
    await waitFor(() => expect(result.current.isLoading).toBe(false));

    expect(get).toHaveBeenCalledWith('/panel/api/clients/tunnelConfigs/alice%40example.test');
    expect(
      result.current.wireguard.map(({ inbound, deviceId, enabled, endpoint, text }) => ({
        inbound: inbound.id,
        deviceId,
        enabled,
        endpoint,
        text,
      })),
    ).toEqual([
      { inbound: 1, deviceId: 'primary', enabled: true, endpoint: '', text: 'wg' },
      {
        inbound: 1,
        deviceId: 'phone',
        enabled: false,
        endpoint: 'Phone - edge.example.test:443',
        text: 'wg phone',
      },
    ]);
    expect(result.current.amneziawg.map(({ inbound, text }) => [inbound.id, text])).toEqual([
      [2, 'awg'],
    ]);
  });

  it('asks again each time the window opens', async () => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', served));
    const { result, rerender } = renderHook(
      ({ open }) => useClientTunnelConfigs(client([1]), inboundsById, open),
      { wrapper: panelWrapper(), initialProps: { open: true } },
    );
    await waitFor(() => expect(result.current.wireguard).toHaveLength(2));
    rerender({ open: false });
    rerender({ open: true });
    await waitFor(() => expect(get).toHaveBeenCalledTimes(2));
  });

  it('keeps the shown configs while the window stays open', async () => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', served));
    const { result } = renderHook(() => useClientTunnelConfigs(client([1]), inboundsById, true), {
      wrapper: panelWrapper(),
    });
    await waitFor(() => expect(result.current.wireguard).toHaveLength(2));
    try {
      await act(async () => {
        focusManager.setFocused(false);
        focusManager.setFocused(true);
      });
    } finally {
      focusManager.setFocused(undefined);
    }
    expect(get).toHaveBeenCalledTimes(1);
  });

  describe('after the window reopens', () => {
    const fresh = [
      {
        inboundId: 1,
        deviceId: 'primary',
        deviceName: '',
        enabled: true,
        endpoint: '',
        text: 'new',
      },
    ];

    function deferred() {
      let settle!: (msg: Msg) => void;
      const promise = new Promise<Msg>((resolve) => {
        settle = resolve;
      });
      return { promise, settle };
    }

    // Shows the window once with the old configs, then reopens it with the next GET pending.
    async function reopenWithPendingGet() {
      const next = deferred();
      const get = vi
        .spyOn(HttpUtil, 'get')
        .mockResolvedValueOnce(new Msg(true, '', served))
        .mockReturnValueOnce(next.promise);
      const hook = renderHook(
        ({ open }) => useClientTunnelConfigs(client([1]), inboundsById, open),
        { wrapper: panelWrapper(), initialProps: { open: true } },
      );
      await waitFor(() => expect(hook.result.current.wireguard).toHaveLength(2));
      hook.rerender({ open: false });
      hook.rerender({ open: true });
      return { ...hook, get, next };
    }

    it('offers none of the old configs until the fresh ones arrive', async () => {
      const { result, next } = await reopenWithPendingGet();
      expect(result.current.wireguard).toEqual([]);
      expect(result.current.isLoading).toBe(true);

      await act(async () => next.settle(new Msg(true, '', fresh)));
      await waitFor(() => expect(result.current.isLoading).toBe(false));
      expect(result.current.wireguard.map(({ text }) => text)).toEqual(['new']);
    });

    it('reports a failed refresh instead of the old configs, and recovers on retry', async () => {
      const { result, next, get } = await reopenWithPendingGet();
      await act(async () => next.settle(new Msg(false, 'Obtain Failed: database locked')));
      await waitFor(() =>
        expect(result.current.error?.message).toBe('Obtain Failed: database locked'),
      );
      expect(result.current.wireguard).toEqual([]);
      expect(result.current.isLoading).toBe(false);

      get.mockResolvedValueOnce(new Msg(true, '', fresh));
      await act(async () => result.current.retry());
      await waitFor(() =>
        expect(result.current.wireguard.map(({ text }) => text)).toEqual(['new']),
      );
      expect(result.current.error).toBeNull();
    });

    it('asks again when the window reopens while its first read is still pending', async () => {
      const first = deferred();
      const second = deferred();
      const get = vi
        .spyOn(HttpUtil, 'get')
        .mockReturnValueOnce(first.promise)
        .mockReturnValueOnce(second.promise);
      const { result, rerender } = renderHook(
        ({ open }) => useClientTunnelConfigs(client([1]), inboundsById, open),
        { wrapper: panelWrapper(), initialProps: { open: true } },
      );
      await waitFor(() => expect(get).toHaveBeenCalledTimes(1));
      rerender({ open: false });
      rerender({ open: true });
      await waitFor(() => expect(get).toHaveBeenCalledTimes(2));

      await act(async () => first.settle(new Msg(true, '', served)));
      expect(result.current.wireguard).toEqual([]);
      expect(result.current.isLoading).toBe(true);

      await act(async () => second.settle(new Msg(true, '', fresh)));
      await waitFor(() =>
        expect(result.current.wireguard.map(({ text }) => text)).toEqual(['new']),
      );
    });

    it('lets another open window keep the read it shares', async () => {
      const first = deferred();
      const get = vi.spyOn(HttpUtil, 'get').mockReturnValueOnce(first.promise);
      const { result, rerender } = renderHook(
        ({ open }) => ({
          info: useClientTunnelConfigs(client([1]), inboundsById, open),
          qr: useClientTunnelConfigs(client([1]), inboundsById, true),
        }),
        { wrapper: panelWrapper(), initialProps: { open: true } },
      );
      await waitFor(() => expect(get).toHaveBeenCalledTimes(1));
      rerender({ open: false });

      await act(async () => first.settle(new Msg(true, '', served)));
      await waitFor(() => expect(result.current.qr.wireguard).toHaveLength(2));
      expect(get).toHaveBeenCalledTimes(1);
    });

    it('tells an empty answer apart from a pending or failed one', async () => {
      const { result, next } = await reopenWithPendingGet();
      await act(async () => next.settle(new Msg(true, '', [])));
      await waitFor(() => expect(result.current.isLoading).toBe(false));
      expect(result.current.wireguard).toEqual([]);
      expect(result.current.error).toBeNull();
    });
  });

  it('asks nothing for a client without a tunnel inbound or a closed window', () => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', served));
    renderHook(() => useClientTunnelConfigs(client([3]), inboundsById, true), { wrapper });
    renderHook(() => useClientTunnelConfigs(client([1]), inboundsById, false), { wrapper });
    expect(get).not.toHaveBeenCalled();
  });
});
