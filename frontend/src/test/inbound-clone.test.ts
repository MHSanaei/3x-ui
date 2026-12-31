import { afterEach, describe, expect, it, vi } from 'vitest';

import { type AwgObfuscation, generateAwgObfuscation } from '@/lib/xray/amneziawg-obfuscation';
import { buildClonePayload, pickClonePort } from '@/lib/xray/inbound-clone';
import { rawInboundToFormValues } from '@/lib/xray/inbound-form-adapter';
import { DBInbound } from '@/models/dbinbound';
import { AmneziawgInboundSettingsSchema } from '@/schemas/protocols/inbound/amneziawg';
import { HttpInboundSettingsSchema } from '@/schemas/protocols/inbound/http';
import { MixedInboundSettingsSchema } from '@/schemas/protocols/inbound/mixed';
import { ShadowsocksInboundSettingsSchema } from '@/schemas/protocols/inbound/shadowsocks';
import { WireguardInboundSettingsSchema } from '@/schemas/protocols/inbound/wireguard';
import { RandomUtil, Wireguard } from '@/utils';

vi.mock('@/lib/xray/amneziawg-obfuscation', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/lib/xray/amneziawg-obfuscation')>();
  return { ...actual, generateAwgObfuscation: vi.fn(actual.generateAwgObfuscation) };
});

afterEach(() => {
  vi.restoreAllMocks();
});

// What the mocked generator hands the clone: valid, and different from every stored profile below.
const GENERATED: AwgObfuscation = {
  jc: 5,
  jmin: 60,
  jmax: 220,
  s1: 70,
  s2: 90,
  s3: 30,
  s4: 20,
  h1: '400000000',
  h2: '900000000',
  h3: '1400000000',
  h4: '1900000000',
  i1: '<r 64>',
  i2: '',
  i3: '',
  i4: '',
  i5: '',
  headerProtectionKey: btoa(String.fromCharCode(...new Uint8Array(32).fill(7))),
  contentPaddingAddition: '16-32',
  rekeyAfterTime: '110-130',
  rekeyTimeout: '4-6',
  rejectAfterTime: '170-190',
  keepaliveTimeout: '9-11',
  maxHandshakeAttempts: '18-22',
  randomTrailers: true,
  disableCookies: true,
};

function generateOnce(overrides: Partial<AwgObfuscation> = {}) {
  vi.mocked(generateAwgObfuscation).mockReturnValueOnce({ ...GENERATED, ...overrides });
}

function sourceInbound() {
  return new DBInbound({
    id: 7,
    port: 443,
    listen: '0.0.0.0',
    protocol: 'vless',
    remark: 'edge',
    enable: true,
    settings: JSON.stringify({
      clients: [{ id: 'uuid-1', email: 'a@test', flow: 'xtls-rprx-vision' }],
      decryption: 'none',
    }),
    streamSettings: {
      network: 'tcp',
      security: 'reality',
      realitySettings: { dest: 'www.lovelive-anime.jp:443' },
    },
    sniffing: { enabled: true },
    nodeId: 2,
    shareAddrStrategy: 'node',
    shareAddr: '',
  });
}

describe('buildClonePayload', () => {
  it('omits nodeId for a local-panel target so the row stays panel-local', () => {
    const payload = buildClonePayload(sourceInbound(), 23456, null);
    expect(payload).not.toHaveProperty('nodeId');
  });

  it('carries nodeId for a node target', () => {
    const payload = buildClonePayload(sourceInbound(), 23456, 5);
    expect(payload.nodeId).toBe(5);
  });

  it('stages the clone disabled with cleared clients, fresh port, and no tag', () => {
    const payload = buildClonePayload(sourceInbound(), 23456, 3);
    expect(payload.enable).toBe(false);
    expect(payload.port).toBe(23456);
    expect(payload.listen).toBe('');
    expect(payload).not.toHaveProperty('tag');
    expect(payload.remark).toBe('edge (clone)');

    const settings = JSON.parse(payload.settings);
    // Clients are dropped (emails are unique panel-wide, UUIDs must not
    // repeat across nodes) while the rest of the settings survive verbatim.
    expect(settings.clients).toEqual([]);
    expect(settings.decryption).toBe('none');
  });

  it('stringifies object-shaped streamSettings and sniffing from hydrated rows', () => {
    const payload = buildClonePayload(sourceInbound(), 23456, null);
    expect(JSON.parse(payload.streamSettings)).toEqual({
      network: 'tcp',
      security: 'reality',
      realitySettings: { dest: 'www.lovelive-anime.jp:443' },
    });
    expect(JSON.parse(payload.sniffing)).toEqual({ enabled: true });
  });

  // Without them a clone of a hidden inbound showed up in subscriptions once it was enabled.
  it('keeps the subscription and traffic-reset options of its source', () => {
    const options = {
      subSortIndex: 7,
      excludeFromSub: true,
      disableFlow: true,
      trafficReset: 'monthly',
      trafficResetDay: 15,
      preserveClientTraffic: true,
    };
    const source = Object.assign(sourceInbound(), options, { up: 5, down: 6, total: 7 });
    expect(buildClonePayload(source, 23456, null)).toMatchObject({
      ...options,
      up: 0,
      down: 0,
      total: 0,
    });
  });

  it('survives malformed settings JSON with an empty client list fallback', () => {
    const broken = sourceInbound();
    broken.settings = '{not json';
    const payload = buildClonePayload(broken, 23456, null);
    expect(JSON.parse(payload.settings)).toEqual({ clients: [] });
  });
});

