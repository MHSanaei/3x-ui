/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { xhttpUplinkMethods } from '@/schemas/protocols/stream/xhttp';
import { NetworkSettingsSchema } from '@/schemas/protocols';

const streamFixtures = import.meta.glob<unknown>('./golden/fixtures/stream/*.json', {
  eager: true,
  import: 'default',
});

function fixtureName(path: string): string {
  const file = path.split('/').pop() ?? path;
  return file.replace(/\.json$/, '');
}

describe('NetworkSettingsSchema fixtures', () => {
  const entries = Object.entries(streamFixtures).sort(([a], [b]) => a.localeCompare(b));
  expect(
    entries.length,
    'expected at least one fixture under golden/fixtures/stream',
  ).toBeGreaterThan(0);

  for (const [path, raw] of entries) {
    it(`parses ${fixtureName(path)} byte-stably`, () => {
      const parsed = NetworkSettingsSchema.parse(raw);
      expect(parsed).toMatchSnapshot();
    });
  }
});

describe('NetworkSettingsSchema method alias', () => {
  it('folds xray-core v26.7.11 method alias back into network', () => {
    const parsed = NetworkSettingsSchema.parse({ method: 'ws', wsSettings: {} });
    expect((parsed as { network?: string }).network).toBe('ws');
    expect((parsed as Record<string, unknown>).method).toBeUndefined();
  });

  it('prefers method over network when both are present', () => {
    const parsed = NetworkSettingsSchema.parse({
      method: 'grpc',
      network: 'tcp',
      grpcSettings: {},
    });
    expect((parsed as { network?: string }).network).toBe('grpc');
  });
});

// The core's own names for a transport; a config written for it uses them instead of the panel's.
describe('NetworkSettingsSchema core transport names', () => {
  const parse = (stream: unknown) => NetworkSettingsSchema.parse(stream) as Record<string, unknown>;

  it('reads raw and rawSettings as the panel tcp transport', () => {
    const parsed = parse({ method: 'RAW', rawSettings: { acceptProxyProtocol: true } });
    expect(parsed).toEqual({ network: 'tcp', tcpSettings: { acceptProxyProtocol: true } });
  });

  it('reads splithttp and splithttpSettings as xhttp', () => {
    const parsed = parse({ network: 'splithttp', splithttpSettings: { path: '/up' } });
    expect(parsed.network).toBe('xhttp');
    expect(parsed.xhttpSettings).toMatchObject({ path: '/up' });
  });

  it('reads mkcp and websocket as kcp and ws', () => {
    expect(parse({ network: 'mkcp', kcpSettings: { tti: 30 } })).toMatchObject({
      network: 'kcp',
      kcpSettings: { tti: 30 },
    });
    expect(parse({ network: 'websocket', wsSettings: { path: '/ws' } })).toMatchObject({
      network: 'ws',
      wsSettings: { path: '/ws' },
    });
  });

  // infra/conf StreamConfig.Build: rawSettings replaces tcpSettings, xhttpSettings replaces splithttpSettings.
  it('lets the same block win as the core when both spellings are present', () => {
    expect(
      parse({
        network: 'tcp',
        tcpSettings: { acceptProxyProtocol: false },
        rawSettings: { acceptProxyProtocol: true },
      }).tcpSettings,
    ).toEqual({ acceptProxyProtocol: true });
    expect(
      parse({
        network: 'xhttp',
        xhttpSettings: { path: '/new' },
        splithttpSettings: { path: '/old' },
      }).xhttpSettings,
    ).toMatchObject({ path: '/new' });
  });
});

// xray-core 26.10.17 (#7182) renamed the XDRIVE service, reading "Google Drive" only as an alias.
// XDRIVE's and MASQUE's xmux are client keys a JSON subscription hands on from the inbound.
describe('NetworkSettingsSchema xray-core 26.10.21 keys', () => {
  it('folds the "Google Drive" service into google-drive', () => {
    const parsed = NetworkSettingsSchema.parse({
      network: 'xdrive',
      xdriveSettings: { service: 'Google Drive', remoteFolder: 'f', secrets: ['a', 'b', 'c'] },
    }) as { xdriveSettings: { service: string } };
    expect(parsed.xdriveSettings.service).toBe('google-drive');
  });

  // xray-core 26.10.31 (#7231): the "s3" service reads its storage from an "s3" object.
  it('keeps the XDRIVE s3 service and its storage', () => {
    const s3 = { endpoint: 'https://s3.example', region: 'r', bucket: 'b', pathStyle: false };
    const parsed = NetworkSettingsSchema.parse({
      network: 'xdrive',
      xdriveSettings: { service: 's3', remoteFolder: 'x', secrets: ['AKID', 'SECRET'], s3 },
    }) as { xdriveSettings: { service: string; s3?: unknown } };
    expect(parsed.xdriveSettings.service).toBe('s3');
    expect(parsed.xdriveSettings.s3).toEqual(s3);
  });

  it('keeps the XDRIVE and MASQUE xmux', () => {
    const xmux = { maxConnections: 2, hMaxReusableSecs: '1800-3000' };
    const xdrive = NetworkSettingsSchema.parse({
      network: 'xdrive',
      xdriveSettings: { service: 'local', remoteFolder: '/srv/drive', xmux },
    }) as { xdriveSettings: { xmux?: unknown } };
    const masque = NetworkSettingsSchema.parse({
      network: 'masque',
      masqueSettings: { host: 'masque.example.com', xmux },
    }) as { masqueSettings: { xmux?: unknown } };
    expect(xdrive.xdriveSettings.xmux).toEqual(xmux);
    expect(masque.masqueSettings.xmux).toEqual(xmux);
  });
});

it('offers HEAD only for discrete packet uploads', () => {
  for (const mode of ['packet-up', 'stream-up', 'auto', 'stream-one']) {
    expect(xhttpUplinkMethods(mode).find(({ value }) => value === 'HEAD')?.disabled).toBe(
      mode !== 'packet-up',
    );
  }
});
