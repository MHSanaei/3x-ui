/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import {
  rawInboundToFormValues,
  formValuesToWirePayload,
  type RawInboundRow,
} from '@/lib/xray/inbound-form-adapter';
import { DBInbound, type DBInboundInit } from '@/models/dbinbound';
import { InboundDbFieldsSchema, InboundFormSchema } from '@/schemas/forms/inbound-form';
import { normalizeXhttpForWire } from '@/lib/xray/stream-wire-normalize';
import { SockoptStreamSettingsSchema } from '@/schemas/protocols/stream/sockopt';

// Round-trip: raw DB row → InboundFormValues → wire payload, asserting
// that the JSON-stringified settings/streamSettings/sniffing in the
// payload deserialize back to the same data the raw row carried.

interface FixtureCase {
  name: string;
  row: RawInboundRow;
  expectedProtocol: string;
}

const vlessRow: RawInboundRow = {
  id: 7,
  port: 12345,
  listen: '0.0.0.0',
  protocol: 'vless',
  remark: 'edge-1',
  enable: true,
  up: 1024,
  down: 2048,
  total: 1_000_000_000,
  expiryTime: 0,
  trafficReset: 'monthly',
  trafficResetDay: 15,
  lastTrafficResetTime: 0,
  tag: 'inbound-1',
  nodeId: null,
  settings: {
    clients: [
      {
        id: '8c14d6f7-2e3b-4a91-9d24-3f7a6b8c1e02',
        email: 'alice@example.test',
        flow: '',
        limitIp: 0,
        totalGB: 0,
        expiryTime: 0,
        enable: true,
        tgId: 0,
        subId: 'abc123def',
        comment: '',
        reset: 0,
      },
    ],
    decryption: 'none',
    encryption: 'none',
    fallbacks: [],
  },
  streamSettings: {
    network: 'tcp',
    security: 'none',
    tcpSettings: { header: { type: 'none' } },
  },
  sniffing: {
    enabled: false,
    destOverride: ['http', 'tls', 'quic', 'fakedns'],
    metadataOnly: false,
    routeOnly: false,
    ipsExcluded: [],
    domainsExcluded: [],
  },
} as RawInboundRow & { id: number };

const cases: FixtureCase[] = [
  { name: 'vless tcp none', row: vlessRow, expectedProtocol: 'vless' },
  {
    name: 'string-coerced settings',
    row: {
      ...vlessRow,
      settings: JSON.stringify(vlessRow.settings),
      streamSettings: JSON.stringify(vlessRow.streamSettings),
      sniffing: JSON.stringify(vlessRow.sniffing),
    },
    expectedProtocol: 'vless',
  },
  {
    name: 'empty stream settings drop to undefined',
    row: { ...vlessRow, streamSettings: '' },
    expectedProtocol: 'vless',
  },
  {
    name: 'unknown trafficReset coerces to never',
    row: { ...vlessRow, trafficReset: 'totally-fabricated' },
    expectedProtocol: 'vless',
  },
];

describe('rawInboundToFormValues', () => {
  for (const { name, row, expectedProtocol } of cases) {
    it(`maps ${name}`, () => {
      const values = rawInboundToFormValues(row);
      expect(values.protocol).toBe(expectedProtocol);
      expect(values.port).toBe(row.port);
      expect(values.remark).toBe(row.remark ?? '');
      if (name === 'unknown trafficReset coerces to never') {
        expect(values.trafficReset).toBe('never');
      }
      if (name === 'empty stream settings drop to undefined') {
        expect(values.streamSettings).toBeUndefined();
      }
      expect(values.shareAddrStrategy).toBe('node');
      expect(values.shareAddr).toBe('');
    });
  }

  it('does not mutate the inbound row it reads', () => {
    const row = {
      ...vlessRow,
      settings: { clients: [{ email: 'kept@example.test', totalGB: 1 }], decryption: 'none' },
      streamSettings: {
        network: 'xhttp',
        security: 'tls',
        xhttpSettings: { path: '/x', xmux: { maxConcurrency: '8' } },
        sockopt: { v6only: true },
      },
      sniffing: { enabled: true, destOverride: ['http', 'tls'] },
    };
    const before = JSON.stringify(row);
    rawInboundToFormValues(row);
    expect(JSON.stringify(row)).toBe(before);
  });

  it('produces values that the InboundFormSchema accepts', () => {
    const values = rawInboundToFormValues(vlessRow);
    const result = InboundFormSchema.safeParse(values);
    expect(result.success).toBe(true);
  });

  it('keeps already stored signed keep-alive values through a save', () => {
    const row = {
      ...vlessRow,
      streamSettings: {
        network: 'xhttp',
        security: 'none',
        xhttpSettings: {
          path: '/app',
          mode: 'auto',
          enableXmux: true,
          xmux: { hKeepAlivePeriod: -2 },
        },
        sockopt: { tcpKeepAliveIdle: -1, tcpKeepAliveInterval: -2 },
      },
    };
    const values = rawInboundToFormValues(row);
    expect(InboundFormSchema.safeParse(values).success).toBe(true);

    const payload = formValuesToWirePayload(values);
    const stream = JSON.parse(payload.streamSettings) as {
      sockopt: Record<string, unknown>;
      xhttpSettings: { xmux: Record<string, unknown> };
    };
    expect(stream.sockopt.tcpKeepAliveIdle).toBe(-1);
    expect(stream.sockopt.tcpKeepAliveInterval).toBe(-2);
    expect(stream.xhttpSettings.xmux.hKeepAlivePeriod).toBe(-2);
  });
});

