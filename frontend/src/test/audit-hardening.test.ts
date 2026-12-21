import { afterEach, describe, expect, it, vi } from 'vitest';
import { http, HttpResponse } from 'msw';

import { httpRequest, setupHttp } from '@/api/http-init';
import { hostEndpointsFor, withHostEndpoints } from '@/lib/hosts/host-link';
import { inboundFromDb } from '@/lib/xray/inbound-from-db';
import { genAmneziaWGConfig, genWireguardConfig } from '@/lib/xray/inbound-link';
import {
  isSupportedOutboundProtocol,
  rawOutboundToFormValues,
} from '@/lib/xray/outbound-form-adapter';
import { buildAmneziaWGClientConfig } from '@/pages/clients/amneziawgConfig';
import { buildWireguardClientConfig } from '@/pages/clients/wireguardConfig';
import { buildSubApps } from '@/pages/sub/subPageModel';
import { sanitizeSupportUrl } from '@/pages/sub/supportUrl';
import { toRuleRow } from '@/pages/xray/routing/helpers';
import { defaultDnsPortForAddress, DnsServerObjectSchema } from '@/schemas/dns';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import type { AmneziawgInboundSettings } from '@/schemas/protocols/inbound/amneziawg';
import type { WireguardInboundSettings } from '@/schemas/protocols/inbound/wireguard';
import { CookieManager, LanguageManager } from '@/utils';

import { server } from './msw/server';

const ORIGIN = 'http://localhost';

describe('audit hardening — #19 WG/AWG form & adapter crash guards', () => {
  it('returns empty pubKey instead of throwing on malformed WireGuard secretKey', () => {
    const values = rawOutboundToFormValues({
      protocol: 'wireguard',
      tag: 'wg-bad',
      settings: {
        secretKey: 'not-valid-base64!!!',
        address: ['10.0.0.2/32'],
        peers: [],
      },
    });
    expect(values.protocol).toBe('wireguard');
    if (values.protocol === 'wireguard') {
      expect(values.settings.secretKey).toBe('not-valid-base64!!!');
      expect(values.settings.pubKey).toBe('');
    }
  });

  it('uses safeParse fallback in amneziawgFromWire when numeric fields are out of schema range', () => {
    const values = rawOutboundToFormValues({
      protocol: 'amneziawg',
      tag: 'awg-odd',
      settings: {
        mtu: -5,
        secretKey: 'bad-key',
        s1: 999_999,
        jc: -1,
        peers: [{ publicKey: 'pk', endpoint: '1.2.3.4:51820' }],
      },
    });
    expect(values.protocol).toBe('amneziawg');
    if (values.protocol === 'amneziawg') {
      expect(values.settings.mtu).toBe(-5);
      expect(values.settings.s1).toBe(999_999);
      expect(values.settings.jmin).toBe(40);
      expect(values.settings.jmax).toBe(100);
      expect(values.settings.disableCookies).toBe(true);
      expect(values.settings.peers).toHaveLength(1);
    }
  });
});

describe('audit hardening — #22 DNS server default port preservation', () => {
  it.each([
    'localhost',
    'LocalHost',
    'fakedns',
    'FakeDNS',
    'quic+local://dns.adguard.com',
    'https+local://dns.google/dns-query',
  ])('does not force port 53 for %s', (address) => {
    const parsed = DnsServerObjectSchema.parse({ address });
    expect(parsed.port).toBeUndefined();
    expect(defaultDnsPortForAddress(address)).toBeUndefined();
  });

  it('defaults port 53 for plain UDP/TCP DNS addresses and preserves explicit ports', () => {
    expect(DnsServerObjectSchema.parse({ address: '8.8.8.8' }).port).toBe(53);
    expect(DnsServerObjectSchema.parse({ address: 'tcp://1.1.1.1' }).port).toBe(53);
    expect(
      DnsServerObjectSchema.parse({ address: 'quic+local://dns.adguard.com', port: 8853 }).port,
    ).toBe(8853);
  });
});

describe('audit hardening — #35.1 supported outbound protocol validation', () => {
  it('rejects unknown, empty, or non-string outbound protocols and matches case-insensitively', () => {
    for (const bad of ['naive', 'mieru', 'shadowtls', 'tuic', '', null, undefined, 42, {}]) {
      expect(isSupportedOutboundProtocol(bad)).toBe(false);
    }
    expect(isSupportedOutboundProtocol('VLESS')).toBe(true);
    expect(isSupportedOutboundProtocol('WireGuard')).toBe(true);
  });
});

