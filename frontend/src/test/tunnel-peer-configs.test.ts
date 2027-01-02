import { afterAll, beforeAll, describe, expect, it, vi } from 'vitest';
import { buildAmneziaWGConfigs } from '@/pages/clients/amneziawgConfig';
import { buildTuicConfigs } from '@/pages/clients/tuicConfig';
import { buildWireguardDeviceConfigs } from '@/pages/clients/wireguardConfig';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';

// The record mirrors the tunnel saved last, here the second WireGuard inbound.
const client: ClientRecord = {
  email: 'two@x',
  uuid: '11111111-1111-4111-8111-111111111111',
  password: 'record-password',
  privateKey: 'record-key',
  publicKey: 'record-public',
  preSharedKey: 'record-psk',
  keepAlive: 25,
  inboundIds: [1, 2, 3, 4],
};
const inbounds: Record<number, InboundOption> = {
  1: { id: 1, protocol: 'wireguard', port: 51820, tag: 'wg-1' } as InboundOption,
  2: { id: 2, protocol: 'wireguard', port: 51821, tag: 'wg-2' } as InboundOption,
  3: { id: 3, protocol: 'amneziawg', port: 51822, tag: 'awg', awgServer: {} } as InboundOption,
  4: { id: 4, protocol: 'tuic', port: 8443, tag: 'tuic' } as InboundOption,
};
const peers = {
  1: { privateKey: 'first-key', publicKey: 'first-public' },
  2: {
    privateKey: 'record-key',
    publicKey: 'record-public',
    preSharedKey: 'record-psk',
    keepAlive: 25,
  },
  3: {
    privateKey: 'awg-key',
    publicKey: 'awg-public',
    preSharedKey: 'awg-psk',
    keepAlive: '20-30',
  },
  4: { password: 'tuic-password' },
};

const secrets = (text: string) =>
  text
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => /^(PrivateKey|PresharedKey|PersistentKeepalive|password)\b/.test(line));

describe('client configs of a client on several tunnels', () => {
  beforeAll(() => void vi.stubGlobal('window', { location: { hostname: 'panel.example' } }));
  afterAll(() => void vi.unstubAllGlobals());

  it('have the WireGuard peer of each inbound', () => {
    const configs = buildWireguardDeviceConfigs(
      client,
      [inbounds[1]!, inbounds[2]!],
      undefined,
      undefined,
      undefined,
      'panel.example',
      '',
      false,
      peers,
    );
    expect(configs.map((config) => secrets(config.text))).toEqual([
      ['PrivateKey = first-key'],
      ['PrivateKey = record-key', 'PresharedKey = record-psk', 'PersistentKeepalive = 25'],
    ]);
  });

  it('have the AmneziaWG peer', () => {
    const configs = buildAmneziaWGConfigs(client, inbounds, undefined, undefined, '', peers);
    expect(configs.map((config) => secrets(config.text))).toEqual([
      ['PrivateKey = awg-key', 'PresharedKey = awg-psk', 'PersistentKeepalive = 20-30'],
    ]);
  });

  it('have the TUIC password', () => {
    const configs = buildTuicConfigs(client, inbounds, undefined, '', peers);
    expect(configs.map((config) => secrets(config.text))).toEqual([['password: "tuic-password"']]);
  });
});