// Regression: wireguard (UDP-only) and tunnel (dokodemo-door) have no
// user-selectable transport, so the modal submits streamSettings WITHOUT a
// `network` key — just `security`, plus `sockopt` for tunnel's TProxy. The
// network schema must accept that transportless shape; before the transportless
// union branch landed it failed with "Invalid discriminator value. Expected
// 'tcp' | ..." and blocked every wireguard/tunnel save.
describe('transportless streamSettings (wireguard / tunnel)', () => {
  it('accepts wireguard with a network-less streamSettings', () => {
    const result = InboundFormSchema.safeParse({
      port: 51820,
      protocol: 'wireguard',
      settings: { secretKey: 'cE9mYWtlLXNlY3JldC1rZXktZm9yLXVuaXQtdGVzdA==', peers: [] },
      streamSettings: { security: 'none' },
    });
    expect(result.success).toBe(true);
  });

  it('accepts tunnel with sockopt.tproxy and no network', () => {
    const result = InboundFormSchema.safeParse({
      port: 12345,
      protocol: 'tunnel',
      settings: { allowedNetwork: 'tcp,udp', followRedirect: true, portMap: {} },
      streamSettings: {
        security: 'none',
        sockopt: SockoptStreamSettingsSchema.parse({ tproxy: 'tproxy' }),
      },
    });
    expect(result.success).toBe(true);
    if (result.success) {
      const stream = result.data.streamSettings as {
        network?: unknown;
        sockopt?: { tproxy?: string };
      };
      expect(stream.network).toBeUndefined();
      expect(stream.sockopt?.tproxy).toBe('tproxy');
    }
  });

  it('fills sockopt schema defaults for a stored inbound missing tproxy (#5956)', () => {
    const values = rawInboundToFormValues({
      port: 443,
      protocol: 'vless',
      settings: { clients: [] },
      streamSettings: JSON.stringify({
        network: 'tcp',
        security: 'none',
        sockopt: { tcpFastOpen: true },
      }),
    });
    const stream = values.streamSettings as {
      sockopt?: { tproxy?: string; tcpFastOpen?: boolean };
    };
    expect(stream.sockopt?.tproxy).toBe('off');
    expect(stream.sockopt?.tcpFastOpen).toBe(true);
  });

  it('still rejects a present-but-invalid network value', () => {
    const result = InboundFormSchema.safeParse({
      port: 12345,
      protocol: 'tunnel',
      settings: { allowedNetwork: 'tcp,udp', followRedirect: true, portMap: {} },
      streamSettings: { network: 'bogus', security: 'none' },
    });
    expect(result.success).toBe(false);
  });
});

describe('core transport names in a stored inbound', () => {
  const save = (streamSettings: unknown) => {
    const values = rawInboundToFormValues({ ...vlessRow, streamSettings });
    const parsed = InboundFormSchema.parse(values);
    return {
      form: values.streamSettings as Record<string, unknown>,
      wire: JSON.parse(formValuesToWirePayload(parsed).streamSettings) as Record<string, unknown>,
    };
  };

  it('opens and saves a raw inbound as the panel tcp transport', () => {
    const { form, wire } = save({
      network: 'raw',
      security: 'none',
      rawSettings: { acceptProxyProtocol: true },
    });
    expect(form.network).toBe('tcp');
    expect(wire).toEqual({
      network: 'tcp',
      security: 'none',
      tcpSettings: { acceptProxyProtocol: true },
    });
  });

  it('reads splithttp names on the separate download leg too', () => {
    const { form } = save({
      network: 'xhttp',
      security: 'none',
      splithttpSettings: {
        path: '/up',
        mode: 'packet-up',
        downloadSettings: {
          address: 'cdn.example.com',
          port: 443,
          method: 'splithttp',
          splithttpSettings: { path: '/down' },
        },
      },
    });
    expect((form.xhttpSettings as Record<string, unknown>).path).toBe('/up');
    expect((form.xhttpSettings as Record<string, unknown>).downloadSettings).toEqual({
      address: 'cdn.example.com',
      port: 443,
      network: 'xhttp',
      xhttpSettings: { path: '/down' },
    });
  });
});

