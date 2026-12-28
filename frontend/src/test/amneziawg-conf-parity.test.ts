import { describe, it, expect } from 'vitest';

import { genAmneziaWGConfig } from '@/lib/xray/inbound-link';
import type { AmneziawgInboundSettings } from '@/schemas/protocols/inbound/amneziawg';

// wg-quick(8)'s own peer order, kept by genAmneziaWGConfig and amneziaWGConfigText in Go alike:
// a user comparing a share link with a downloaded .conf sees any drift.
const PEER_FIELD_ORDER = [
  'PublicKey',
  'PresharedKey',
  'AllowedIPs',
  'Endpoint',
  'PersistentKeepalive',
];

function peerFields(conf: string): string[] {
  const peerBlock = conf.slice(conf.indexOf('[Peer]'));
  return peerBlock
    .split('\n')
    .map((line) => line.split('=')[0].trim())
    .filter((key) => PEER_FIELD_ORDER.includes(key));
}

interface TunnelConfGolden {
  inbound: { protocol: string; port: number; settings: AmneziawgInboundSettings };
  email: string;
  address: string;
  configs: string[][];
}

// The Go downloads are checked against the same fixtures in internal/sub/tunnel_conf_golden_test.go.
const goldens = Object.entries(
  import.meta.glob<TunnelConfGolden>('./golden/fixtures/tunnel-conf/*.json', {
    eager: true,
    import: 'default',
  }),
).filter(([, golden]) => golden.inbound.protocol === 'amneziawg');

function confLines(conf: string): string[] {
  return conf
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line !== '' && !line.startsWith('#'));
}

describe('AmneziaWG share-link .conf matches the panel downloads', () => {
  it('has fixtures to compare against', () => {
    expect(goldens.length).toBeGreaterThan(0);
  });

  it.each(goldens)('%s', (_path, golden) => {
    const peerIndex = golden.inbound.settings.clients.findIndex((c) => c.email === golden.email);
    const conf = genAmneziaWGConfig({
      settings: golden.inbound.settings,
      address: golden.address,
      port: golden.inbound.port,
      peerIndex,
    });
    expect(golden.configs.map(() => confLines(conf))).toEqual(golden.configs);
  });
});

describe('AmneziaWG share-link .conf peer block', () => {
  const settings = {
    server: {
      publicKey: 'serverPubKey==',
      primaryDns: '8.8.8.8',
      secondaryDns: '',
      mtu: 1420,
      jc: 4,
      jmin: 40,
      jmax: 100,
      s1: 30,
      s2: 90,
      s3: 0,
      s4: 0,
      h1: '',
      h2: '',
      h3: '',
      h4: '',
    },
    clients: [
      {
        email: 'peer-1',
        privateKey: 'clientPrivKey==',
        allowedIPs: ['10.8.1.2/32'],
        preSharedKey: 'psk==',
        keepAlive: 25,
      },
    ],
  } as unknown as AmneziawgInboundSettings;

  const build = (s: AmneziawgInboundSettings) =>
    genAmneziaWGConfig({
      settings: s,
      address: 'awg.example.test',
      port: 51820,
      remark: 'awg-peer-1',
      peerIndex: 0,
    });

  it('uses the wg-quick peer order and ends on its last set field', () => {
    const conf = build(settings);
    expect(peerFields(conf)).toEqual(PEER_FIELD_ORDER);
    expect(conf.endsWith('\n')).toBe(false);
  });

  it('drops an unset preSharedKey without disturbing the rest', () => {
    const noPsk = {
      ...settings,
      clients: [{ ...settings.clients[0], preSharedKey: '' }],
    } as AmneziawgInboundSettings;
    expect(peerFields(build(noPsk))).toEqual(PEER_FIELD_ORDER.filter((f) => f !== 'PresharedKey'));
  });
});

// s4 junk is prepended to every transport packet and never clamped to the MTU,
// so the share link must write the S4-aware value the server interface uses.
describe('AmneziaWG share-link .conf MTU', () => {
  function mtuLine(mtu: number | undefined, s4: number): string | undefined {
    const settings = {
      server: { publicKey: 'serverPubKey==', mtu, jc: 4, jmin: 40, jmax: 100, s1: 30, s2: 90, s4 },
      clients: [{ email: 'peer-1', privateKey: 'clientPrivKey==', allowedIPs: ['10.8.1.2/32'] }],
    } as unknown as AmneziawgInboundSettings;
    const conf = genAmneziaWGConfig({
      settings,
      address: 'awg.example.test',
      port: 51820,
      remark: 'awg-peer-1',
      peerIndex: 0,
    });
    return conf.split('\n').find((l) => l.startsWith('MTU = '));
  }

  it('always emits an MTU, even when the inbound has none set', () => {
    // 1420 - 27: without this the client stays on its own 1420 default and
    // fragments every full-size packet it sends.
    expect(mtuLine(undefined, 27)).toBe('MTU = 1393');
  });

  it('keeps an explicit MTU untouched', () => {
    expect(mtuLine(1380, 27)).toBe('MTU = 1380');
  });

  it('falls back to the plain default when there is no s4', () => {
    expect(mtuLine(undefined, 0)).toBe('MTU = 1420');
  });
});