describe('audit hardening — #36.4 & #36.5 sub UTF-8 base64 and IPv6 WG/AWG endpoints', () => {
  it('encodes non-ASCII subscription URLs without throwing in buildSubApps', () => {
    const subUrl = 'https://sub.example.com/sub/привет-你好';
    const apps = buildSubApps({ subUrl, sId: 'привет', subTitle: 'Тест' });
    const rocket = apps.ios.find((a) => a.name === 'Shadowrocket');
    expect(rocket).toBeDefined();
    const match = rocket?.url.match(/^shadowrocket:\/\/add\/sub:\/\/([^?]+)\?remark=/);
    expect(match).not.toBeNull();
    const decoded = Buffer.from(match![1]!, 'base64').toString('utf8');
    expect(decoded).toBe(`${subUrl}?flag=shadowrocket`);
  });

  it('brackets bare IPv6 endpoints in genWireguardConfig and genAmneziaWGConfig', () => {
    const wgSettings = {
      secretKey: 'iJ2cBkrSGqRwIfYIDIxk7hr5RXfdR93MfJUL7yqkkH8=',
      mtu: 1420,
      dns: '1.1.1.1',
      peers: [
        {
          privateKey: 'cGVlci1wcml2YXRlLWtleS0wMDAwMDAwMDAwMDAwMDA=',
          publicKey: '',
          allowedIPs: ['10.0.0.2/32'],
          keepAlive: 0,
        },
      ],
    } as unknown as WireguardInboundSettings;

    const wgCfg = genWireguardConfig({
      settings: wgSettings,
      address: '2001:db8::1',
      port: 51820,
      remark: 'ipv6',
      peerIndex: 0,
    });
    expect(wgCfg).toContain('Endpoint = [2001:db8::1]:51820');

    const wgAlreadyBracketed = genWireguardConfig({
      settings: wgSettings,
      address: '[2001:db8::1]',
      port: 51820,
      remark: 'ipv6',
      peerIndex: 0,
    });
    expect(wgAlreadyBracketed).toContain('Endpoint = [2001:db8::1]:51820');

    const awgSettings = {
      server: {
        publicKey: 'server-pub',
        mtu: 1280,
        jc: 4,
        jmin: 10,
        jmax: 50,
        s1: 15,
        s2: 20,
      },
      clients: [
        {
          privateKey: 'client-priv',
          allowedIPs: ['10.8.1.2/32'],
          keepAlive: 0,
        },
      ],
    } as unknown as AmneziawgInboundSettings;

    const awgCfg = genAmneziaWGConfig({
      settings: awgSettings,
      address: '2001:db8::2',
      port: 51821,
      remark: 'awg-v6',
      peerIndex: 0,
    });
    expect(awgCfg).toContain('Endpoint = [2001:db8::2]:51821');
  });

  it('brackets bare IPv6 endpoints in buildWireguardClientConfig and buildAmneziaWGClientConfig', () => {
    const client: ClientRecord = {
      email: 'alice',
      privateKey: 'priv-key',
      allowedIPs: '10.0.0.2/32',
      inboundIds: [1],
    };
    const wgInbound: InboundOption = {
      id: 1,
      tag: 'wg-in',
      protocol: 'wireguard',
      port: 51820,
      wgPublicKey: 'pub-key',
    };
    const awgInbound: InboundOption = {
      id: 2,
      tag: 'awg-in',
      protocol: 'amneziawg',
      port: 51821,
      awgServer: { publicKey: 'awg-pub' },
    };

    expect(buildWireguardClientConfig(client, wgInbound, '2001:db8::10', '')).toContain(
      'Endpoint = [2001:db8::10]:51820',
    );
    expect(buildWireguardClientConfig(client, wgInbound, '[2001:db8::10]', '')).toContain(
      'Endpoint = [2001:db8::10]:51820',
    );
    expect(buildAmneziaWGClientConfig(client, awgInbound, '2001:db8::20', '')).toContain(
      'Endpoint = [2001:db8::20]:51821',
    );
  });
});