// The core reads these rows as written. The form refused to save them, a remark edit included.
describe('an inbound stored in spellings only the core knows', () => {
  const save = (row: Partial<RawInboundRow>) => {
    const values = rawInboundToFormValues({ ...vlessRow, ...row });
    const wire = formValuesToWirePayload(InboundFormSchema.parse(values));
    return [
      values,
      { settings: JSON.parse(wire.settings), stream: JSON.parse(wire.streamSettings) },
    ];
  };
  const certificates = [{ certificateFile: '/c.pem', keyFile: '/k.pem' }];
  const tls = (tlsSettings: Record<string, unknown>) => ({
    network: 'tcp',
    security: 'tls',
    tlsSettings: { certificates, ...tlsSettings },
  });
  const sockopt = (value: Record<string, unknown>) => ({
    network: 'tcp',
    security: 'none',
    sockopt: value,
  });
  const rawHttp = (type: string, request: Record<string, unknown>) => ({
    network: 'tcp',
    security: 'none',
    tcpSettings: { header: { type, request } },
  });

  it.each([
    ['blank security', { network: 'tcp', security: '' }, { security: 'none' }],
    ['upper-case security', { ...tls({}), security: 'TLS' }, { security: 'tls' }],
    ['alpn in one string', tls({ alpn: 'h2,http/1.1' }), tls({ alpn: ['h2', 'http/1.1'] })],
    [
      'certificate usage',
      tls({ certificates: [{ ...certificates[0], usage: 'Encipherment' }] }),
      tls({ certificates: [{ ...certificates[0], usage: 'encipherment' }] }),
    ],
    [
      'fingerprint letter case',
      tls({ settings: { fingerprint: 'Chrome' } }),
      tls({ settings: { fingerprint: 'chrome' } }),
    ],
    [
      'a fingerprint the form does not list',
      tls({ settings: { fingerprint: 'hellochrome_120' } }),
      tls({ settings: { fingerprint: 'hellochrome_120' } }),
    ],
    [
      'a REALITY fingerprint',
      {
        network: 'tcp',
        security: 'reality',
        realitySettings: { target: 'a.test:443', settings: { fingerprint: 'HelloChrome_120' } },
      },
      { realitySettings: { settings: { fingerprint: 'hellochrome_120' } } },
    ],
    [
      'a REALITY client without uTLS as the chrome the server stores',
      {
        network: 'tcp',
        security: 'reality',
        realitySettings: { target: 'a.test:443', settings: { fingerprint: 'HelloGolang' } },
      },
      { realitySettings: { settings: { fingerprint: 'chrome' } } },
    ],
    [
      'an external proxy fingerprint',
      {
        network: 'tcp',
        security: 'none',
        externalProxy: [{ dest: 'cdn.test', fingerprint: 'hellochrome_120' }],
      },
      { externalProxy: [{ dest: 'cdn.test', fingerprint: 'hellochrome_120' }] },
    ],
    [
      'xhttp mode',
      { network: 'xhttp', security: 'none', xhttpSettings: { mode: '' } },
      { xhttpSettings: { mode: 'auto' } },
    ],
    [
      'sockopt letter case',
      sockopt({ tproxy: 'TProxy', domainStrategy: 'useipv4', addressPortStrategy: 'srvportonly' }),
      sockopt({ tproxy: 'tproxy', domainStrategy: 'UseIPv4', addressPortStrategy: 'SrvPortOnly' }),
    ],
    [
      'blank sockopt values beside a set one',
      sockopt({ mark: 7, tproxy: '', domainStrategy: '', addressPortStrategy: '' }),
      sockopt({ mark: 7 }),
    ],
    [
      'curves in one string',
      tls({ curvePreferences: 'X25519,CurveP256' }),
      tls({ curvePreferences: ['X25519', 'CurveP256'] }),
    ],
    [
      'an HTTP header as the core documents it',
      rawHttp('HTTP', {
        path: '/a,/b',
        headers: { Host: ['a.test', 'b.test'], Pragma: 'no-cache' },
      }),
      rawHttp('http', {
        path: ['/a', '/b'],
        headers: { Host: ['a.test', 'b.test'], Pragma: ['no-cache'] },
      }),
    ],
    [
      'an HTTP header without a path',
      rawHttp('http', { path: [] }),
      rawHttp('http', { path: ['/'] }),
    ],
    [
      'a transport the core takes for raw because none is named',
      { security: 'none', rawSettings: { acceptProxyProtocol: true } },
      { network: 'tcp', tcpSettings: { acceptProxyProtocol: true } },
    ],
    [
      'TLS without a named transport',
      { ...tls({}), network: undefined },
      { network: 'tcp', security: 'tls', tcpSettings: {} },
    ],
  ])('opens and saves %s', (_name, streamSettings, want) => {
    const [form, wire] = save({ streamSettings });
    expect(form).toMatchObject({ streamSettings: want });
    expect(wire).toMatchObject({ stream: want });
  });

  it.each([
    ['404', ''],
    ['Proxy', 'proxy'],
  ])('opens and saves the masquerade type %s as %j', (type, want) => {
    const hysteria = (masquerade: string, udpIdleTimeout: number) => ({
      network: 'hysteria',
      security: 'tls',
      tlsSettings: { certificates },
      hysteriaSettings: { version: 2, udpIdleTimeout, masquerade: { type: masquerade } },
    });
    const [form, wire] = save({
      protocol: 'hysteria',
      settings: { version: 2, clients: [] },
      streamSettings: hysteria(type, 0),
    });
    expect(form).toHaveProperty('streamSettings.hysteriaSettings.masquerade.type', want);
    // The core reads 0 as its default of 60 seconds.
    expect(wire).toMatchObject({ stream: hysteria(want, 60) });
  });

  it.each(['wireguard', 'masque'])('saves an MTU of 0 on %s as the default', (protocol) => {
    const settings = { secretKey: 'k', mtu: 0, clients: [], address: ['10.14.0.1/24'] };
    const [, wire] = save({ protocol, settings, streamSettings: { security: 'none' } });
    expect(wire).not.toHaveProperty('settings.mtu');
  });

  it('saves QUIC choices in any letter case', () => {
    const quic = (congestion: string, bbrProfile: string) => ({
      finalmask: { quicParams: { congestion, bbrProfile } },
    });
    const [, wire] = save({ streamSettings: { network: 'kcp', ...quic('BBR', 'Aggressive') } });
    expect(wire).toMatchObject({ stream: quic('bbr', 'aggressive') });
  });

  // The JSON tab writes into the open form, past the reading of the stored row.
  it('keeps raw settings pasted without a transport name', () => {
    const [form] = save({ streamSettings: { network: 'tcp' } });
    const pasted = { ...form, streamSettings: { tcpSettings: { acceptProxyProtocol: true } } };
    expect(InboundFormSchema.parse(pasted)).toMatchObject({
      streamSettings: { network: 'tcp', tcpSettings: { acceptProxyProtocol: true } },
    });
  });

  it('leaves a tunnel without a transport as it is', () => {
    const [, wire] = save({
      protocol: 'tunnel',
      settings: {},
      streamSettings: { sockopt: { tproxy: 'tproxy' } },
    });
    expect(wire).toHaveProperty('stream.sockopt.tproxy', 'tproxy');
    expect(wire).not.toHaveProperty('stream.network');
  });

  // Absent means 1.2 to 1.3 to the core, which is also what the form writes.
  it('saves blank TLS versions as the core reads them', () => {
    const [, wire] = save({ streamSettings: tls({ minVersion: '', maxVersion: '' }) });
    expect(wire).toMatchObject({ stream: tls({ minVersion: '1.2', maxVersion: '1.3' }) });
  });

  it.each([
    [
      'shadowsocks',
      { method: 'AEAD_AES_256_GCM', network: 'UDP,tcp' },
      { method: 'aes-256-gcm', network: 'tcp,udp' },
    ],
    ['tunnel', { network: ['tcp', 'udp'] }, { allowedNetwork: 'tcp,udp' }],
    // Anything but "password" lets everyone in, "Password" too.
    ['mixed', { auth: '' }, { auth: 'noauth' }],
    ['mixed', { auth: 'Password' }, { auth: 'noauth' }],
    ['vless', { clients: [], decryption: 'none', encryption: '' }, { encryption: 'none' }],
  ])('opens and saves the settings of a %s inbound', (protocol, settings, want) => {
    const [form, wire] = save({ protocol, settings, streamSettings: { network: 'tcp' } });
    expect(form).toMatchObject({ settings: want });
    expect(wire).toMatchObject({ settings: want });
  });
});

