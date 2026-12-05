import { describe, expect, it } from 'vitest';

import { genAmneziaWGConfig, genWireguardConfig } from '@/lib/xray/inbound-link';
import { buildAmneziaWGClientConfig } from '@/pages/clients/amneziawgConfig';
import { buildWireguardClientConfig } from '@/pages/clients/wireguardConfig';
import type { AmneziawgInboundSettings } from '@/schemas/protocols/inbound/amneziawg';
import type { WireguardInboundSettings } from '@/schemas/protocols/inbound/wireguard';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';

// #7343 / #7072: every .conf emitter writes the inbound's export-only [Peer]
// AllowedIPs, keeps the full tunnel when blank, and never touches Address.
const SPLIT = '0.0.0.0/5, 8.0.0.0/7, 172.32.0.0/11, ::/0';
const FULL = 'AllowedIPs = 0.0.0.0/0, ::/0\n';

const endpoint = { address: 'vpn.example.test', port: 51820, peerIndex: 0, remark: 'peer-1' };
const client = {
  email: 'peer-1',
  privateKey: 'clientPrivKey==',
  allowedIPs: '10.8.1.2/32',
} as unknown as ClientRecord;

const emitters: Record<string, (clientAllowedIPs: string | undefined) => string> = {
  genWireguardConfig: (clientAllowedIPs) =>
    genWireguardConfig({
      settings: {
        secretKey: '',
        clientAllowedIPs,
        peers: [{ privateKey: 'clientPrivKey==', allowedIPs: ['10.8.1.2/32'] }],
      } as unknown as WireguardInboundSettings,
      ...endpoint,
    }),
  buildWireguardClientConfig: (wgClientAllowedIPs) =>
    buildWireguardClientConfig(
      client,
      { id: 2, port: 51820, protocol: 'wireguard', wgClientAllowedIPs } as InboundOption,
      'vpn.example.test',
    ),
  genAmneziaWGConfig: (clientAllowedIPs) =>
    genAmneziaWGConfig({
      settings: {
        server: { publicKey: 'serverPubKey==', clientAllowedIPs },
        clients: [{ email: 'peer-1', privateKey: 'clientPrivKey==', allowedIPs: ['10.8.1.2/32'] }],
      } as unknown as AmneziawgInboundSettings,
      ...endpoint,
    }),
  buildAmneziaWGClientConfig: (clientAllowedIPs) =>
    buildAmneziaWGClientConfig(
      client,
      {
        id: 1,
        port: 51820,
        protocol: 'amneziawg',
        awgServer: { publicKey: 'serverPubKey==', clientAllowedIPs },
      } as InboundOption,
      'vpn.example.test',
    ),
};

describe.each(Object.entries(emitters))('%s [Peer] AllowedIPs', (_name, emit) => {
  it('writes the inbound split-tunnel list and keeps the tunnel address', () => {
    const conf = emit(` ${SPLIT} `);
    expect(conf).toContain(`AllowedIPs = ${SPLIT}\n`);
    expect(conf).not.toContain(FULL);
    expect(conf).toContain('Address = 10.8.1.2/32\n');
  });

  it.each([undefined, '', '   '])('keeps the full tunnel for %j', (value) => {
    expect(emit(value)).toContain(FULL);
  });
});