describe('audit hardening — #37.1 numeric routing rule port coercion', () => {
  it('coerces numeric port, sourcePort, and vlessRoute (including 0) to strings in toRuleRow', () => {
    const row = toRuleRow(
      {
        port: 443,
        sourcePort: 1080,
        vlessRoute: 0,
        outboundTag: 'direct',
      },
      0,
    );
    expect(row.port).toBe('443');
    expect(row.sourcePort).toBe('1080');
    expect(row.vlessRoute).toBe('0');
  });

  it('leaves absent port fields undefined in toRuleRow', () => {
    const row = toRuleRow({ outboundTag: 'direct' }, 1);
    expect(row.port).toBeUndefined();
    expect(row.sourcePort).toBeUndefined();
    expect(row.vlessRoute).toBeUndefined();
  });
});

describe('audit hardening — #38.2 CSRF 403 refresh coalescing & meta tag sync', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    delete window.X_UI_BASE_PATH;
  });

  it('coalesces concurrent 403 CSRF refreshes and updates the meta tag', async () => {
    let metaContent = 'stale-token';
    const metaEl = {
      getAttribute: (name: string) => (name === 'content' ? metaContent : null),
      setAttribute: (name: string, val: string) => {
        if (name === 'content') metaContent = val;
      },
    };
    vi.stubGlobal('document', {
      querySelector: (sel: string) => (sel === 'meta[name="csrf-token"]' ? metaEl : null),
    });
    window.X_UI_BASE_PATH = ORIGIN;
    setupHttp();

    let csrfFetches = 0;
    let rejectedPosts = 0;
    let refreshStarted!: () => void;
    const refreshing = new Promise<void>((resolve) => {
      refreshStarted = resolve;
    });
    let releaseCsrf: (() => void) | null = null;
    const csrfGate = new Promise<void>((resolve) => {
      releaseCsrf = resolve;
    });

    server.use(
      http.get(`${ORIGIN}/csrf-token`, async () => {
        csrfFetches += 1;
        refreshStarted();
        await csrfGate;
        return HttpResponse.json({ success: true, obj: 'fresh-token' });
      }),
      http.post(`${ORIGIN}/panel/api/mutate`, ({ request }) => {
        if (request.headers.get('X-CSRF-Token') !== 'fresh-token') {
          rejectedPosts++;
          return new HttpResponse(null, { status: 403 });
        }
        return HttpResponse.json({ success: true, obj: 'ok' });
      }),
    );

    const p1 = httpRequest('POST', '/panel/api/mutate', { a: 1 });
    const p2 = httpRequest('POST', '/panel/api/mutate', { b: 2 });

    await refreshing;
    // A third request arriving mid-refresh must wait for the in-flight refresh
    // instead of re-reading the stale meta tag.
    const p3 = httpRequest('POST', '/panel/api/mutate', { c: 3 });

    releaseCsrf!();
    const [r1, r2, r3] = await Promise.all([p1, p2, p3]);

    expect(r1.status).toBe(200);
    expect(r2.status).toBe(200);
    expect(r3.status).toBe(200);
    expect(csrfFetches).toBe(1);
    expect(rejectedPosts).toBe(2);
    expect(metaContent).toBe('fresh-token');
  });
});

describe('audit hardening — #42.1 host-link :0 port rejection', () => {
  it('strips :0 suffix and falls back to inboundPort instead of emitting port 0', () => {
    const eps = hostEndpointsFor(
      [
        {
          groupId: 'zero-port',
          inboundIds: [7],
          hosts: ['example.com:0', '[2001:db8::1]:0'],
          port: 443,
          remark: 'r',
        },
      ],
      7,
      8443,
      'fallback.example.com',
    );
    expect(eps).toEqual([
      { dest: 'example.com', port: 8443, remark: 'r' },
      { dest: '2001:db8::1', port: 8443, remark: 'r' },
    ]);
  });

  it('keeps non-zero explicit ports intact in withHostEndpoints', () => {
    const inbound = inboundFromDb({
      protocol: 'wireguard',
      port: 4060,
      listen: '127.0.0.1',
      settings: {
        secretKey: 'iJ2cBkrSGqRwIfYIDIxk7hr5RXfdR93MfJUL7yqkkH8=',
        peers: [],
        clients: [],
      },
      streamSettings: {},
      sniffing: {},
    });
    const got = withHostEndpoints(
      inbound,
      7,
      [{ groupId: 'mix', inboundIds: [7], hosts: ['a.example.com:0', 'b.example.com:443'] }],
      '',
      'panel.example.com',
    );
    expect(got.inbound.streamSettings?.externalProxy).toEqual([
      { forceTls: 'same', dest: 'a.example.com', port: 4060, remark: '' },
      { forceTls: 'same', dest: 'b.example.com', port: 443, remark: '' },
    ]);
  });
});