describe('formValuesToWirePayload', () => {
  it('stringifies settings/streamSettings/sniffing with empty-array/default pruning', () => {
    const values = rawInboundToFormValues(vlessRow);
    const payload = formValuesToWirePayload(values);

    expect(typeof payload.settings).toBe('string');
    expect(typeof payload.streamSettings).toBe('string');
    expect(typeof payload.sniffing).toBe('string');

    // Empty arrays like `fallbacks: []` drop out of the payload to match
    // the legacy panel's minimal JSON.
    const parsedSettings = JSON.parse(payload.settings);
    const { fallbacks: _f, ...expectedSettings } = vlessRow.settings as Record<string, unknown>;
    expect(parsedSettings).toEqual(expectedSettings);

    expect(JSON.parse(payload.streamSettings)).toEqual(vlessRow.streamSettings);

    // Disabled sniffing collapses to the bare `{ enabled: false }`
    // regardless of which destOverride/metadataOnly/etc. defaults the
    // form carries.
    expect(JSON.parse(payload.sniffing)).toEqual({ enabled: false });
  });

  it('emits empty string for absent streamSettings', () => {
    const values = rawInboundToFormValues({ ...vlessRow, streamSettings: '' });
    const payload = formValuesToWirePayload(values);
    expect(payload.streamSettings).toBe('');
  });

  it('emits empty sniffing for mtproto (mtg-served, not Xray)', () => {
    const values = rawInboundToFormValues({
      ...vlessRow,
      protocol: 'mtproto',
      settings: { fakeTlsDomain: 'www.cloudflare.com', secret: 'ee00' },
    });
    const payload = formValuesToWirePayload(values);
    expect(payload.protocol).toBe('mtproto');
    expect(payload.sniffing).toBe('');
  });

  // xray-core 26.10.31 (#7295): the XHTTP server reads h2Params; the form must not strip it.
  it('keeps an XHTTP inbound h2Params set through JSON', () => {
    const h2Params = { MaxConcurrentStreams: 512, MaxReadFrameSize: 1048576 };
    const values = rawInboundToFormValues({
      ...vlessRow,
      streamSettings: {
        network: 'xhttp',
        security: 'none',
        xhttpSettings: { path: '/x', mode: 'auto', h2Params },
      },
    });
    const payload = formValuesToWirePayload(values);
    expect(JSON.parse(payload.streamSettings).xhttpSettings.h2Params).toEqual(h2Params);
  });

  // #7739: core reads this key case-insensitively, so a lowercase one must reach the form field.
  it('lifts a lowercase h2Params maxReadFrameSize onto the key the form edits', () => {
    const values = rawInboundToFormValues({
      ...vlessRow,
      streamSettings: {
        network: 'xhttp',
        security: 'none',
        xhttpSettings: { path: '/x', h2Params: { maxReadFrameSize: 16384, PingTimeout: 5 } },
      },
    });
    const stream = values.streamSettings as unknown as {
      xhttpSettings: { h2Params: Record<string, unknown> };
    };
    expect(stream.xhttpSettings.h2Params).toEqual({ MaxReadFrameSize: 16384, PingTimeout: 5 });
  });

  // The panel sorts keys before core reads them, so lowercase wins in either stored order.
  it.each([
    { MaxReadFrameSize: 1048576, maxReadFrameSize: 16384 },
    { maxReadFrameSize: 16384, MaxReadFrameSize: 1048576 },
  ])('keeps the h2Params frame size core would use for %j', (h2Params) => {
    const values = rawInboundToFormValues({
      ...vlessRow,
      streamSettings: {
        network: 'xhttp',
        security: 'none',
        xhttpSettings: { path: '/x', h2Params },
      },
    });
    const payload = formValuesToWirePayload(values);
    expect(JSON.parse(payload.streamSettings).xhttpSettings.h2Params).toEqual({
      MaxReadFrameSize: 16384,
    });
  });

  it('omits nodeId when null', () => {
    const values = rawInboundToFormValues({ ...vlessRow, nodeId: null });
    const payload = formValuesToWirePayload(values);
    expect('nodeId' in payload).toBe(false);
  });

  it('includes nodeId when set', () => {
    const values = rawInboundToFormValues({ ...vlessRow, nodeId: 42 });
    const payload = formValuesToWirePayload(values);
    expect(payload.nodeId).toBe(42);
  });

  it('round-trips share address strategy fields', () => {
    const values = rawInboundToFormValues({
      ...vlessRow,
      shareAddrStrategy: 'custom',
      shareAddr: 'edge.example.test',
    });
    const payload = formValuesToWirePayload(values);
    expect(payload.shareAddrStrategy).toBe('custom');
    expect(payload.shareAddr).toBe('edge.example.test');
  });

  it('round-trips top-level fields through raw → values → payload → values', () => {
    // settings/streamSettings/sniffing don't round-trip byte-equal because
    // the wire payload prunes empty arrays and collapses disabled sniffing
    // to `{ enabled: false }`. Top-level scalars and the protocol picker
    // must still survive the round trip without loss.
    const original = rawInboundToFormValues({ ...vlessRow, preserveClientTraffic: true });
    const payload = formValuesToWirePayload(original);
    const replay = rawInboundToFormValues({
      port: payload.port,
      listen: payload.listen,
      protocol: payload.protocol,
      tag: payload.tag,
      settings: payload.settings,
      streamSettings: payload.streamSettings,
      sniffing: payload.sniffing,
      up: payload.up,
      down: payload.down,
      total: payload.total,
      remark: payload.remark,
      enable: payload.enable,
      expiryTime: payload.expiryTime,
      trafficReset: payload.trafficReset,
      trafficResetDay: payload.trafficResetDay,
      preserveClientTraffic: payload.preserveClientTraffic,
      lastTrafficResetTime: payload.lastTrafficResetTime,
      nodeId: payload.nodeId ?? null,
    });
    expect(replay.protocol).toBe(original.protocol);
    expect(replay.port).toBe(original.port);
    expect(replay.tag).toBe(original.tag);
    expect(replay.listen).toBe(original.listen);
    expect(replay.up).toBe(original.up);
    expect(replay.down).toBe(original.down);
    expect(replay.trafficResetDay).toBe(original.trafficResetDay);
    expect(replay.preserveClientTraffic).toBe(true);
    expect(replay.streamSettings).toEqual(original.streamSettings);
  });

  it('defaults a missing monthly reset day to the first', () => {
    expect(
      rawInboundToFormValues({ ...vlessRow, trafficResetDay: undefined }).trafficResetDay,
    ).toBe(1);
  });

  it('keeps the existing reset behavior for older inbounds', () => {
    const values = rawInboundToFormValues(vlessRow);
    expect(values.preserveClientTraffic).toBe(false);
    expect(formValuesToWirePayload(values).preserveClientTraffic).toBe(false);
  });
});

