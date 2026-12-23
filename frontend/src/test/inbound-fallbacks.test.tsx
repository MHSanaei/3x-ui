import { describe, expect, it } from 'vitest';
import { act, renderHook } from '@testing-library/react';

import { useInboundFallbacks } from '@/pages/inbounds/form/useInboundFallbacks';
import { DBInbound } from '@/models/dbinbound';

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
