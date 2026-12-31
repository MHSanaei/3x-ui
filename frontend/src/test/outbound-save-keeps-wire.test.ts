import { describe, expect, it } from 'vitest';

import { formValuesToWirePayload, rawOutboundToFormValues } from '@/lib/xray/outbound-form-adapter';

type Raw = Record<string, unknown>;

const UUID = '11111111-2222-4333-8444-555555555555';
const vlessServer = { address: 's.example', port: 443, id: UUID, flow: '', encryption: 'none' };

const save = (raw: Raw): Raw => formValuesToWirePayload(rawOutboundToFormValues(raw));

// JSON drops the undefined members the adapter leaves behind, as the real save does.
const savedSettings = (protocol: string, settings: Raw, streamSettings?: Raw): Raw =>
  JSON.parse(JSON.stringify(save({ protocol, settings, streamSettings }).settings)) as Raw;

describe('outbound save: streamSettings', () => {
  // xray-core dials an upstream proxy through its stream; without it the credentials go out in clear.
  it.each([
    ['http', { address: 'p.example', port: 8443, user: 'u', pass: 'p' }],
    ['socks', { address: 'p.example', port: 8443, user: 'u', pass: 'p' }],
  ])('%s keeps its transport, TLS and masks', (protocol, settings) => {
    const streamSettings = {
      network: 'ws',
      wsSettings: { path: '/proxy' },
      security: 'tls',
      tlsSettings: { serverName: 'p.example', alpn: ['http/1.1'] },
      sockopt: { mark: 255 },
      finalmask: { tcp: [{ type: 'fragment', settings: { packets: 'tlshello', length: '1-3' } }] },
    };
    expect(save({ protocol, settings, streamSettings }).streamSettings).toEqual(streamSettings);
  });

  it.each([
    [
      'freedom',
      {},
      {
        network: 'tcp',
        security: 'tls',
        tlsSettings: { serverName: 'fromMitm', alpn: ['fromMitm'] },
        sockopt: { mark: 1 },
      },
    ],
    [
      'dns',
      { rewriteNetwork: 'tcp', rewriteAddress: '1.1.1.1', rewritePort: 853 },
      {
        network: 'tcp',
        security: 'tls',
        tlsSettings: { serverName: 'one.one.one.one' },
        finalmask: { udp: [{ type: 'noise', settings: { noise: [{ rand: '10-20' }] } }] },
      },
    ],
  ])('%s keeps the stream keys its form does not show', (protocol, settings, streamSettings) => {
    expect(save({ protocol, settings, streamSettings }).streamSettings).toEqual(streamSettings);
  });
});

describe('outbound save: freedom firewall', () => {
  // Every form below is one xray-core reads; a condition lost here turns "one port" into "every port".
  it.each([
    [
      'a numeric port',
      { action: 'allow', network: 'tcp', port: 443 },
      { action: 'allow', network: 'tcp', port: '443' },
    ],
    [
      'an ip list written as one string',
      { action: 'block', ip: 'geoip:private,10.0.0.0/8' },
      { action: 'block', ip: ['geoip:private', '10.0.0.0/8'] },
    ],
    ['an action in another case', { action: 'Allow', port: '80' }, { action: 'allow', port: '80' }],
    [
      'a numeric delay and an upper-case reply',
      { action: 'BLOCK', delay: 0, reply: { type: 'HTTP' } },
      { action: 'block', delay: '0', reply: { type: 'http' } },
    ],
    ['a numeric blockDelay', { action: 'block', blockDelay: 60 }, { action: 'block', delay: '60' }],
    // The core refuses this one at save, which beats blocking everything without a word.
    ['an action nobody knows', { action: 'reject', port: 25 }, { action: 'reject', port: '25' }],
  ])('keeps the meaning of %s', (_, rule, saved) => {
    expect(savedSettings('freedom', { firewall: [rule] })).toEqual({ finalRules: [saved] });
  });

  it('reads a blackhole response type in any case', () => {
    expect(savedSettings('blackhole', { response: { type: 'HTTP' } })).toEqual({
      response: { type: 'http' },
    });
  });
});

describe('outbound save: VLESS', () => {
  const vision = { network: 'tcp', security: 'tls', tlsSettings: { serverName: 's.example' } };
  const flow = 'xtls-rprx-vision';

  // Under a Vision flow or on XHTTP the core still pools UDP; only TCP multiplexing has no place there.
  it.each([
    ['a Vision flow', { ...vlessServer, flow }, vision],
    ['XHTTP', vlessServer, { network: 'xhttp', security: 'none', xhttpSettings: { path: '/' } }],
  ])('keeps the XUDP half of multiplex with %s', (_, settings, streamSettings) => {
    const multiplex = { xudpMaxInnerConns: 16, xudpMaxReuseTimes: 64, xudpProxyUDP443: 'allow' };
    const saved = savedSettings(
      'vless',
      { ...settings, multiplex: { ...multiplex, maxInnerConns: 8, maxReuseTimes: 128 } },
      streamSettings,
    );
    expect(saved.multiplex).toEqual(multiplex);
  });

  it('keeps the Vision seed with the udp443 variant of the flow', () => {
    const settings = {
      ...vlessServer,
      flow: `${flow}-udp443`,
      testpre: 3,
      testseed: [800, 400, 800, 200],
    };
    expect(savedSettings('vless', settings, vision)).toEqual(settings);
  });

  it('keeps a seed that switches long padding off with a zero', () => {
    const settings = { ...vlessServer, flow, testseed: [0, 500, 0, 256] };
    expect(savedSettings('vless', settings, vision)).toEqual(settings);
  });
});