describe('excludeFromSub', () => {
  it('rawInboundToFormValues reads excludeFromSub and defaults to false', () => {
    expect(rawInboundToFormValues({ ...vlessRow, excludeFromSub: true }).excludeFromSub).toBe(true);
    expect(rawInboundToFormValues(vlessRow).excludeFromSub).toBe(false);
  });

  it('excludeFromSub survives raw → DBInbound → values → payload (the edit round-trip)', () => {
    const db = new DBInbound({ ...vlessRow, excludeFromSub: true } as unknown as DBInboundInit);
    const values = rawInboundToFormValues(db as unknown as RawInboundRow);
    const payload = formValuesToWirePayload(values);
    expect(payload.excludeFromSub).toBe(true);
  });
});

describe('disableFlow', () => {
  it('rawInboundToFormValues reads disableFlow and defaults to false', () => {
    expect(rawInboundToFormValues({ ...vlessRow, disableFlow: true }).disableFlow).toBe(true);
    expect(rawInboundToFormValues(vlessRow).disableFlow).toBe(false);
  });

  it('disableFlow survives raw → DBInbound → values → payload (the edit round-trip)', () => {
    const db = new DBInbound({ ...vlessRow, disableFlow: true } as unknown as DBInboundInit);
    const values = rawInboundToFormValues(db as unknown as RawInboundRow);
    const payload = formValuesToWirePayload(values);
    expect(payload.disableFlow).toBe(true);
  });
});

describe('subSortIndex', () => {
  it('rawInboundToFormValues defaults to 1 when field is absent', () => {
    const values = rawInboundToFormValues({ ...vlessRow, subSortIndex: undefined });
    expect(values.subSortIndex).toBe(1);
  });

  it('rawInboundToFormValues preserves positives and negatives; maps 0/absent to 1', () => {
    expect(rawInboundToFormValues({ ...vlessRow, subSortIndex: 5 }).subSortIndex).toBe(5);
    expect(rawInboundToFormValues({ ...vlessRow, subSortIndex: 0 }).subSortIndex).toBe(1);
    expect(rawInboundToFormValues({ ...vlessRow, subSortIndex: -10 }).subSortIndex).toBe(-10);
  });

  it('subSortIndex round-trips through raw → values → payload', () => {
    const values = rawInboundToFormValues({ ...vlessRow, subSortIndex: 42 });
    const payload = formValuesToWirePayload(values);
    const replay = rawInboundToFormValues({ ...vlessRow, subSortIndex: payload.subSortIndex });
    expect(replay.subSortIndex).toBe(42);
  });

  it('InboundDbFieldsSchema accepts integers including negatives and defaults to 1', () => {
    // Reject for the RIGHT reason: the issue must be about subSortIndex, not some
    // unrelated field — otherwise a schema that rejects everything would pass.
    const nonInt = InboundDbFieldsSchema.partial().safeParse({ subSortIndex: 1.5 });
    expect(nonInt.success).toBe(false);
    if (!nonInt.success) expect(nonInt.error.issues[0]?.path).toContain('subSortIndex');

    expect(InboundDbFieldsSchema.partial().safeParse({ subSortIndex: 0 }).success).toBe(true);
    expect(InboundDbFieldsSchema.partial().safeParse({ subSortIndex: -1 }).success).toBe(true);
    expect(InboundDbFieldsSchema.partial().safeParse({ subSortIndex: 5 }).success).toBe(true);
    expect(InboundDbFieldsSchema.parse({}).subSortIndex).toBe(1);
  });
});

