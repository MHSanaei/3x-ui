/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import outboundGo from '../../../internal/util/link/outbound.go?raw';
import {
  ExternalLinksFormSchema,
  ExternalShareLinkValueSchema,
  SHARE_LINK_SCHEMES,
  isCustomShareLinkScheme,
} from '@/schemas/external-link';

describe('ExternalShareLinkValueSchema', () => {
  it('knows exactly the schemes the server parser dispatches on', () => {
    const start = outboundGo.indexOf('func parseLinkByScheme(');
    const dispatch = outboundGo.slice(start, outboundGo.indexOf('\n}\n', start));
    const goSchemes = [...dispatch.matchAll(/strings\.HasPrefix\(link, "([a-z0-9]+):\/\/"\)/g)].map(
      (match) => match[1],
    );
    expect(goSchemes.length).toBeGreaterThan(0);
    expect([...SHARE_LINK_SCHEMES].sort()).toEqual(goSchemes.sort());
  });

  it.each([
    'vmess://eyJ2IjoiMiJ9',
    'vless://id@example.com:443',
    'trojan://pw@example.com:443',
    'ss://YWVzLTI1Ni1nY206cHc=@example.com:8388',
    'hysteria2://auth@example.com:443',
    'hy2://auth@example.com:443',
    'wireguard://key@example.com:51820',
    'wg://key@example.com:51820',
    'masque://example.com:443',
    'vpn://AAAA',
    'dnst://payload?k=v#node',
    'tuic://uuid:pass@example.com:443?alpn=h3#node',
    'anytls://pass@example.com:443#node',
    'custom+v2://host:443',
    '  vless://id@example.com:443  ',
    '',
  ])('accepts %j as the server would try it', (value) => {
    expect(ExternalShareLinkValueSchema.safeParse(value).success).toBe(true);
  });

  it.each([
    'invalid-link',
    'http://example.com/sub',
    'https://example.com/sub',
    'VLESS://id@example.com:443',
    'VMess://eyJ2IjoiMiJ9',
    'javascript://alert(1)',
    'file:///etc/passwd',
    'data://text/plain;base64,SGVsbG8=',
    'mailto://user@example.com',
    'ftp://example.com/file',
    'blob://example.com/id',
    'about://blank',
    'vless:id',
    'custom://',
    '123://host',
    'dnst://a b',
    'dnst://a\nb',
  ])('refuses %j', (value) => {
    expect(ExternalShareLinkValueSchema.safeParse(value).error?.issues[0].message).toBe(
      'pages.clients.externalLinkInvalid',
    );
  });

  it('flags only valid custom schemes for the non-blocking UI warning', () => {
    expect(isCustomShareLinkScheme('dnst://payload#node')).toBe(true);
    expect(isCustomShareLinkScheme('tuic://uuid:pass@example.com:443')).toBe(true);
    expect(isCustomShareLinkScheme('anytls://pass@example.com:443')).toBe(true);
    expect(isCustomShareLinkScheme('vless://id@example.com:443')).toBe(false);
    expect(isCustomShareLinkScheme('VLESS://id@example.com:443')).toBe(false);
    expect(isCustomShareLinkScheme('https://example.com/sub')).toBe(false);
    expect(isCustomShareLinkScheme('javascript://alert(1)')).toBe(false);
    expect(isCustomShareLinkScheme('')).toBe(false);
  });

  it('validates a whole form synchronously', () => {
    const row = {
      kind: 'link' as const,
      value: 'trojan://pw@example.com:443',
      remark: '',
      enable: true,
      expiryTime: 0,
      namePrefix: '',
      lastFetchAt: 0,
      lastFetchError: '',
    };
    expect(ExternalLinksFormSchema.safeParse({ externalLinks: [row] }).success).toBe(true);
  });
});
