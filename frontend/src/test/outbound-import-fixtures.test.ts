/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { formValuesToWirePayload, rawOutboundToFormValues } from '@/lib/xray/outbound-form-adapter';
import { OutboundFormSchema } from '@/schemas/forms/outbound-form';

interface ImportFixture {
  link: string;
  outbound: Record<string, unknown> & { protocol: string; tag: string };
}

// What the server's /panel/api/xray/parseOutboundLink returns for each link, pinned by
// TestParseLinkMatchesImportFixtures in internal/util/link.
const fixtures = Object.fromEntries(
  Object.entries(
    import.meta.glob<ImportFixture>('../../../internal/util/link/testdata/import/*.json', {
      eager: true,
      import: 'default',
    }),
  ).map(([path, fixture]) => [
    path
      .split('/')
      .pop()!
      .replace(/\.json$/, ''),
    fixture,
  ]),
);

function parsed(name: string) {
  const fixture = fixtures[name];
  if (!fixture) throw new Error(`no import fixture ${name}`);
  return structuredClone(fixture.outbound);
}

// What the outbound form saves after a paste of the fixture's link.
function saved(name: string) {
  return formValuesToWirePayload(rawOutboundToFormValues(parsed(name)));
}

/*
 * Fields the form leaves out on purpose. Beyond these, only values xray-core reads as unset
 * ("", false, {}) may go missing: they decode to the same config as an absent key.
 */
const INTENDED_DROPS: Record<string, string[]> = {
  // stream-wire-normalize: packet-up never uses it, and only the server reads it (splithttp/hub.go).
  'vless-xhttp-top-level': ['streamSettings.xhttpSettings.scStreamUpServerSecs'],
  // stream-wire-normalize: stream-up sends no posts, and the buffer is the server's (splithttp/hub.go).
  'vmess-xhttp-full': ['streamSettings.xhttpSettings.scMaxBufferedPosts'],
  // AmneziaWG reads mtu 0 as "pick one" (amneziawg.EffectiveMTU), and the form writes no 0.
  'awg-app-key': ['settings.mtu'],
};

function readsAsUnset(value: unknown) {
  return (
    value === '' ||
    value === false ||
    (value != null &&
      typeof value === 'object' &&
      !Array.isArray(value) &&
      Object.keys(value).length === 0)
  );
}

// Paths whose parsed value the saved outbound lost or changed; keys the form adds are fine.
function lostFields(want: unknown, got: unknown, path = ''): string[] {
  if (Array.isArray(want)) {
    if (!Array.isArray(got) || got.length !== want.length) return [path];
    return want.flatMap((item, i) => lostFields(item, got[i], `${path}[${i}]`));
  }
  if (want != null && typeof want === 'object') {
    if (got == null || typeof got !== 'object' || Array.isArray(got)) return [path];
    return Object.entries(want).flatMap(([key, value]) => {
      const sub = path ? `${path}.${key}` : key;
      const next = (got as Record<string, unknown>)[key];
      if (next === undefined && readsAsUnset(value)) return [];
      return lostFields(value, next, sub);
    });
  }
  return Object.is(want, got) ? [] : [path];
}