function inboundOf(
  protocol: string,
  settings: Record<string, unknown>,
  streamSettings: Record<string, unknown> = {},
) {
  return new DBInbound({
    id: 9,
    port: 51820,
    protocol,
    remark: protocol,
    enable: true,
    settings: JSON.stringify(settings),
    streamSettings,
    sniffing: {},
  });
}

function clonedSettings(source: DBInbound) {
  return JSON.parse(buildClonePayload(source, 23456, null).settings);
}

function decodedLength(base64: string): number {
  return atob(base64).length;
}

describe('buildClonePayload protocol credentials', () => {
  it('gives a WireGuard clone its own server key and keeps the tunnel settings', () => {
    const sourceKey = Wireguard.generateKeypair().privateKey;
    const source = inboundOf('wireguard', {
      mtu: 1380,
      secretKey: sourceKey,
      clients: [{ email: 'peer@test', publicKey: 'cGVlcg==' }],
      subnetIp: '10.9.0.0',
      subnetCidr: 24,
      clientAllowedIPs: '10.0.0.0/8',
    });

    const settings = WireguardInboundSettingsSchema.parse(clonedSettings(source));

    expect(settings.secretKey).not.toBe(sourceKey);
    expect(decodedLength(settings.secretKey)).toBe(32);
    expect(settings).toMatchObject({
      mtu: 1380,
      subnetIp: '10.9.0.0',
      subnetCidr: 24,
      clientAllowedIPs: '10.0.0.0/8',
      clients: [],
    });
  });

  // The backend prefers a stored public key to the one it derives from secretKey.
  it("drops a stored WireGuard public key so the clone's own one is derived", () => {
    const sourcePair = Wireguard.generateKeypair();
    const source = inboundOf('wireguard', {
      secretKey: sourcePair.privateKey,
      publicKey: sourcePair.publicKey,
      pubKey: sourcePair.publicKey,
    });

    const settings = clonedSettings(source);

    expect(settings.secretKey).not.toBe(sourcePair.privateKey);
    expect(settings).not.toHaveProperty('publicKey');
    expect(settings).not.toHaveProperty('pubKey');
  });

  it('gives an AmneziaWG clone a fresh key pair and fingerprint and keeps its profile', () => {
    const sourcePair = Wireguard.generateKeypair();
    // A stored profile the backend accepts: header protection needs S1-S4 >= 12.
    const sourceFingerprint = {
      jc: 4,
      jmin: 50,
      jmax: 200,
      s1: 40,
      s2: 60,
      s3: 20,
      s4: 16,
      h1: '100-800',
      h2: '1000-2000',
      h3: '3000-4000',
      h4: '5000-6000',
      headerProtectionKey: btoa(String.fromCharCode(...new Uint8Array(32).fill(1))),
    };
    // Signature packets, padding, timing and switches an operator tunes for mimicry or
    // client compatibility.
    const sourceProfile = {
      i1: '<b 0xdeadbeef>',
      i2: '<b 0x01>',
      i3: '<b 0x02>',
      i4: '<b 0x03>',
      i5: '<b 0x04>',
      contentPaddingAddition: '1-2',
      rekeyAfterTime: '90-95',
      rekeyTimeout: '2-3',
      rejectAfterTime: '200-210',
      keepaliveTimeout: '7-8',
      maxHandshakeAttempts: '10-11',
      randomTrailers: false,
      disableCookies: false,
    };
    const network = {
      subnetIp: '10.20.0.0',
      subnetCidr: 22,
      mtu: 1360,
      primaryDns: '1.1.1.1',
      secondaryDns: '9.9.9.9',
      clientAllowedIPs: '10.0.0.0/8',
      externalInterface: 'eth1',
      kernelMode: true,
    };
    const source = inboundOf('amneziawg', {
      server: { ...sourcePair, ...network, ...sourceFingerprint, ...sourceProfile },
      clients: [{ email: 'peer@test' }],
    });
    generateOnce();

    const { server } = AmneziawgInboundSettingsSchema.parse(clonedSettings(source));

    expect(server.privateKey).not.toBe(sourcePair.privateKey);
    expect(server.publicKey).toBe(Wireguard.generateKeypair(server.privateKey).publicKey);
    const fields = Object.keys(sourceFingerprint) as (keyof typeof sourceFingerprint)[];
    expect(server).toMatchObject(Object.fromEntries(fields.map((f) => [f, GENERATED[f]])));
    expect(server).toMatchObject({ ...network, ...sourceProfile });
  });

  // The backend reads each of these as Hn = n, WireGuard's own message type, so all are vanilla.
  it.each([
    ['blank or plain', { h1: '', h2: '2', h3: '', h4: '4' }],
    ['leading zeros', { h1: '01', h2: '002', h3: '0003', h4: '04' }],
    ['singleton ranges', { h1: '1-1', h2: '02-002', h3: '3-03', h4: '004-4' }],
    // Rows saved before the backend canonicalised ranges may still hold spaces.
    ['spaced', { h1: ' 1 ', h2: '2 - 2', h3: ' 03-3', h4: '4 -04' }],
  ])('keeps a vanilla AmneziaWG profile vanilla with headers spelled %s', (_, headers) => {
    const offFields = {
      jc: 0,
      jmin: 10,
      jmax: 50,
      s1: 0,
      s2: 0,
      s3: 0,
      s4: 0,
      headerProtectionKey: '',
    };
    const options = { mtu: 1360, i1: '<b 0xdeadbeef>', rekeyAfterTime: '90-95', kernelMode: true };
    const sourcePair = Wireguard.generateKeypair();
    const source = inboundOf('amneziawg', {
      server: { ...sourcePair, ...offFields, ...headers, ...options },
      clients: [{ email: 'peer@test' }],
    });

    const payload = buildClonePayload(source, 23456, null);
    const settings = JSON.parse(payload.settings);

    expect(payload.enable).toBe(false);
    expect(settings.clients).toEqual([]);
    expect(settings.server.privateKey).not.toBe(sourcePair.privateKey);
    expect(settings.server).toMatchObject({ ...offFields, ...headers, ...options });
  });

  it.each(['0-1', '011'])('renews an AmneziaWG H1 of %s, which is not WireGuard type 1', (h1) => {
    const source = inboundOf('amneziawg', {
      server: { ...Wireguard.generateKeypair(), s1: 0, s2: 0, h1, h2: '', h3: '', h4: '' },
      clients: [],
    });
    generateOnce();

    const { server } = AmneziawgInboundSettingsSchema.parse(clonedSettings(source));

    expect(server).toMatchObject({ h1: GENERATED.h1, h2: '', h3: '', h4: '' });
  });

  it('renews only the AmneziaWG obfuscation a partial profile turns on', () => {
    const turnedOff = {
      s1: 0,
      s2: 0,
      s3: 0,
      s4: 0,
      h2: '2',
      h3: '',
      h4: '4',
      headerProtectionKey: '',
    };
    const source = inboundOf('amneziawg', {
      server: {
        ...Wireguard.generateKeypair(),
        ...turnedOff,
        jc: 120,
        jmin: 1,
        jmax: 2,
        h1: '100-800',
      },
      clients: [],
    });
    generateOnce();

    const { server } = AmneziawgInboundSettingsSchema.parse(clonedSettings(source));

    expect(server).toMatchObject({
      ...turnedOff,
      jc: GENERATED.jc,
      jmin: GENERATED.jmin,
      jmax: GENERATED.jmax,
      h1: GENERATED.h1,
    });
  });

  it.each([
    ['S1 only', { s1: 40, s2: 0 }, {}, { s1: GENERATED.s1, s2: 0 }],
    ['S2 only', { s1: 0, s2: 100 }, {}, { s1: 0, s2: GENERATED.s2 }],
    // A fresh S2 of 56 would meet S1 + 56 == S2, which the backend refuses.
    ['S2 only, colliding', { s1: 0, s2: 100 }, { s2: 56 }, { s1: 0, s2: 100 }],
  ])('keeps the off side of an AmneziaWG %s profile off', (_, sizes, generated, expected) => {
    const source = inboundOf('amneziawg', {
      server: { ...Wireguard.generateKeypair(), s3: 0, s4: 0, headerProtectionKey: '', ...sizes },
      clients: [],
    });
    generateOnce(generated);

    const { server } = AmneziawgInboundSettingsSchema.parse(clonedSettings(source));

    expect(server).toMatchObject({ s3: 0, s4: 0, headerProtectionKey: '', ...expected });
  });

  // A 3.1 draw would give an older-client profile values its clients cannot read (#6557).
  it.each([
    // The 1.0 preset saves S3 and S4 as 0; left out, the schema would default them on.
    ['1.0', { jc: 4, jmin: 50, jmax: 200, s1: 40, s2: 60, s3: 0, s4: 0, h1: '100', h2: '200' }],
    ['2.0', { s1: 40, s2: 60, s3: 20, s4: 16, h1: '100-800', h2: '1000-2000' }],
    ['3.1', { s1: 40, s2: 60, headerProtectionKey: GENERATED.headerProtectionKey }],
  ])(
    'renews an AmneziaWG %s profile from the generator for that client version',
    (version, fields) => {
      const source = inboundOf('amneziawg', {
        server: { ...Wireguard.generateKeypair(), ...fields },
        clients: [],
      });

      clonedSettings(source);

      expect(generateAwgObfuscation).toHaveBeenLastCalledWith(version);
    },
  );

  // S3 alone makes this a 2.0 profile, so the clone takes H ranges; S4 stays 0 (#6330).
  it('keeps the handshakes of a 2.0 clone with S4 off off the transport grid of S4 = 0', () => {
    const fields = { s1: 40, s2: 60, s3: 20, s4: 0, h1: '100', h2: '200', h3: '300', h4: '400' };
    const source = inboundOf('amneziawg', {
      server: { ...Wireguard.generateKeypair(), ...fields },
      clients: [],
    });
    const onGrid: string[] = [];
    for (let i = 0; i < 200; i++) {
      const { server } = AmneziawgInboundSettingsSchema.parse(clonedSettings(source));
      expect(server.s4).toBe(0);
      expect(server.h1).toContain('-');
      const lengths = [server.s1 + 148, server.s2 + 92, server.s3 + 64];
      if (lengths.some((n) => (n - 32) % 16 === 0))
        onGrid.push(`${server.s1}/${server.s2}/${server.s3}`);
    }
    expect(onGrid).toEqual([]);
  });

  it('leaves an AmneziaWG row without a server block for the backend to default', () => {
    const settings = clonedSettings(inboundOf('amneziawg', { clients: [] }));
    expect(settings).toEqual({ clients: [] });
  });

  it('gives a Shadowsocks clone a fresh password sized for its method', () => {
    const method = '2022-blake3-aes-128-gcm';
    const sourcePassword = RandomUtil.randomShadowsocksPassword(method);
    const source = inboundOf('shadowsocks', {
      method,
      password: sourcePassword,
      network: 'tcp',
      clients: [{ email: 'a@test', password: RandomUtil.randomShadowsocksPassword(method) }],
    });

    const settings = ShadowsocksInboundSettingsSchema.parse(clonedSettings(source));

    expect(settings.password).not.toBe(sourcePassword);
    expect(decodedLength(settings.password)).toBe(16);
    expect(settings).toMatchObject({ method, network: 'tcp', clients: [] });
  });

  it.each([
    ['http', HttpInboundSettingsSchema, { allowTransparent: true }],
    ['mixed', MixedInboundSettingsSchema, { auth: 'password', udp: true, ip: '10.0.0.1' }],
  ] as const)('replaces every %s account with fresh credentials', (protocol, schema, rest) => {
    const sourceAccounts = [
      { user: 'alice', pass: 'alice-pass' },
      { user: 'bob', pass: 'bob-pass' },
    ];
    const source = inboundOf(protocol, { accounts: sourceAccounts, ...rest });

    const settings = schema.parse(clonedSettings(source));

    const accounts = settings.accounts ?? [];
    expect(accounts).toHaveLength(2);
    const sourceValues = sourceAccounts.flatMap((a) => [a.user, a.pass]);
    const clonedValues = accounts.flatMap((a) => [a.user, a.pass]);
    expect(new Set([...sourceValues, ...clonedValues]).size).toBe(8);
    expect(settings).toMatchObject(rest);
  });

  it('keeps a no-auth Mixed clone without accounts', () => {
    const source = inboundOf('mixed', { auth: 'noauth', udp: false, ip: '127.0.0.1' });
    expect(clonedSettings(source)).toEqual({
      auth: 'noauth',
      udp: false,
      ip: '127.0.0.1',
      clients: [],
    });
  });

  it('keeps a no-auth Mixed clone no-auth and renews the accounts it stores', () => {
    // Imported or legacy rows can carry accounts under noauth; they apply once auth is switched.
    const sourceAccounts = [{ user: 'alice', pass: 'alice-pass' }];
    const source = inboundOf('mixed', { auth: 'noauth', accounts: sourceAccounts, udp: false });

    const settings = MixedInboundSettingsSchema.parse(clonedSettings(source));

    expect(settings.auth).toBe('noauth');
    expect(settings.accounts).toHaveLength(1);
    expect(settings.accounts).not.toContainEqual(expect.objectContaining({ user: 'alice' }));
    expect(settings.accounts).not.toContainEqual(expect.objectContaining({ pass: 'alice-pass' }));
  });

  it('gives a Reality clone the generator short IDs and keeps its key pair and target', () => {
    const realitySettings = {
      show: false,
      target: 'www.example.com:443',
      serverNames: ['www.example.com'],
      privateKey: 'source-private-key',
      shortIds: ['ab', '0123456789abcdef'],
      settings: { publicKey: 'source-public-key', fingerprint: 'chrome', spiderX: '/x' },
    };
    const source = inboundOf(
      'vless',
      { clients: [], decryption: 'none' },
      { network: 'tcp', security: 'reality', realitySettings },
    );
    const generated = ['c0', 'c0ffee', '0011223344556677'];
    vi.spyOn(RandomUtil, 'randomShortIds').mockReturnValueOnce(generated);

    const stream = JSON.parse(buildClonePayload(source, 23456, null).streamSettings);

    expect(stream).toEqual({
      network: 'tcp',
      security: 'reality',
      realitySettings: { ...realitySettings, shortIds: generated },
    });
  });

  it('never mutates the source inbound', () => {
    const settings = {
      server: { ...Wireguard.generateKeypair(), subnetIp: '10.8.1.0', jc: 5, h1: '1' },
      clients: [{ email: 'peer@test' }],
    };
    const streamSettings = {
      network: 'tcp',
      security: 'reality',
      realitySettings: { privateKey: 'k', shortIds: ['ab'] },
    };
    const source = new DBInbound({
      protocol: 'amneziawg',
      remark: 'awg',
      settings: structuredClone(settings),
      streamSettings: structuredClone(streamSettings),
    });

    buildClonePayload(source, 23456, null);

    expect(source.settings).toEqual(settings);
    expect(source.streamSettings).toEqual(streamSettings);
  });

  it('gives each clone target its own credentials', () => {
    const source = inboundOf(
      'wireguard',
      { secretKey: Wireguard.generateKeypair().privateKey },
      { security: 'reality', realitySettings: { shortIds: ['ab'] } },
    );

    const first = buildClonePayload(source, 23456, 1);
    const second = buildClonePayload(source, 23457, 2);

    expect(JSON.parse(first.settings).secretKey).not.toBe(JSON.parse(second.settings).secretKey);
    expect(JSON.parse(first.streamSettings).realitySettings.shortIds).not.toEqual(
      JSON.parse(second.streamSettings).realitySettings.shortIds,
    );
  });
});