describe('legacy xhttp session keys on edit (#5621)', () => {
  const legacyXhttpRow: RawInboundRow = {
    ...vlessRow,
    streamSettings: {
      network: 'xhttp',
      security: 'none',
      xhttpSettings: {
        path: '/xh',
        mode: 'packet-up',
        sessionPlacement: 'cookie',
        sessionKey: 'x_session',
      },
    },
  };

  it('rawInboundToFormValues lifts sessionPlacement/sessionKey onto the renamed keys', () => {
    const values = rawInboundToFormValues(legacyXhttpRow);
    const xhttp = (values.streamSettings as unknown as Record<string, Record<string, unknown>>)
      .xhttpSettings;
    expect(xhttp.sessionIDPlacement).toBe('cookie');
    expect(xhttp.sessionIDKey).toBe('x_session');
    expect(xhttp.sessionPlacement).toBeUndefined();
    expect(xhttp.sessionKey).toBeUndefined();
    expect(xhttp.path).toBe('/xh');
    expect(xhttp.xPaddingBytes).toBe('100-1000');
  });

  it('formValuesToWirePayload never emits the legacy key names', () => {
    const values = rawInboundToFormValues(legacyXhttpRow);
    const payload = formValuesToWirePayload(values);
    const stream = JSON.parse(payload.streamSettings) as Record<string, Record<string, unknown>>;
    expect(stream.xhttpSettings.sessionPlacement).toBeUndefined();
    expect(stream.xhttpSettings.sessionKey).toBeUndefined();
    expect(stream.xhttpSettings.sessionIDPlacement).toBe('cookie');
    expect(stream.xhttpSettings.sessionIDKey).toBe('x_session');
  });

  it('normalizeXhttpForWire lifts stale legacy keys that bypassed the schema', () => {
    const out = normalizeXhttpForWire(
      { sessionPlacement: 'header', sessionKey: 'x_raw' },
      'inbound',
    );
    expect(out.sessionIDPlacement).toBe('header');
    expect(out.sessionIDKey).toBe('x_raw');
    expect(out.sessionPlacement).toBeUndefined();
    expect(out.sessionKey).toBeUndefined();
  });
});

describe('xhttp xmux maxConcurrency survives a load/re-save round-trip', () => {
  const xmuxRow: RawInboundRow = {
    ...vlessRow,
    streamSettings: {
      network: 'xhttp',
      security: 'none',
      xhttpSettings: {
        path: '/xh',
        mode: 'auto',
        xmux: { maxConcurrency: '1-2' },
      },
    },
  };

  it('rawInboundToFormValues does not resurrect a non-zero maxConnections', () => {
    const values = rawInboundToFormValues(xmuxRow);
    const xhttp = (values.streamSettings as unknown as Record<string, Record<string, unknown>>)
      .xhttpSettings;
    expect(xhttp.enableXmux).toBe(true);
    const xmux = xhttp.xmux as Record<string, unknown>;
    expect(xmux.maxConcurrency).toBe('1-2');
    expect(xmux).not.toHaveProperty('maxConnections');
  });

  it('formValuesToWirePayload keeps maxConcurrency on an unedited re-save', () => {
    const values = rawInboundToFormValues(xmuxRow);
    const payload = formValuesToWirePayload(values);
    const stream = JSON.parse(payload.streamSettings) as Record<string, Record<string, unknown>>;
    const xmux = stream.xhttpSettings.xmux as Record<string, unknown>;
    expect(xmux.maxConcurrency).toBe('1-2');
  });
});

describe('XHTTP separate download', () => {
  const downloadSettings = {
    address: 'download.example.org',
    port: 443,
    network: 'xhttp',
    security: 'tls',
    tlsSettings: { serverName: 'download.example.org', alpn: ['h2'] },
    xhttpSettings: { path: '/down' },
  };

  it.each([
    ['stream-one', downloadSettings, 'xhttpDownloadStreamOne'],
    ['auto', { ...downloadSettings, network: 'tcp' }, 'xhttpDownloadNetwork'],
    [
      'auto',
      { ...downloadSettings, security: 'reality', realitySettings: { password: 'abc' } },
      'realityPublicKeyInvalid',
    ],
  ] as const)('rejects invalid separate download settings before save', (mode, download, why) => {
    const form = rawInboundToFormValues({
      ...vlessRow,
      streamSettings: {
        network: 'xhttp',
        security: 'none',
        xhttpSettings: { mode, extra: { downloadSettings: download } },
      },
    });
    const result = InboundFormSchema.safeParse(form);
    expect(result.error?.issues.map((issue) => issue.message)).toEqual([
      `pages.inbounds.form.${why}`,
    ]);
  });

  it.each([true, false])('retains the entire download stream (wrapped=%s)', (wrapped) => {
    const tuning = {
      downloadSettings,
      noGRPCHeader: true,
      uplinkChunkSize: '512-1024',
      scMinPostsIntervalMs: '60',
      xmux: { maxConnections: 4 },
    };
    const advanced = { ...tuning, futureOption: { weights: [1, 2] } };
    const xhttpSettings = { path: '/up', ...(wrapped ? { extra: advanced } : advanced) };
    const stream = { network: 'xhttp', security: 'none', xhttpSettings };
    const form = rawInboundToFormValues({ ...vlessRow, streamSettings: JSON.stringify(stream) });
    const saved = JSON.parse(formValuesToWirePayload(InboundFormSchema.parse(form)).streamSettings);
    expect(saved.xhttpSettings).toMatchObject({ path: '/up', ...advanced });
  });
});

it.each([true, false])(
  'saves an unrelated edit with numeric XHTTP ranges (wrapped=%s)',
  (wrapped) => {
    const ranges = {
      xPaddingBytes: 512,
      scMinPostsIntervalMs: 60,
      scMaxEachPostBytes: 32768,
      scStreamUpServerSecs: 25,
      sessionIDLength: 12,
      sessionIDTable: 'Base62',
      xmux: { maxConcurrency: 4, hMaxRequestTimes: 700, hMaxReusableSecs: 2400 },
    };
    const form = rawInboundToFormValues({
      ...vlessRow,
      streamSettings: {
        network: 'xhttp',
        security: 'none',
        xhttpSettings: wrapped ? { extra: ranges } : ranges,
      },
    });
    const parsed = InboundFormSchema.parse({ ...form, remark: 'edited' });
    const payload = formValuesToWirePayload(parsed);
    expect(payload.remark).toBe('edited');
    expect(JSON.parse(payload.streamSettings).xhttpSettings).toMatchObject({
      xPaddingBytes: '512',
      scMinPostsIntervalMs: '60',
      scMaxEachPostBytes: '32768',
      scStreamUpServerSecs: '25',
      sessionIDLength: '12',
      xmux: { maxConcurrency: 4, hMaxRequestTimes: 700, hMaxReusableSecs: 2400 },
    });
  },
);