describe('outbound form import of server-parsed links', () => {
  it('finds the fixtures', () => {
    expect(Object.keys(fixtures).length).toBeGreaterThan(30);
    for (const name of Object.keys(INTENDED_DROPS)) expect(fixtures).toHaveProperty([name]);
  });

  it.each(Object.keys(fixtures))('%s fills a valid form', (name) => {
    const form = rawOutboundToFormValues(parsed(name));
    const result = OutboundFormSchema.safeParse(form);
    expect(result.error?.issues ?? []).toEqual([]);
  });

  it.each(Object.keys(fixtures))('%s saves every field the server parsed', (name) => {
    expect(lostFields(parsed(name), saved(name))).toEqual(INTENDED_DROPS[name] ?? []);
  });

  it('keeps the WireGuard keys as typed, "+" and "/" included', () => {
    expect(saved('wg-full').settings).toMatchObject({
      secretKey: '+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/s=',
      address: ['10.0.0.2/32', 'fd00::2/128'],
      mtu: 1420,
      reserved: [1, 2, 3],
      peers: [{ publicKey: 'sPub+key/xyz=', preSharedKey: 'psk+/=', keepAlive: 25 }],
    });
  });

  it('keeps a WireGuard finalmask as the only stream setting', () => {
    expect(saved('wg-fm').streamSettings).toEqual({
      finalmask: (parsed('wg-fm').streamSettings as { finalmask: unknown }).finalmask,
    });
  });

  it('saves the AmneziaWG values a key leaves out as 0, not as the form defaults', () => {
    const settings = saved('awg-app-key').settings as Record<string, unknown>;
    expect(settings).toMatchObject({
      jc: 0,
      jmin: 0,
      jmax: 0,
      s1: 0,
      s2: 0,
      s3: 0,
      s4: 0,
      randomTrailers: false,
      disableCookies: false,
    });
    expect(settings.mtu).toBeUndefined();
    expect(saved('awg-plain-conf').settings).toMatchObject({
      mtu: 1376,
      s3: 5,
      s4: 6,
      h1: '100-200',
      i1: '<b 0xabc>',
    });
  });

  it('saves XHTTP placements and maps the legacy session names', () => {
    expect(saved('vless-xhttp-top-level').streamSettings).toMatchObject({
      xhttpSettings: {
        mode: 'packet-up',
        xPaddingObfsMode: true,
        xPaddingPlacement: 'header',
        sessionIDPlacement: 'path',
        seqPlacement: 'query',
        uplinkDataPlacement: 'body',
        uplinkHTTPMethod: 'PUT',
        scMaxBufferedPosts: 30,
        serverMaxHeaderBytes: 8192,
        noSSEHeader: true,
      },
    });
    const legacy = saved('vless-xhttp-legacy-params').streamSettings as {
      xhttpSettings: Record<string, unknown>;
    };
    expect(legacy.xhttpSettings).toMatchObject({
      sessionIDPlacement: 'cookie',
      sessionIDKey: 'old',
    });
    expect(legacy.xhttpSettings).not.toHaveProperty('sessionPlacement');
    expect(legacy.xhttpSettings).not.toHaveProperty('sessionKey');
  });

  it('saves REALITY and pinned TLS settings', () => {
    expect(saved('vless-reality-vision')).toMatchObject({
      settings: { flow: 'xtls-rprx-vision' },
      streamSettings: {
        realitySettings: {
          publicKey: 'PUBKEY',
          fingerprint: 'chrome',
          serverName: 'r.example.com',
          shortId: 'ab12',
          spiderX: '/x',
          mldsa65Verify: 'MLDSA',
        },
      },
    });
    expect(saved('trojan-grpc-pinned-ech').streamSettings).toMatchObject({
      grpcSettings: { serviceName: 'svc' },
      tlsSettings: { alpn: ['h2'], echConfigList: 'AEX+ech', pinnedPeerCertSha256: 'ab:cd' },
    });
  });

  it('saves a tcp HTTP header without a host as path "/" and no Host', () => {
    expect(saved('vless-tcp-http').streamSettings).toMatchObject({
      tcpSettings: {
        header: {
          type: 'http',
          request: {
            path: ['/a', '/b'],
            headers: { Host: ['a.example.com', 'b.example.com'] },
          },
        },
      },
    });
    const empty = saved('vmess-tcp-http-empty').streamSettings as {
      tcpSettings: { header: { request: { path: string[]; headers?: object } } };
    };
    expect(empty.tcpSettings.header.request.path).toEqual(['/']);
    expect(empty.tcpSettings.header.request.headers ?? {}).not.toHaveProperty('Host');
  });
});
