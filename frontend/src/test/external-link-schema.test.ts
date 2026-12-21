/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import outboundGo from '../../../internal/util/link/outbound.go?raw';
import clientExternalLinkGo from '../../../internal/web/service/client_external_link.go?raw';
import {
  BLOCKED_CUSTOM_SHARE_LINK_SCHEMES,
  ExternalLinksFormSchema,
  ExternalShareLinkValueSchema,
  SHARE_LINK_SCHEMES,
  isCustomShareLinkScheme,
} from '@/schemas/external-link';

function parseGoStringSlice(source: string, varName: string): string[] {
  const match = source.match(new RegExp(`var ${varName} = \\[\\]string\\{([\\s\\S]*?)\\}`));
  expect(match, `missing Go slice ${varName}`).not.toBeNull();
  return [...match![1].matchAll(/"([^"]+)"/g)].map((m) => m[1]);
}

describe('ExternalShareLinkValueSchema', () => {
  it('knows exactly the schemes the server parser dispatches on and classifies as native', () => {
    const start = outboundGo.indexOf('func parseLinkByScheme(');
    const dispatch = outboundGo.slice(start, outboundGo.indexOf('\n}\n', start));
    const goSchemes = [...dispatch.matchAll(/strings\.HasPrefix\(link, "([a-z0-9]+):\/\/"\)/g)].map(
      (match) => match[1],
    );
    const goNativeSchemes = parseGoStringSlice(outboundGo, 'nativeLinkSchemes');
    expect(goSchemes.length).toBeGreaterThan(0);
    expect([...SHARE_LINK_SCHEMES].sort()).toEqual(goSchemes.sort());
    expect([...SHARE_LINK_SCHEMES].sort()).toEqual(goNativeSchemes.sort());
  });

  it('matches the server blocked custom-scheme list', () => {
    const goBlocked = parseGoStringSlice(clientExternalLinkGo, 'blockedCustomShareLinkSchemes');
    expect(goBlocked.length).toBeGreaterThan(0);
    expect([...BLOCKED_CUSTOM_SHARE_LINK_SCHEMES].sort()).toEqual(goBlocked.sort());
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
    'my-proto.1://token@example.com:443',
    '  vless://id@example.com:443  ',
    '  dnst://payload#trimmed  ',
    '',
  ])('accepts %j as the server would try it', (value) => {
    expect(ExternalShareLinkValueSchema.safeParse(value).success).toBe(true);
  });

  it.each([
    'invalid-link',
    'http://example.com/sub',
    'HTTP://example.com/sub',
    'https://example.com/sub',
    'Https://example.com/sub',
    'VLESS://id@example.com:443',
    'VMess://eyJ2IjoiMiJ9',
    'Trojan://pw@example.com:443',
    'SS://abc@example.com:8388',
    'HY2://auth@example.com:443',
    'Hysteria2://auth@example.com:443',
    'WireGuard://key@example.com:51820',
    'WG://key@example.com:51820',
    'Masque://example.com:443',
    'VPN://AAAA',
    'javascript://alert(1)',
    'JavaScript://alert(1)',
    'file:///etc/passwd',
    'FILE:///etc/passwd',
    'data://text/plain;base64,SGVsbG8=',
    'DATA://text/plain;base64,SGVsbG8=',
    'mailto://user@example.com',
    'MailTo://user@example.com',
    'ftp://example.com/file',
    'FTP://example.com/file',
    'blob://example.com/id',
    'Blob://example.com/id',
    'about://blank',
    'ABOUT://blank',
    'vless:id',
    'custom://',
    '123://host',
    'bad_scheme://host',
    '+custom://host',
    'dnst://a b',
    'dnst://a\nb',
    'dnst://a\r\nb',
    'dnst://a\u00a0b',
    'dnst://a\u2003b',
    'dnst://a\x00b',
    'dnst://a\x7fb',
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