it.each([true, false])(
  'treats explicit null downloadSettings as disabled (wrapped=%s)',
  (wrapped) => {
    const tuning = { downloadSettings: null, xPaddingBytes: '200-300' };
    const stream = {
      network: 'xhttp',
      security: 'none',
      xhttpSettings: wrapped ? { extra: tuning } : tuning,
    };
    const form = rawInboundToFormValues({ ...vlessRow, streamSettings: JSON.stringify(stream) });
    const parsed = InboundFormSchema.parse({ ...form, remark: 'edited' });
    const saved = JSON.parse(formValuesToWirePayload(parsed).streamSettings);
    expect(saved.xhttpSettings).not.toHaveProperty('downloadSettings');
    expect(saved.xhttpSettings.xPaddingBytes).toBe('200-300');
  },
);

// A config written by hand or through the API may use the spellings xray-core documents.
describe('stream keys in the spelling of the core', () => {
  function load(streamSettings: Record<string, unknown>) {
    return rawInboundToFormValues({ ...vlessRow, streamSettings });
  }
  function save(streamSettings: Record<string, unknown>) {
    const values = InboundFormSchema.parse(load(streamSettings));
    return JSON.parse(formValuesToWirePayload(values).streamSettings);
  }

  it('shows and saves a REALITY target, clock tolerance and fingerprint', () => {
    const reality = {
      network: 'tcp',
      security: 'reality',
      realitySettings: {
        dest: 8443,
        maxTimeDiff: 60000,
        serverNames: ['a.example'],
        privateKey: 'k',
        settings: { publicKey: 'p', fingerprint: 'unsafe' },
      },
    };
    const shown = { target: '8443', maxTimediff: 60000, settings: { fingerprint: 'chrome' } };
    expect(load(reality).streamSettings).toMatchObject({ realitySettings: shown });
    expect(save(reality)).toMatchObject({ realitySettings: shown });
  });

  it('saves a socket block without adding or changing its congestion algorithm', () => {
    const tcp = { network: 'tcp', security: 'none', tcpSettings: {} };
    expect(save({ ...tcp, sockopt: { mark: 255 } }).sockopt).toEqual({ mark: 255 });
    expect(save({ ...tcp, sockopt: { mark: 255, tcpCongestion: 'htcp' } }).sockopt).toEqual({
      mark: 255,
      tcpcongestion: 'htcp',
    });
  });
});

function savedSettings(protocol: string, settings: Record<string, unknown>) {
  const form = rawInboundToFormValues({ port: 1080, protocol, settings });
  return JSON.parse(formValuesToWirePayload(InboundFormSchema.parse(form)).settings);
}

describe('Mixed UDP address', () => {
  it('leaves the key out when the field is blank, the core crashes on an empty one', () => {
    expect(savedSettings('mixed', { auth: 'noauth', udp: true, ip: ' ' })).toEqual({
      auth: 'noauth',
      udp: true,
    });
    expect(savedSettings('mixed', { auth: 'noauth', udp: true })).not.toHaveProperty('ip');
  });

  it('keeps a stored loopback address', () => {
    expect(savedSettings('mixed', { auth: 'noauth', udp: true, ip: '127.0.0.1' }).ip).toBe(
      '127.0.0.1',
    );
  });
});

describe('settings.users, the name upstream examples use', () => {
  const users = [{ user: 'alice', pass: 'secret' }];

  it('keeps the accounts of a pasted HTTP or Mixed config', () => {
    for (const protocol of ['http', 'mixed']) {
      const pasted = InboundFormSchema.parse({ port: 1080, protocol, settings: { users } });
      const saved = JSON.parse(formValuesToWirePayload(pasted).settings);
      expect(saved.accounts).toEqual(users);
      expect(saved).not.toHaveProperty('users');
    }
  });

  it('lets accounts win, as the core does', () => {
    const accounts = [{ user: 'bob', pass: 'other' }];
    expect(savedSettings('http', { accounts, users }).accounts).toEqual(accounts);
  });

  it('shows the clients of an imported VLESS inbound', () => {
    const client = (vlessRow.settings as { clients: { email: string }[] }).clients[0];
    const form = rawInboundToFormValues({
      ...vlessRow,
      settings: { decryption: 'none', users: [client] },
    });
    expect((form.settings as { clients: unknown }).clients).toEqual([client]);
  });
});

describe('the older names of a Tunnel target', () => {
  const old = { address: '10.0.0.1', port: 53, network: 'udp', rewriteAddress: '10.0.0.2' };
  const renamed = { rewriteAddress: '10.0.0.1', rewritePort: 53, allowedNetwork: 'udp' };

  it('shows them in the form and saves them, the old name winning as in the core', () => {
    const form = rawInboundToFormValues({ port: 1080, protocol: 'tunnel', settings: old });
    expect(form.settings).toEqual(renamed);
    const pasted = InboundFormSchema.parse({ port: 1080, protocol: 'tunnel', settings: old });
    expect(JSON.parse(formValuesToWirePayload(pasted).settings)).toMatchObject(renamed);
  });

  it('keeps the new names where an old one is unset', () => {
    const settings = { address: null, port: 0, rewriteAddress: 'a.test', rewritePort: 54 };
    expect(savedSettings('tunnel', settings)).toMatchObject({
      rewriteAddress: 'a.test',
      rewritePort: 54,
    });
  });
});

