import type { ReactNode } from 'react';
import { act, renderHook, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider, focusManager } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import { useClientTunnelConfigs } from '@/hooks/useClientTunnelConfigs';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import { makeTestQueryClient, settleQueries } from '@/test/test-utils';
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
function makePanelClient() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 30_000, refetchOnWindowFocus: true } },
  });
}

function panelWrapper(panelClient = makePanelClient()) {
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={panelClient}>{children}</QueryClientProvider>
  );
}

function client(inboundIds: number[], email = 'alice@example.test'): ClientRecord {
  return { email, inboundIds } as ClientRecord;
}

const fresh = [
  { inboundId: 1, deviceId: 'primary', deviceName: '', enabled: true, endpoint: '', text: 'new' },
];

function deferred() {
  let settle!: (msg: Msg) => void;
  const promise = new Promise<Msg>((resolve) => {
    settle = resolve;
  });
  return { promise, settle };
}

describe('useClientTunnelConfigs', () => {
  it('shows the configs the panel renders, labelled by device and Host', async () => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', served));
    const { result } = renderHook(
      () => useClientTunnelConfigs(client([1, 2, 3]), inboundsById, true),
      { wrapper },
    );
    await waitFor(() => expect(result.current.isLoading).toBe(false));

    // Silent: the window shows a failure itself.
    expect(get).toHaveBeenCalledWith(
      '/panel/api/clients/tunnelConfigs/alice%40example.test',
      undefined,
      { silent: true },
    );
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

  // A browser drops "." and ".." from a URL path, so these legacy names go in the query.
  it.each(['.', '..'])('asks for a legacy %j client through the query alias', async (email) => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', served));
    renderHook(() => useClientTunnelConfigs(client([1], email), inboundsById, true), { wrapper });
    await waitFor(() =>
      expect(get).toHaveBeenCalledWith(
        `/panel/api/clients/tunnelConfigs?email=${email}`,
        undefined,
        { silent: true },
      ),
    );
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

  // Every client edit on the panel invalidates the clients root, this client's or another's.
  describe('after a client edit in an open window', () => {
    async function editWithPendingGet(answer = served) {
      const next = deferred();
      vi.spyOn(HttpUtil, 'get')
        .mockResolvedValueOnce(new Msg(true, '', answer))
        .mockReturnValueOnce(next.promise);
      const panel = makePanelClient();
      const { result } = renderHook(() => useClientTunnelConfigs(client([1]), inboundsById, true), {
        wrapper: panelWrapper(panel),
      });
      await waitFor(() => expect(result.current.isLoading).toBe(false));
      const shown = result.current.wireguard;
      act(() => void panel.invalidateQueries({ queryKey: keys.clients.root() }));
      await waitFor(() => expect(result.current.isRefetching).toBe(true));
      return { result, next, shown };
    }

    it.each([
      ['the configs', served, 2],
      ['an empty answer', [], 0],
    ])('keeps %s in view while it reads them again', async (_, answer, count) => {
      const { result, next, shown } = await editWithPendingGet(answer);
      expect(shown).toHaveLength(count);
      expect(result.current.wireguard).toBe(shown);
      expect(result.current.isLoading).toBe(false);

      await act(async () => next.settle(new Msg(true, '', structuredClone(answer))));
      await waitFor(() => expect(result.current.isRefetching).toBe(false));
      expect(result.current.wireguard).toBe(shown);
    });

    it('replaces the ones the edit changed', async () => {
      const { result, next } = await editWithPendingGet();
      await act(async () => next.settle(new Msg(true, '', fresh)));
      await waitFor(() =>
        expect(result.current.wireguard.map(({ text }) => text)).toEqual(['new']),
      );
    });

    it('takes them away when they cannot be read again', async () => {
      const { result, next } = await editWithPendingGet();
      await act(async () => next.settle(new Msg(false, 'Obtain Failed: database locked')));
      await waitFor(() =>
        expect(result.current.error?.message).toBe('Obtain Failed: database locked'),
      );
      expect(result.current.wireguard).toEqual([]);
    });

    it('restarts a first read that has not answered yet', async () => {
      const first = deferred();
      const get = vi
        .spyOn(HttpUtil, 'get')
        .mockReturnValueOnce(first.promise)
        .mockResolvedValueOnce(new Msg(true, '', fresh));
      const panel = makePanelClient();
      const { result } = renderHook(() => useClientTunnelConfigs(client([1]), inboundsById, true), {
        wrapper: panelWrapper(panel),
      });
      await waitFor(() => expect(get).toHaveBeenCalledTimes(1));
      act(() => void panel.invalidateQueries({ queryKey: keys.clients.root() }));
      const texts = () => result.current.wireguard.map(({ text }) => text);
      await waitFor(() => expect(texts()).toEqual(['new']));

      first.settle(new Msg(true, '', served));
      await settleQueries();
      expect(texts()).toEqual(['new']);
    });
  });

  // They carry private keys.
  it.each(['the window closes', 'the page is left with the window open'])(
    'drops the configs from the cache when %s',
    async (how) => {
      vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', served));
      const panel = makePanelClient();
      const { result, rerender, unmount } = renderHook(
        ({ open }) => useClientTunnelConfigs(client([1]), inboundsById, open),
        { wrapper: panelWrapper(panel), initialProps: { open: true } },
      );
      await waitFor(() => expect(result.current.wireguard).toHaveLength(2));
      if (how === 'the window closes') rerender({ open: false });
      else unmount();
      const cached = () => panel.getQueriesData({ queryKey: keys.clients.root() });
      await waitFor(() => expect(cached().flatMap(([, configs]) => configs ?? [])).toEqual([]));
    },
  );

  describe('after the window reopens', () => {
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

    it.each([
      ['reopens', { open: false, email: 'alice@example.test' }],
      ['returns from another client', { open: true, email: 'bob@example.test' }],
    ])('asks again when the window %s while its first read is still pending', async (_, away) => {
      const first = deferred();
      const second = deferred();
      const reads = [first.promise, second.promise];
      const get = vi
        .spyOn(HttpUtil, 'get')
        .mockImplementation((url) =>
          url.includes('bob') ? new Promise(() => {}) : reads.shift()!,
        );
      const here = { open: true, email: 'alice@example.test' };
      const { result, rerender } = renderHook(
        ({ open, email }) => useClientTunnelConfigs(client([1], email), inboundsById, open),
        { wrapper: panelWrapper(), initialProps: here },
      );
      await waitFor(() => expect(get).toHaveBeenCalledTimes(1));
      rerender(away);
      rerender(here);
      await waitFor(() => expect(reads).toHaveLength(0));

      first.settle(new Msg(true, '', served));
      await settleQueries();
      expect(result.current.wireguard).toEqual([]);
      expect(result.current.isLoading).toBe(true);

      await act(async () => second.settle(new Msg(true, '', fresh)));
      await waitFor(() =>
        expect(result.current.wireguard.map(({ text }) => text)).toEqual(['new']),
      );
    });

    it('asks again after its page was left while the first read was still pending', async () => {
      const first = deferred();
      const get = vi
        .spyOn(HttpUtil, 'get')
        .mockReturnValueOnce(first.promise)
        .mockResolvedValueOnce(new Msg(true, '', fresh));
      const page = { wrapper: panelWrapper() };
      const openWindow = () =>
        renderHook(() => useClientTunnelConfigs(client([1]), inboundsById, true), page);
      const { unmount } = openWindow();
      await waitFor(() => expect(get).toHaveBeenCalledTimes(1));
      unmount();
      const { result } = openWindow();
      const texts = () => result.current.wireguard.map(({ text }) => text);
      await waitFor(() => expect(texts()).toEqual(['new']));

      first.settle(new Msg(true, '', served));
      await settleQueries();
      expect(texts()).toEqual(['new']);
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
