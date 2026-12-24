import type { ReactNode } from 'react';
import { renderHook, waitFor } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { useOutboundTagGroups, useOutboundTags } from '@/api/queries/useOutboundTags';
import { makeTestQueryClient } from '@/test/test-utils';
import { HttpUtil, Msg } from '@/utils';

afterEach(() => {
  vi.restoreAllMocks();
});

// The core lowercases a protocol id before it resolves the handler, so a
// template that spells the block outbound "Blackhole" still drops traffic.
function mockConfig(xraySetting: object = {}, more: object = {}) {
  const payload = {
    xraySetting: {
      outbounds: [
        { tag: 'direct', protocol: 'freedom' },
        { tag: 'blocked', protocol: 'Blackhole' },
        { tag: 'warp', protocol: 'wireguard' },
      ],
      ...xraySetting,
    },
    ...more,
  };
  vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', JSON.stringify(payload)));
}

function wrapperFor() {
  const queryClient = makeTestQueryClient();
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
}

describe('outbound tag pickers', () => {
  it('excludes a block outbound whose id is spelled differently', async () => {
    mockConfig();

    const { result } = renderHook(() => useOutboundTags({ excludeBlackhole: true }), {
      wrapper: wrapperFor(),
    });

    await waitFor(() => expect(result.current.data).toBeDefined());
    expect(result.current.data).toEqual(['direct', 'warp']);
  });

  it('keeps the same tag in the grouped picker out of its outbound list', async () => {
    mockConfig();

    const { result } = renderHook(() => useOutboundTagGroups({ excludeBlackhole: true }), {
      wrapper: wrapperFor(),
    });

    await waitFor(() => expect(result.current.data).toBeDefined());
    expect(result.current.data?.outbounds).toEqual(['direct', 'warp']);
  });

  it('offers every tag when the caller does not exclude blocks', async () => {
    mockConfig();

    const { result } = renderHook(() => useOutboundTags(), { wrapper: wrapperFor() });

    await waitFor(() => expect(result.current.data).toBeDefined());
    expect(result.current.data).toEqual(['direct', 'blocked', 'warp']);
  });

  it('offers neither a disabled outbound nor a balancer it empties', async () => {
    mockConfig({
      outbounds: [
        { tag: 'direct', protocol: 'freedom' },
        { tag: 'warp', protocol: 'wireguard', enabled: false },
      ],
      routing: {
        balancers: [
          { tag: 'empty', selector: ['warp'] },
          { tag: 'live', selector: ['warp', 'direct'] },
        ],
      },
    });
    const wrapper = wrapperFor();
    const flat = renderHook(() => useOutboundTags(), { wrapper });
    const grouped = renderHook(() => useOutboundTagGroups(), { wrapper });

    await waitFor(() => expect(flat.result.current.data).toEqual(['direct', 'live']));
    await waitFor(() =>
      expect(grouped.result.current.data).toEqual({ outbounds: ['direct'], balancers: ['live'] }),
    );
  });

  it('lets a balancer decide for a tag it shares with an outbound', async () => {
    mockConfig({
      outbounds: [
        { tag: 'exit', protocol: 'freedom' },
        { tag: 'lost', protocol: 'freedom' },
        { tag: 'live', protocol: 'freedom', enabled: false },
        { tag: 'off', protocol: 'freedom', enabled: false },
      ],
      routing: {
        balancers: [
          { tag: 'live', selector: ['exit'] },
          { tag: 'lost', selector: ['off'] },
        ],
      },
    });
    const wrapper = wrapperFor();
    const flat = renderHook(() => useOutboundTags(), { wrapper });
    const grouped = renderHook(() => useOutboundTagGroups(), { wrapper });

    await waitFor(() => expect(flat.result.current.data).toEqual(['exit', 'live']));
    await waitFor(() =>
      expect(grouped.result.current.data).toEqual({ outbounds: ['exit'], balancers: ['live'] }),
    );
  });

  it('offers no subscription outbound that dials through a disabled one', async () => {
    mockConfig(
      {
        outbounds: [
          { tag: 'direct', protocol: 'freedom' },
          { tag: 'warp', protocol: 'wireguard', enabled: false },
        ],
      },
      {
        subscriptionOutbounds: [
          { tag: 'sub-1', streamSettings: { sockopt: { dialerProxy: 'warp' } } },
          { tag: 'sub-2' },
        ],
        subscriptionOutboundTags: ['sub-1', 'sub-2'],
      },
    );
    const wrapper = wrapperFor();
    const flat = renderHook(() => useOutboundTags(), { wrapper });
    const grouped = renderHook(() => useOutboundTagGroups(), { wrapper });

    await waitFor(() => expect(flat.result.current.data).toEqual(['direct', 'sub-2']));
    await waitFor(() =>
      expect(grouped.result.current.data?.outbounds).toEqual(['direct', 'sub-2']),
    );
  });
});