// No field shows these; an edit of anything else must not take them out of the config.
describe('keys only the core reads', () => {
  const fallbacks = [{ name: 'a', alpn: '', path: '', dest: '/run/a.sock', type: 'unix', xver: 0 }];

  it.each([
    ['vless', { decryption: 'none', flow: 'xtls-rprx-vision', fallbacks }],
    ['trojan', { fallbacks }],
    ['vmess', { default: { level: 2 } }],
    ['shadowsocks', { method: 'aes-256-gcm', password: 'p', level: 2, email: 'a@b' }],
    ['wireguard', { secretKey: 'k', address: ['10.0.0.1'] }],
  ])('stay in the settings of a %s inbound', (protocol, settings) => {
    expect(savedSettings(protocol, settings)).toMatchObject(settings);
  });

  it.each([
    {
      network: 'grpc',
      security: 'tls',
      grpcSettings: {
        idle_timeout: 60,
        health_check_timeout: 20,
        permit_without_stream: true,
        initial_windows_size: 65536,
        user_agent: 'x',
      },
      tlsSettings: {
        useSystemCA: true,
        certificates: [{ certificateFile: '/c.pem', keyFile: '/k.pem' }],
      },
    },
    {
      network: 'tcp',
      security: 'reality',
      tcpSettings: {},
      realitySettings: { target: '/run/web.sock', type: 'unix' },
    },
  ])('stay in a $network stream with $security', (streamSettings) => {
    const row = { ...vlessRow, streamSettings: JSON.stringify(streamSettings) };
    const form = rawInboundToFormValues(row);
    const saved = formValuesToWirePayload(InboundFormSchema.parse(form)).streamSettings;
    expect(JSON.parse(saved)).toMatchObject(streamSettings);
  });
});

// The save writes every schema default into the row, so each has to be what the core does without it.
describe('keys the stored row leaves out', () => {
  it.each(['vless', 'hysteria', 'masque'])(
    'leave the ALPN of a %s inbound to the core',
    (protocol) => {
      const tlsSettings = { certificates: [{ certificateFile: '/c.pem', keyFile: '/k.pem' }] };
      const streamSettings = { network: 'tcp', security: 'tls', tcpSettings: {}, tlsSettings };
      const row = { ...vlessRow, protocol, settings: {}, streamSettings };
      const form = InboundFormSchema.parse(rawInboundToFormValues(row));
      const saved = JSON.parse(formValuesToWirePayload(form).streamSettings);
      expect(saved.tlsSettings.alpn).toEqual([]);
    },
  );

  it.each([
    ['shadowsocks', { method: 'aes-256-gcm', password: 'p' }, { network: 'tcp' }],
    ['tunnel', { rewriteAddress: 'a.test' }, { allowedNetwork: 'tcp' }],
    ['mixed', { udp: true }, { auth: 'noauth' }],
    ['tun', { mtu: 1400 }, { name: '' }],
  ])('keep what the core does in a %s inbound', (protocol, settings, meaning) => {
    expect(savedSettings(protocol, settings)).toMatchObject(meaning);
  });

  // The core turns this on by itself only when there are routes to protect.
  it('do not bind the outbounds of a TUN without routes to an interface', () => {
    expect(savedSettings('tun', {})).not.toHaveProperty('autoOutboundsInterface');
  });

  it('keep what the core does in an mKCP stream and its sockopt', () => {
    const stream = { network: 'kcp', kcpSettings: { mtu: 1200 }, sockopt: { happyEyeballs: {} } };
    const form = rawInboundToFormValues({ ...vlessRow, streamSettings: stream });
    const saved = JSON.parse(formValuesToWirePayload(InboundFormSchema.parse(form)).streamSettings);
    expect(saved.kcpSettings).toMatchObject({ mtu: 1200, tti: 50 });
    expect(saved.sockopt.happyEyeballs).toEqual({ tryDelayMs: 0 });
  });
});

describe('stored sniffing', () => {
  const open = (sniffing: unknown) =>
    rawInboundToFormValues({ ...vlessRow, sniffing: JSON.stringify(sniffing) });
  const saved = (sniffing: unknown) =>
    JSON.parse(formValuesToWirePayload(InboundFormSchema.parse(open(sniffing))).sniffing);

  it('overrides no destination when it is on without a list', () => {
    expect(saved({ enabled: true })).toEqual({ enabled: true, destOverride: [] });
  });

  it('shows the destinations that switching it on stores', () => {
    const form = open({ enabled: false });
    expect(form.sniffing.destOverride).toEqual(['http', 'tls', 'quic', 'fakedns']);
  });

  it('reads the other spellings the core takes', () => {
    const destOverride = ['HTTP', 'ssl', 'fakedns+others', 'fakedns'];
    expect(saved({ enabled: true, destOverride }).destOverride).toEqual(['http', 'tls', 'fakedns']);
    expect(saved({ enabled: true, destOverride: 'http,tls' }).destOverride).toEqual([
      'http',
      'tls',
    ]);
  });

  it('keeps an enabled reverse sniffing of a client without a list as it is', () => {
    const reverse = { tag: 'r', sniffing: { enabled: true } };
    const clients = [{ id: '8c14d6f7-2e3b-4a91-9d24-3f7a6b8c1e02', email: 'a@b', reverse }];
    const settings = savedSettings('vless', { clients, decryption: 'none' });
    expect(settings.clients[0].reverse.sniffing.destOverride).toEqual([]);
  });
});

it.each(['http', 'mixed', 'tunnel'])('keeps the policy level of a %s inbound', (protocol) => {
  expect(savedSettings(protocol, { userLevel: 3 }).userLevel).toBe(3);
  expect(savedSettings(protocol, { userLevel: null })).not.toHaveProperty('userLevel');
});

it('leaves out the TUN rows that were added and never filled in, the core stops on them', () => {
  const settings = {
    gateway: [' 10.0.0.1/16 ', ''],
    dns: [''],
    autoSystemRoutingTable: ['0.0.0.0/0', ' '],
  };
  expect(savedSettings('tun', settings)).toMatchObject({
    gateway: ['10.0.0.1/16'],
    dns: [],
    autoSystemRoutingTable: ['0.0.0.0/0'],
  });
});

// The core needs four numbers or more and divides by the second and fourth only.
it('takes every VLESS testseed the core takes', () => {
  const save = (testseed: number[]) =>
    savedSettings('vless', { clients: [], decryption: 'none', testseed }).testseed;
  expect(save([0, 1, 0, 1, 7])).toEqual([0, 1, 0, 1, 7]);
  expect(() => save([900, 0, 900, 256])).toThrow();
  expect(() => save([900, 500, 900])).toThrow();
});
