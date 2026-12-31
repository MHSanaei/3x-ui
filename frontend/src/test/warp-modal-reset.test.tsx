import { afterEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import WarpModal from '@/pages/xray/overrides/WarpModal';
import { emptyImpact } from '@/pages/xray/reference-cleanup';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const replies: Record<string, unknown> = {
  '/panel/api/xray/warp/data': { device_id: 'd', access_token: 'a', private_key: 'new-key' },
  '/panel/api/xray/warp/config': {
    config: {
      client_id: 'AQID',
      interface: { addresses: { v4: '172.16.0.9' } },
      peers: [{ public_key: 'new-peer', endpoint: { host: 'engage.cloudflareclient.com:2408' } }],
    },
  },
  '/panel/api/xray/warp/regMasque': {
    privateKey: 'new-private',
    publicKey: 'new-public',
    address: ['172.16.0.9'],
    endpoint: '162.159.198.1',
  },
};

function renderModal(outbound: Record<string, unknown>) {
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) =>
    url === '/panel/api/setting/all'
      ? new Msg(true, '', {})
      : new Msg(true, '', JSON.stringify(replies[url])),
  );
  const onResetOutbound = vi.fn();
  renderWithProviders(
    <WarpModal
      open
      templateSettings={{ outbounds: [{ tag: 'direct' }, outbound as { tag: string }] }}
      onClose={() => {}}
      onAddOutbound={() => {}}
      onResetOutbound={onResetOutbound}
      planRemoveOutbound={emptyImpact}
      onRemoveOutbound={() => {}}
    />,
  );
  return onResetOutbound;
}

async function press(name: RegExp) {
  const button = await screen.findByRole('button', { name });
  await waitFor(() => expect(button.className).not.toContain('ant-btn-loading'));
  fireEvent.click(button);
}

afterEach(() => {
  vi.restoreAllMocks();
});

// Rebuilt from scratch, an outbound that chained through another one dialled the server directly.
describe('WarpModal on an outbound the operator has changed', () => {
  it('resets the WireGuard account data and nothing else', async () => {
    const stored = {
      tag: 'warp',
      protocol: 'wireguard',
      sendThrough: '192.0.2.7',
      streamSettings: { sockopt: { dialerProxy: 'hop' } },
      settings: {
        mtu: 1280,
        secretKey: 'old-key',
        address: ['172.16.0.2/32'],
        reserved: [9, 9, 9],
        peers: [{ publicKey: 'old-peer', endpoint: 'old.example:500', keepAlive: 5 }],
      },
    };
    const onResetOutbound = renderModal(stored);
    await press(/Refresh/);
    await press(/^Reset$/);

    expect(onResetOutbound).toHaveBeenCalledExactlyOnceWith({
      index: 1,
      outbound: {
        ...stored,
        settings: {
          mtu: 1280,
          secretKey: 'new-key',
          address: ['172.16.0.9/32'],
          reserved: [1, 2, 3],
          peers: [
            {
              publicKey: 'new-peer',
              endpoint: 'engage.cloudflareclient.com:2408',
              keepAlive: 5,
            },
          ],
        },
      },
    });
  });

  it('puts a new MASQUE enrollment on the outbound that is already there', async () => {
    const stored = {
      tag: 'warp-masque',
      protocol: 'masque',
      enabled: false,
      settings: { address: '162.159.198.2', port: 4443 },
      streamSettings: {
        network: 'masque',
        security: 'tls',
        tlsSettings: { serverName: 'consumer-masque.cloudflareclient.com', alpn: ['h2'] },
        sockopt: { dialerProxy: 'hop' },
        masqueSettings: {
          warp: { privateKey: 'old', publicKey: 'old', address: ['172.16.0.2'] },
        },
      },
    };
    const onResetOutbound = renderModal(stored);
    await press(/Add WARP over MASQUE outbound/);

    await waitFor(() =>
      expect(onResetOutbound).toHaveBeenCalledExactlyOnceWith({
        index: 1,
        outbound: {
          ...stored,
          settings: { address: '162.159.198.1', port: 4443 },
          streamSettings: {
            ...stored.streamSettings,
            masqueSettings: {
              warp: {
                privateKey: 'new-private',
                publicKey: 'new-public',
                address: ['172.16.0.9'],
              },
            },
          },
        },
      }),
    );
  });
});