describe('audit hardening — #42.3 LanguageManager prefix match & no reload loop', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it.each([
    ['en', 'en-US'],
    ['en-GB', 'en-US'],
    ['ru-BY', 'ru-RU'],
    ['ar-SA', 'ar-EG'],
    ['es-MX', 'es-ES'],
    ['fr-FR', 'en-US'],
  ])(
    'resolves navigator.language=%s to %s without calling window.location.reload',
    (navLang, want) => {
      const cookies = new Map<string, string>();
      vi.spyOn(CookieManager, 'getCookie').mockImplementation((name) => cookies.get(name) ?? '');
      vi.spyOn(CookieManager, 'setCookie').mockImplementation((name, value) => {
        cookies.set(name, value);
      });
      const reload = vi.fn();
      vi.stubGlobal('window', { navigator: { language: navLang }, location: { reload } });

      expect(LanguageManager.getLanguage()).toBe(want);
      expect(cookies.get('lang')).toBe(want);
      expect(reload).not.toHaveBeenCalled();
    },
  );

  it('falls back to en-US without reloading when window.navigator is absent', () => {
    const cookies = new Map<string, string>();
    vi.spyOn(CookieManager, 'getCookie').mockImplementation((name) => cookies.get(name) ?? '');
    vi.spyOn(CookieManager, 'setCookie').mockImplementation((name, value) => {
      cookies.set(name, value);
    });
    const reload = vi.fn();
    vi.stubGlobal('window', { location: { reload } });

    expect(LanguageManager.getLanguage()).toBe('en-US');
    expect(cookies.get('lang')).toBe('en-US');
    expect(reload).not.toHaveBeenCalled();
  });
});

describe('audit hardening — #42.4 sanitizeSupportUrl', () => {
  it('allows http, https, mailto, tel, and custom app deep-link schemes', () => {
    expect(sanitizeSupportUrl('https://example.com')).toBe('https://example.com');
    expect(sanitizeSupportUrl('  http://help.example.com/chat  ')).toBe(
      'http://help.example.com/chat',
    );
    expect(sanitizeSupportUrl('tel:+15551234567')).toBe('tel:+15551234567');
    expect(sanitizeSupportUrl('mailto:ops@example.com')).toBe('mailto:ops@example.com');
    expect(sanitizeSupportUrl('tg://resolve?domain=support')).toBe('tg://resolve?domain=support');
    expect(sanitizeSupportUrl('viber://chat?number=123')).toBe('viber://chat?number=123');
  });

  it('rejects executable, local, control-char, and malformed URLs', () => {
    expect(sanitizeSupportUrl('javascript:alert(1)')).toBe('');
    expect(sanitizeSupportUrl('JavaScript:alert(1)')).toBe('');
    expect(sanitizeSupportUrl('javascript://%0aalert(1)')).toBe('');
    expect(sanitizeSupportUrl('data:text/html,<script>alert(1)</script>')).toBe('');
    expect(sanitizeSupportUrl('vbscript:msgbox(1)')).toBe('');
    expect(sanitizeSupportUrl('file:///etc/passwd')).toBe('');
    expect(sanitizeSupportUrl('blob:https://example.com/id')).toBe('');
    expect(sanitizeSupportUrl('about:blank')).toBe('');
    expect(sanitizeSupportUrl('java\tscript:alert(1)')).toBe('');
    expect(sanitizeSupportUrl('https://example.com/\nfoo')).toBe('');
    expect(sanitizeSupportUrl('foo:bar://baz')).toBe('');
    expect(sanitizeSupportUrl('not-a-url')).toBe('');
    expect(sanitizeSupportUrl('   ')).toBe('');
  });
});
