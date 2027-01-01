import { readFileSync } from 'node:fs';
import { describe, it, expect } from 'vitest';
import {
  buildSubscriptionUrls,
  buildShareLinks,
  buildBase64Subscription,
  buildJsonSubscription,
  type SubClient,
  type SubUrlInput,
} from './subscription';
import { base64ToText } from './base64';
import { parseLink } from './links';

describe('buildSubscriptionUrls', () => {
  const base: SubUrlInput = {
    scheme: 'http',
    host: 'sub.example.com',
    port: 2096,
    subPath: '/sub/',
    jsonPath: '/json/',
    subId: 'ABC',
  };

  it('builds the sub and json URLs with the port', () => {
    const u = buildSubscriptionUrls(base);
    expect(u.base64).toBe('http://sub.example.com:2096/sub/ABC');
    expect(u.json).toBe('http://sub.example.com:2096/json/ABC');
  });

  it('omits the port behind a reverse proxy', () => {
    const u = buildSubscriptionUrls({
      ...base,
      scheme: 'https',
      host: 'example.com',
      subPath: '/sub-xxx/',
      behindProxy: true,
    });
    expect(u.base64).toBe('https://example.com/sub-xxx/ABC');
    expect(u.json).toBe('https://example.com/json/ABC');
  });

  it('normalizes a path missing its slashes', () => {
    const u = buildSubscriptionUrls({ ...base, subPath: 'sub' });
    expect(u.base64).toBe('http://sub.example.com:2096/sub/ABC');
  });

  it('escapes a subId that would end the path', () => {
    const u = buildSubscriptionUrls({ ...base, subId: 'vip#1' });
    expect(u.base64).toBe('http://sub.example.com:2096/sub/vip%231');
    expect(u.json).toBe('http://sub.example.com:2096/json/vip%231');
  });

  it('returns empty strings for an empty subId', () => {
    const u = buildSubscriptionUrls({ ...base, subId: '' });
    expect(u.base64).toBe('');
    expect(u.json).toBe('');
  });
});

const vlessClient: SubClient = {
  protocol: 'vless',
  remark: 'HK-01',
  address: 'a.example.com',
  port: 443,
  id: '11111111-2222-3333-4444-555555555555',
  flow: 'xtls-rprx-vision',
  network: 'tcp',
  security: 'reality',
  sni: 'www.microsoft.com',
  publicKey: 'PBK',
  shortId: 'ab',
  fingerprint: 'chrome',
};

describe('buildShareLinks', () => {
  it('includes VMess REALITY fields without adding them to TLS links', () => {
    const client = {
      ...vlessClient,
      protocol: 'vmess',
      network: 'grpc',
      serviceName: 'vm-svc',
    } as const;
    const [reality, tls] = buildShareLinks([client, { ...client, security: 'tls' }]).map(parseLink);
    expect(reality.params).toMatchObject({
      tls: 'reality',
      net: 'grpc',
      path: 'vm-svc',
      sni: 'www.microsoft.com',
      fp: 'chrome',
      pbk: 'PBK',
      sid: 'ab',
    });
    expect(tls.params.tls).toBe('tls');
    expect(tls.params).not.toHaveProperty('pbk');
    expect(tls.params).not.toHaveProperty('sid');
  });

  it('builds a vless link that round-trips through parseLink', () => {
    const [link] = buildShareLinks([vlessClient]);
    const parsed = parseLink(link);
    expect(parsed.protocol).toBe('vless');
    expect(parsed.address).toBe('a.example.com');
    expect(parsed.port).toBe(443);
    expect(parsed.credential).toBe('11111111-2222-3333-4444-555555555555');
    expect(parsed.params.security).toBe('reality');
    expect(parsed.params['support-x25519mlkem768']).toBe('true');
    expect(parsed.name).toBe('HK-01');
  });
});

describe('buildBase64Subscription', () => {
  it('decodes back to the newline-joined links', () => {
    const trojan: SubClient = {
      protocol: 'trojan',
      remark: 'T',
      address: 'b.example.com',
      port: 443,
      password: 'pw',
      network: 'ws',
      security: 'tls',
      path: '/x',
      sni: 'b.example.com',
    };
    const body = buildBase64Subscription([vlessClient, trojan]);
    const decoded = base64ToText(body);
    expect(decoded.split('\n')).toEqual(buildShareLinks([vlessClient, trojan]));
  });

  it('returns empty for no clients', () => {
    expect(buildBase64Subscription([])).toBe('');
  });
});