describe('pickClonePort', () => {
  it('never returns a port already bound on the target', () => {
    const used = new Set<number>();
    for (let p = 10000; p <= 60000; p++) if (p !== 23456) used.add(p);
    expect(pickClonePort(used)).toBe(23456);
  });

  it('stops probing when the range looks exhausted instead of spinning', () => {
    const used = new Set<number>();
    for (let p = 10000; p <= 60000; p++) used.add(p);
    const port = pickClonePort(used);
    expect(port).toBeGreaterThanOrEqual(10000);
    expect(port).toBeLessThanOrEqual(60000);
  });
});

// The list hands both the same nested object, so what the form added to it was stored by the clone.
it('clones an inbound as it is stored after its edit form was open', () => {
  const streamSettings = {
    network: 'xhttp',
    security: 'tls',
    xhttpSettings: { path: '/a', xmux: { maxConnections: 3 } },
    tlsSettings: { certificates: [{ certificateFile: '/c.pem', keyFile: '/k.pem' }] },
  };
  const stored = JSON.stringify(streamSettings);
  const row = new DBInbound({ protocol: 'vless', port: 443, settings: {}, streamSettings });
  rawInboundToFormValues(row);
  expect(JSON.parse(buildClonePayload(row, 444, null).streamSettings)).toEqual(JSON.parse(stored));
});
