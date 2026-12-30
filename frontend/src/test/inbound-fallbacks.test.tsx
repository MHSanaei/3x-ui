import { describe, expect, it } from 'vitest';
import { act, renderHook } from '@testing-library/react';

import { useInboundFallbacks } from '@/pages/inbounds/form/useInboundFallbacks';
import { summaryToInbound, type InboundSummaryRow } from '@/pages/inbounds/summaryQuery';
import { DBInbound } from '@/models/dbinbound';
import type { NodeRecord } from '@/schemas/node';

function derivedFrom(streamSettings: Record<string, unknown>) {
  const child = new DBInbound({ id: 5, port: 8443, protocol: 'vless', streamSettings });
  const { result } = renderHook(() => useInboundFallbacks(null, [child]));
  act(() => result.current.addFallback());
  act(() => result.current.updateFallback(result.current.fallbacks[0]!.rowKey, { childId: 5 }));
  const { alpn, path } = result.current.fallbacks[0]!;
  return { alpn, path };
}

// The core compares alpn with the one negotiated protocol and never looks up a path in HTTP/2.
describe('fallback defaults taken from the child inbound', () => {
  it('routes a gRPC child by h2, its service name is not a path', () => {
    expect(derivedFrom({ network: 'grpc', grpcSettings: { serviceName: 'GunService' } })).toEqual({
      alpn: 'h2',
      path: '',
    });
  });

  it('takes a single ALPN from the child and leaves a list open', () => {
    const ws = { network: 'ws', security: 'tls', wsSettings: { path: '/ws' } };
    expect(derivedFrom({ ...ws, tlsSettings: { alpn: ['http/1.1'] } })).toEqual({
      alpn: 'http/1.1',
      path: '/ws',
    });
    expect(derivedFrom({ ...ws, tlsSettings: { alpn: ['h2', 'http/1.1'] } })).toEqual({
      alpn: '',
      path: '/ws',
    });
  });
});

it.each(['ws', 'httpupgrade', 'xhttp'])(
  'uses the summary fallback matches for a %s child in the picker and Add all',
  (network) => {
    const defaults = { name: 'child.example.test', alpn: 'http/1.1', path: '/child' };
    const child = summaryToInbound({
      id: 5,
      protocol: 'vless',
      network,
      fallbackDefaults: defaults,
    } as InboundSummaryRow);
    const { result } = renderHook(() => useInboundFallbacks(null, [child]));
    act(() => result.current.addFallback());
    act(() => result.current.updateFallback(result.current.fallbacks[0]!.rowKey, { childId: 5 }));
    expect(result.current.fallbacks).toMatchObject([{ childId: 5, ...defaults }]);
    act(() => result.current.removeFallback(0));
    act(() => result.current.addAllFallbacks());
    expect(result.current.fallbacks).toMatchObject([{ childId: 5, ...defaults }]);
  },
);

// Without a destination of its own a rule leads to a port on the server of the inbound that is edited.
describe('fallback targets by server', () => {
  const nodes = [{ id: 3, name: 'n', guid: 'g3', enable: true }] as NodeRecord[];
  const inbound = (id: number, nodeId: number | null, originNodeGuid = '') =>
    new DBInbound({ id, port: 1000 + id, protocol: 'vless', nodeId, originNodeGuid });
  const all = [
    inbound(1, null),
    inbound(2, null),
    inbound(3, 3, 'g3'),
    inbound(4, 3),
    inbound(5, 3, 'g9'),
  ];
  const offered = (options: { value: number }[]) => options.map((option) => option.value);

  it.each([
    ['this panel', all[0]!, null, [2]],
    ['a node', all[2]!, null, [4]],
    ['a server below the node', all[4]!, null, []],
    ['a new inbound here', null, null, [1, 2]],
    ['a new inbound on the node', null, 3, [3, 4]],
  ])('offers for %s only inbounds on the same server', (_name, edited, deployTo, want) => {
    const { result } = renderHook(() => useInboundFallbacks(edited, all, nodes, deployTo));
    expect(offered(result.current.fallbackChildOptions)).toEqual(want);
    act(() => result.current.addAllFallbacks());
    expect(result.current.fallbacks.map((row) => row.childId)).toEqual(want);
  });

  it('offers the others for a rule with a destination, and names the one that is chosen', () => {
    const { result } = renderHook(() => useInboundFallbacks(all[0]!, all, nodes));
    act(() => result.current.addFallback());
    const row = () => result.current.fallbacks[0]!;
    act(() => result.current.updateFallback(row().rowKey, { dest: '192.0.2.1:1003' }));
    expect(offered(result.current.fallbackOptionsFor(row()))).toEqual([2, 3, 4, 5]);
    act(() => result.current.updateFallback(row().rowKey, { childId: 3 }));
    act(() => result.current.updateFallback(row().rowKey, { dest: '' }));
    expect(offered(result.current.fallbackOptionsFor(row()))).toEqual([2, 3]);
  });
});
