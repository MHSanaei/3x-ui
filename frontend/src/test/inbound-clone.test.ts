import { describe, expect, it } from 'vitest';

import { buildClonePayload, pickClonePort } from '@/lib/xray/inbound-clone';
import { DBInbound } from '@/models/dbinbound';
import { AmneziawgInboundSettingsSchema } from '@/schemas/protocols/inbound/amneziawg';
import { HttpInboundSettingsSchema } from '@/schemas/protocols/inbound/http';
import { MixedInboundSettingsSchema } from '@/schemas/protocols/inbound/mixed';
import { ShadowsocksInboundSettingsSchema } from '@/schemas/protocols/inbound/shadowsocks';
import { WireguardInboundSettingsSchema } from '@/schemas/protocols/inbound/wireguard';
import { RandomUtil, Wireguard } from '@/utils';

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

  it('gives an AmneziaWG clone a fresh key pair and fingerprint and keeps its profile', () => {
    const sourcePair = Wireguard.generateKeypair();
    // Values outside every generator range, so a copied field cannot pass by chance.
    const sourceFingerprint = {
      jc: 120,
      jmin: 1,
      jmax: 2,
      s1: 1,
      s2: 2,
      s3: 3,
      s4: 4,
      h1: '100-800',
      h2: '1000-2000',
      h3: '3000-4000',
      h4: '5000-6000',
      headerProtectionKey: 'source-key',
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

    const { server } = AmneziawgInboundSettingsSchema.parse(clonedSettings(source));

    expect(server.privateKey).not.toBe(sourcePair.privateKey);
    expect(server.publicKey).toBe(Wireguard.generateKeypair(server.privateKey).publicKey);
    for (const [field, sourceValue] of Object.entries(sourceFingerprint)) {
      expect(server[field as keyof typeof server], field).not.toEqual(sourceValue);
    }
    for (const h of [server.h1, server.h2, server.h3, server.h4]) expect(h).toMatch(/^\d+$/);
    expect(server).toMatchObject({ ...network, ...sourceProfile });
  });

  it('keeps a vanilla AmneziaWG profile vanilla so plain WireGuard clients still connect', () => {
    // A blank Hn is rendered as n, WireGuard's own message type, so both spellings are vanilla.
    const vanilla = {
      jc: 0,
      jmin: 10,
      jmax: 50,
      s1: 0,
      s2: 0,
      s3: 0,
      s4: 0,
      h1: '',
      h2: '2',
      h3: '',
      h4: '4',
      headerProtectionKey: '',
    };
    const sourcePair = Wireguard.generateKeypair();
    const source = inboundOf('amneziawg', { server: { ...sourcePair, ...vanilla }, clients: [] });

    const { server } = AmneziawgInboundSettingsSchema.parse(clonedSettings(source));

    expect(server.privateKey).not.toBe(sourcePair.privateKey);
    expect(server).toMatchObject(vanilla);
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

    const { server } = AmneziawgInboundSettingsSchema.parse(clonedSettings(source));

    expect(server).toMatchObject(turnedOff);
    expect(server.jc).not.toBe(120);
    expect(server.jmin).not.toBe(1);
    expect(server.jmax).not.toBe(2);
    expect(server.h1).toMatch(/^\d+$/);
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
      ivCheck: true,
    });

    const settings = ShadowsocksInboundSettingsSchema.parse(clonedSettings(source));

    expect(settings.password).not.toBe(sourcePassword);
    expect(decodedLength(settings.password)).toBe(16);
    expect(settings).toMatchObject({ method, network: 'tcp', ivCheck: true, clients: [] });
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

  it('gives a Reality clone fresh short IDs and keeps its key pair and target', () => {
    const realitySettings = {
      show: false,
      target: 'www.example.com:443',
      serverNames: ['www.example.com'],
      privateKey: 'source-private-key',
      // Upper case: the generator emits lower-case hex, so no fresh ID can repeat these.
      shortIds: ['AB', '0123456789ABCDEF'],
      settings: { publicKey: 'source-public-key', fingerprint: 'chrome', spiderX: '/x' },
    };
    const source = inboundOf(
      'vless',
      { clients: [], decryption: 'none' },
      { network: 'tcp', security: 'reality', realitySettings },
    );

    const stream = JSON.parse(buildClonePayload(source, 23456, null).streamSettings);

    const shortIds: string[] = stream.realitySettings.shortIds;
    expect(shortIds.length).toBeGreaterThan(0);
    for (const id of shortIds) {
      expect(id).toMatch(/^(?:[0-9a-f]{2}){1,8}$/);
      expect(realitySettings.shortIds).not.toContain(id);
    }
    expect(stream).toEqual({
      network: 'tcp',
      security: 'reality',
      realitySettings: { ...realitySettings, shortIds },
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