describe('outbound save: DNS', () => {
  it('leaves an unset rewritePort unset', () => {
    expect(savedSettings('dns', {})).toEqual({});
  });

  it('reads network and action in any case and keeps the comma of a regexp', () => {
    const regexp = 'regexp:^a{1,3}\\.example$';
    expect(
      savedSettings('dns', {
        rewriteNetwork: 'TCP',
        rules: [
          { action: 'Hijack', qType: 1, domain: [regexp, 'b.example'] },
          { action: 'drop', domain: 'c.example,d.example' },
        ],
      }),
    ).toEqual({
      rewriteNetwork: 'tcp',
      rules: [
        { action: 'hijack', qType: 1, domain: [regexp, 'b.example'] },
        { action: 'drop', domain: ['c.example', 'd.example'] },
      ],
    });
  });
});

describe('outbound save: WireGuard', () => {
  const peers = [{ publicKey: 'pk', allowedIPs: ['0.0.0.0/0'], endpoint: 'e.example:51820' }];

  it('reads reserved bytes written as base64', () => {
    expect(savedSettings('wireguard', { reserved: 'AQL/', peers }).reserved).toEqual([1, 2, 255]);
  });

  // An empty list overrides the core's own tunnel addresses, and then no dial finds a source.
  it('leaves a blank address out', () => {
    expect(savedSettings('wireguard', { peers })).not.toHaveProperty('address');
  });
});

describe('outbound save: sniffing', () => {
  const sniffed = (sniffing: Raw) =>
    savedSettings('loopback', { inboundTag: 'in', sniffing: { enabled: true, ...sniffing } })
      .sniffing as Raw;

  it.each([
    ['an empty list', { destOverride: [] }, []],
    ['no list', {}, []],
    ['a comma string', { destOverride: 'http,tls' }, ['http', 'tls']],
    ['aliases', { destOverride: ['HTTPS', 'ssl', 'fakedns+others'] }, ['tls', 'fakedns']],
  ])('does not turn %s into every protocol', (_, sniffing, destOverride) => {
    expect(sniffed(sniffing).destOverride).toEqual(destOverride);
  });

  it('keeps exclusions written as one string', () => {
    expect(
      sniffed({ domainsExcluded: 'a.example,b.example', ipsExcluded: 'geoip:private' }),
    ).toMatchObject({
      domainsExcluded: ['a.example', 'b.example'],
      ipsExcluded: ['geoip:private'],
    });
  });
});

describe('outbound save: settings the form has no control for', () => {
  it.each([
    ['vless', { ...vlessServer, level: 1, email: 'r@x' }],
    ['vmess', { address: 's', port: 443, id: UUID, security: 'auto', level: 1, experiments: 'E' }],
    ['trojan', { address: 's', port: 443, password: 'p', level: 1 }],
    ['shadowsocks', { address: 's', port: 443, password: 'p', method: 'aes-256-gcm', level: 1 }],
    ['socks', { address: 's', port: 1080, user: 'u', pass: 'p', level: 1 }],
    ['http', { address: 's', port: 8080, user: 'u', pass: 'p', level: 1 }],
  ])('%s comes back exactly as stored', (protocol, settings) => {
    expect(savedSettings(protocol, settings)).toEqual(settings);
  });

  it.each([
    [
      'shadowsocks',
      { address: 's', port: 443, password: 'p', method: 'aes-256-gcm' },
      { uot: true, UoTVersion: 2 },
    ],
    [
      'vmess',
      { address: 's', port: 443, id: UUID, security: 'auto' },
      { alterId: 0, vnext: [{ address: 'old' }] },
    ],
    ['vless', vlessServer, { seed: 'x', Servers: [] }],
    ['freedom', { redirect: ':80' }, { noise: {}, ipsBlocked: [], domainStrategy: 'AsIs' }],
  ])('%s does not write back what the core removed', (protocol, settings, retired) => {
    expect(savedSettings(protocol, { ...settings, ...retired })).toEqual(settings);
  });
});

// The core still applies nonIPQuery and blockTypes, and refuses them beside `rules`.
describe('outbound save: legacy DNS policy', () => {
  const hijack = { action: 'hijack', qType: '1,28' };
  it.each([
    [
      { nonIPQuery: 'skip', blockTypes: [65] },
      [{ action: 'drop', qType: 65 }, hijack, { action: 'direct' }],
    ],
    [
      { blockTypes: [0, 65] },
      [{ action: 'return', qType: '0,65', rCode: 5 }, hijack, { action: 'return', rCode: 5 }],
    ],
    [{ nonIPQuery: 'drop' }, [hijack, { action: 'drop' }]],
    [{ nonIPQuery: null, blockTypes: null }, undefined],
    [{ nonIPQuery: 'skip', rules: [{ action: 'drop' }] }, [{ action: 'drop' }]],
  ])('%j', (legacy, rules) => {
    expect(savedSettings('dns', { rewritePort: 53, ...legacy })).toEqual({
      rewritePort: 53,
      ...(rules && { rules }),
    });
  });
});
