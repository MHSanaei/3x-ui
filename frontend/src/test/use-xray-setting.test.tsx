import type { ReactNode } from 'react';
import { act, renderHook, waitFor } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { isUdpOutbound, useXraySetting } from '@/hooks/useXraySetting';
import { makeTestQueryClient } from '@/test/test-utils';
import { HttpUtil, Msg } from '@/utils';

function xrayPayload(overrides: Record<string, unknown> = {}) {
  return {
    xraySetting: {},
    inboundTags: [],
    clientReverseTags: [],
    outboundTestUrl: 'https://test.example',
    subscriptionOutbounds: [],
    subscriptionOutboundTags: [],
    ...overrides,
  };
}

afterEach(() => {
  vi.restoreAllMocks();
});

beforeEach(() => {
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
});

describe('useXraySetting', () => {
  it('refreshes server-derived outbounds while the editor is dirty', async () => {
    let payload = xrayPayload({ subscriptionOutbounds: [{ tag: 'before' }] });
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/') return new Msg(true, '', JSON.stringify(payload));
      return new Msg(true, '');
    });
    const queryClient = makeTestQueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(() => useXraySetting(), { wrapper });

    await waitFor(() => expect(result.current.fetched).toBe(true));
    act(() => result.current.setXraySetting('{"outbounds":[]}'));
    payload = xrayPayload({ subscriptionOutbounds: [{ tag: 'after' }] });
    await act(async () => result.current.fetchAll());

    await waitFor(() => expect(result.current.subscriptionOutbounds).toEqual([{ tag: 'after' }]));
    expect(result.current.xraySetting).toBe('{"outbounds":[]}');
  });

  // xray-core 26.10.10 runs a Lua dns.script that addresses servers by id; stripped
  // on load, the next template save would silently delete both.
  it('keeps the dns script and server ids through the load', async () => {
    const payload = xrayPayload({
      xraySetting: {
        dns: { script: 'dns.lua', servers: [{ address: '1.1.1.1', port: 53, id: 'cf' }] },
      },
    });
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/') return new Msg(true, '', JSON.stringify(payload));
      return new Msg(true, '');
    });
    const queryClient = makeTestQueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(() => useXraySetting(), { wrapper });

    await waitFor(() => expect(result.current.fetched).toBe(true));
    const loaded = JSON.parse(result.current.xraySetting) as {
      dns: { script?: string; servers: Array<Record<string, unknown>> };
    };
    expect(loaded.dns.script).toBe('dns.lua');
    expect(loaded.dns.servers[0].id).toBe('cf');
  });

  it('keeps the outbound test URL input empty when it is cleared', async () => {
    const payload = xrayPayload({ outboundTestUrl: 'https://www.google.com/generate_204' });
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/') return new Msg(true, '', JSON.stringify(payload));
      return new Msg(true, '');
    });
    const queryClient = makeTestQueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(() => useXraySetting(), { wrapper });

    await waitFor(() => expect(result.current.fetched).toBe(true));
    act(() => result.current.setOutboundTestUrl(''));

    expect(result.current.outboundTestUrl).toBe('');
    expect(result.current.saveDisabled).toBe(true);
  });

  // The core lowercases a protocol id and a transport name before resolving
  // either, so a differently spelled UDP outbound must still skip the TCP dial.
  it.each<[string, Record<string, unknown>, string]>([
    ['probes a canonical UDP outbound over HTTP', { protocol: 'wireguard', tag: 'wg' }, 'http'],
    [
      'probes a "WireGuard"-spelled outbound over HTTP',
      { protocol: 'WireGuard', tag: 'wg' },
      'http',
    ],
    ['probes a "HyStErIa"-spelled outbound over HTTP', { protocol: 'HyStErIa', tag: 'hy' }, 'http'],
    [
      'probes a "KCP" transport over HTTP',
      { protocol: 'vless', tag: 'kcp', streamSettings: { network: 'KCP' } },
      'http',
    ],
    [
      'probes an "mkcp" transport over HTTP',
      { protocol: 'vless', tag: 'mkcp', streamSettings: { network: 'mkcp' } },
      'http',
    ],
    ['probes a plain vless outbound over TCP', { protocol: 'vless', tag: 'plain' }, 'tcp'],
  ])('%s', async (_name, outbound, want) => {
    const bodies: Array<Record<string, unknown>> = [];
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url, data) => {
      if (url === '/panel/api/xray/') {
        return new Msg(true, '', JSON.stringify(xrayPayload()));
      }
      bodies.push(data as Record<string, unknown>);
      return new Msg(true, '', [{ success: true, mode: 'http' }]);
    });
    const queryClient = makeTestQueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(() => useXraySetting(), { wrapper });

    await waitFor(() => expect(result.current.fetched).toBe(true));
    await act(async () => {
      await result.current.testOutbound(outbound, 'tcp');
    });

    expect(bodies).toHaveLength(1);
    expect(bodies[0].mode).toBe(want);
  });

  it('observes OpenVPN status from empty initial map through apply, failure, recovery, disable, and delete', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const enabledOutbound = {
        tag: 'vpn',
        protocol: 'openvpn',
        settings: { profile: 'client\ndev tun\n', username: '', password: '', disabled: false },
      };
      let configPayload = xrayPayload({
        openvpnEnabled: true,
        openvpnStatuses: {},
        xraySetting: { outbounds: [enabledOutbound] },
      });
      let liveStatus: Record<string, { state: string; error?: string }> = {};
      const statusCalls: string[] = [];

      vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
        if (url === '/panel/api/xray/') {
          return new Msg(true, '', JSON.stringify(configPayload));
        }
        return new Msg(true, '');
      });
      vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
        if (url === '/panel/api/xray/openvpnStatus') {
          statusCalls.push(url);
          return new Msg(true, '', liveStatus);
        }
        return new Msg(true, '', []);
      });

      const queryClient = makeTestQueryClient();
      const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      );
      const { result } = renderHook(() => useXraySetting(), { wrapper });

      // Configured but not yet applied: polling starts despite empty initial status map.
      await waitFor(() => expect(statusCalls.length).toBeGreaterThanOrEqual(1));
      expect(result.current.openvpnStatuses).toEqual({});

      // Subsequent runtime application.
      liveStatus = { vpn: { state: 'connected' } };
      await act(async () => {
        await vi.advanceTimersByTimeAsync(5000);
      });
      await waitFor(() =>
        expect(result.current.openvpnStatuses).toEqual({ vpn: { state: 'connected' } }),
      );

      // Runtime failure followed by recovery.
      liveStatus = { vpn: { state: 'error', error: 'network failure' } };
      await act(async () => {
        await vi.advanceTimersByTimeAsync(5000);
      });
      await waitFor(() =>
        expect(result.current.openvpnStatuses).toEqual({
          vpn: { state: 'error', error: 'network failure' },
        }),
      );

      liveStatus = { vpn: { state: 'connected' } };
      await act(async () => {
        await vi.advanceTimersByTimeAsync(5000);
      });
      await waitFor(() =>
        expect(result.current.openvpnStatuses).toEqual({ vpn: { state: 'connected' } }),
      );

      // Disablement with delayed teardown stops polling once live status drains.
      configPayload = xrayPayload({
        openvpnEnabled: true,
        openvpnStatuses: { vpn: { state: 'connected' } },
        xraySetting: {
          outbounds: [
            { ...enabledOutbound, settings: { ...enabledOutbound.settings, disabled: true } },
          ],
        },
      });
      liveStatus = {};
      await act(async () => {
        await result.current.fetchAll();
      });
      await waitFor(() => expect(result.current.openvpnStatuses).toEqual({}));
      const countAfterDisable = statusCalls.length;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(10000);
      });
      expect(statusCalls.length).toBe(countAfterDisable);

      // Re-enabling then deleting stops polling cleanly.
      configPayload = xrayPayload({
        openvpnEnabled: true,
        openvpnStatuses: {},
        xraySetting: { outbounds: [{ tag: 'direct', protocol: 'freedom', settings: {} }] },
      });
      await act(async () => {
        await result.current.fetchAll();
      });
      await waitFor(() => expect(result.current.openvpnStatuses).toEqual({}));
      const countAfterDelete = statusCalls.length;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(10000);
      });
      expect(statusCalls.length).toBe(countAfterDelete);
    } finally {
      vi.useRealTimers();
    }
  });

  it('does not poll OpenVPN status when the feature flag is off', async () => {
    const statusCalls: string[] = [];
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/') {
        return new Msg(
          true,
          '',
          JSON.stringify(
            xrayPayload({
              openvpnEnabled: false,
              openvpnStatuses: {},
              xraySetting: {
                outbounds: [
                  { tag: 'vpn', protocol: 'openvpn', settings: { profile: 'client\ndev tun\n' } },
                ],
              },
            }),
          ),
        );
      }
      return new Msg(true, '');
    });
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/openvpnStatus') {
        statusCalls.push(url);
        return new Msg(true, '', {});
      }
      return new Msg(true, '', []);
    });

    const queryClient = makeTestQueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(() => useXraySetting(), { wrapper });

    await waitFor(() => expect(result.current.fetched).toBe(true));
    expect(statusCalls).toHaveLength(0);
  });

  // The core takes one pool as an object and any letter case for the key; the DNS tab showed
  // neither, and adding a pool there replaced or duplicated the stored one.
  it('hands the tabs one shape for FakeDNS, loaded or typed in the raw editor', async () => {
    const pool = { ipPool: '10.9.0.0/16', poolSize: 100 };
    const payload = xrayPayload({ xraySetting: { fakeDns: pool } });
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/') return new Msg(true, '', JSON.stringify(payload));
      return new Msg(true, '');
    });
    const queryClient = makeTestQueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(() => useXraySetting(), { wrapper });

    await waitFor(() => expect(result.current.fetched).toBe(true));
    expect(result.current.templateSettings).toEqual({ fakedns: [pool] });

    const typed = JSON.stringify({ FakeDNS: { ...pool, poolSize: 200 } });
    act(() => result.current.setXraySetting(typed));
    expect(result.current.templateSettings).toEqual({ fakedns: [{ ...pool, poolSize: 200 }] });
    expect(result.current.xraySetting).toBe(typed);
  });
});

// The server probes such an outbound through its one temporary core whatever mode was asked for, so
// Test all must queue it there, or it collides with the batch already running.
it.each([
  ['h3', { alpn: ['h3'] }, true],
  ['the default ALPN', undefined, true],
  ['h2 and h3', { alpn: ['h2', 'h3'] }, true],
  ['h2 alone', { alpn: ['h2'] }, false],
])('takes a MASQUE outbound on %s for UDP', (_name, tlsSettings, udp) => {
  const streamSettings = { network: 'masque', security: 'tls', tlsSettings };
  expect(isUdpOutbound({ protocol: 'MASQUE', streamSettings })).toBe(udp);
});