describe('buildJsonSubscription', () => {
  it('emits a single object for one client with a FLAT proxy outbound (settings.id, no vnext)', () => {
    const cfg = JSON.parse(buildJsonSubscription([vlessClient]));
    expect(Array.isArray(cfg)).toBe(false);
    const proxy = cfg.outbounds[0];
    expect(proxy.protocol).toBe('vless');
    expect(proxy.tag).toBe('proxy');
    expect(proxy.settings.id).toBe(vlessClient.id);
    expect('vnext' in proxy.settings).toBe(false);
    expect(proxy.settings.level).toBe(8);
    expect(proxy.settings.flow).toBe('xtls-rprx-vision');
    // the default.json skeleton outbounds are preserved after the proxy
    expect(cfg.outbounds.some((o: { tag: string }) => o.tag === 'direct')).toBe(true);
    expect(cfg.outbounds.some((o: { tag: string }) => o.tag === 'block')).toBe(true);
    // sockopt is stripped from JSON-sub streamSettings
    expect(JSON.stringify(proxy.streamSettings)).not.toContain('sockopt');
    expect(cfg.remarks).toBe('HK-01');
  });

  // A key the panel drops from its template stays behind in this copy, deprecation warning and all.
  it("carries the panel's embedded template around the proxy outbound", () => {
    const template = JSON.parse(
      readFileSync(new URL('../../../internal/sub/default.json', import.meta.url), 'utf8'),
    );
    const cfg = JSON.parse(buildJsonSubscription([vlessClient]));
    expect(cfg.outbounds.slice(1)).toEqual(template.outbounds);
    expect({ ...cfg, remarks: '', outbounds: template.outbounds }).toEqual(template);
  });

  it('keeps the Mihomo-only ML-KEM hint out of the Xray realitySettings', () => {
    const cfg = JSON.parse(buildJsonSubscription([vlessClient]));
    expect(cfg.outbounds[0].streamSettings.realitySettings.publicKey).toBe(vlessClient.publicKey);
    expect(cfg.outbounds[0].streamSettings.realitySettings).not.toHaveProperty(
      'supportX25519Mlkem768',
    );
  });

  it('uses the iOS-compatible SOCKS inbound while preserving the mixed tag and HTTP inbound', () => {
    const cfg = JSON.parse(buildJsonSubscription([vlessClient]));
    const socks = cfg.inbounds.find((inbound: { port: number }) => inbound.port === 10808);
    const http = cfg.inbounds.find((inbound: { port: number }) => inbound.port === 10809);

    expect(socks).toMatchObject({
      listen: '127.0.0.1',
      protocol: 'socks',
      tag: 'mixed',
      settings: { udp: true },
    });
    expect(http).toMatchObject({ listen: '127.0.0.1', protocol: 'http' });
  });

  it('trojan is flat with a password and no method', () => {
    const trojan: SubClient = {
      protocol: 'trojan',
      remark: 'T',
      address: 'b',
      port: 443,
      password: 'pw',
      network: 'tcp',
      security: 'tls',
    };
    const cfg = JSON.parse(buildJsonSubscription([trojan]));
    const server = cfg.outbounds[0].settings;
    expect(server.password).toBe('pw');
    expect('method' in server).toBe(false);
  });

  it('shadowsocks includes a method', () => {
    const ss: SubClient = {
      protocol: 'ss',
      remark: 'S',
      address: 'c',
      port: 8388,
      password: 'pw',
      method: 'aes-256-gcm',
    };
    const cfg = JSON.parse(buildJsonSubscription([ss]));
    expect(cfg.outbounds[0].protocol).toBe('shadowsocks');
    expect(cfg.outbounds[0].settings.method).toBe('aes-256-gcm');
  });

  // The panel renames the cipher in links only; the JSON body keeps the stored name.
  it('names a Shadowsocks cipher for client apps in the link, not in the JSON', () => {
    const ss: SubClient = {
      protocol: 'ss',
      remark: 'S',
      address: 'c',
      port: 8388,
      password: 'pw',
      method: 'chacha20-poly1305',
    };
    expect(buildShareLinks([ss])).toEqual([
      `ss://${btoa('chacha20-ietf-poly1305:pw').replace(/=+$/, '')}@c:8388#S`,
    ]);
    expect(JSON.parse(buildJsonSubscription([ss])).outbounds[0].settings.method).toBe(
      'chacha20-poly1305',
    );
  });

  it('emits an array for multiple clients', () => {
    const json = buildJsonSubscription([vlessClient, { ...vlessClient, remark: 'HK-02' }]);
    expect(Array.isArray(JSON.parse(json))).toBe(true);
  });

  it('returns empty for no clients', () => {
    expect(buildJsonSubscription([])).toBe('');
  });
});
