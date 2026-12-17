import { describe, expect, it } from 'vitest';

import { mixedEndpoints, mixedLinks } from '@/pages/inbounds/info/mixedLinks';
import type { HostRecord } from '@/schemas/api/host';

const inbound = { id: 7, listen: '0.0.0.0', port: 1080 };
const host: HostRecord = {
  groupId: 'group',
  inboundIds: [7],
  hosts: ['proxy.example.com:8080', 'edge.example.com'],
  remark: '',
};

describe('Mixed proxy endpoints', () => {
  it('uses the public domain through a tunnel, with the browser as the final fallback', () => {
    expect(mixedEndpoints(inbound, [], '', '127.0.0.1', 'public.test')).toEqual([
      { dest: 'public.test', port: 1080 },
    ]);
    expect(mixedEndpoints(inbound, [], '', 'panel.test', 'public.test')).toEqual([
      { dest: 'panel.test', port: 1080 },
    ]);
    expect(mixedEndpoints(inbound, [], '', 'localhost', '')).toEqual([
      { dest: 'localhost', port: 1080 },
    ]);
  });

  it('honors custom, node and listen strategies', () => {
    const row = { ...inbound, listen: '10.0.0.1', shareAddr: 'custom.test' };
    for (const [shareAddrStrategy, dest] of [
      ['custom', 'custom.test'],
      ['node', 'node.test'],
      ['listen', '10.0.0.1'],
    ]) {
      expect(
        mixedEndpoints({ ...row, shareAddrStrategy }, [], 'node.test', 'panel.test', ''),
      ).toEqual([{ dest, port: 1080 }]);
    }
  });

  it('offers active Hosts, inherits missing ports and respects raw exclusions', () => {
    expect(mixedEndpoints(inbound, [host], 'node.test', 'panel.test', '')).toMatchObject([
      { dest: 'proxy.example.com', port: 8080 },
      { dest: 'edge.example.com', port: 1080 },
    ]);
    expect(
      mixedEndpoints(inbound, [{ ...host, excludeFromSubTypes: ['raw'] }], '', 'panel.test', ''),
    ).toEqual([]);
    expect(mixedEndpoints(inbound, [{ ...host, isDisabled: true }], '', 'panel.test', '')).toEqual([
      { dest: 'panel.test', port: 1080 },
    ]);
  });
});

describe('Mixed copy formats', () => {
  const endpoint = { dest: 'proxy.test', port: 8080 };
  it('encodes credentials independently and leaves the plain format untouched', () => {
    const links = mixedLinks(endpoint, { user: 'a@b', pass: 'p/#% &+✓' });
    const authority = 'a%40b:p%2F%23%25%20%26%2B%E2%9C%93@proxy.test:8080';
    expect(links).toEqual({
      socks5: 'socks5://' + authority,
      socks5h: 'socks5h://' + authority,
      http: 'http://' + authority,
      telegram:
        'https://t.me/socks?server=proxy.test&port=8080&user=a%40b&pass=p%2F%23%25%20%26%2B%E2%9C%93',
      plain: 'proxy.test:8080:a@b:p/#% &+✓',
    });
  });
  it('omits ambiguous plain text and escapes colons in URLs', () => {
    const links = mixedLinks(endpoint, { user: 'a:b', pass: 'p:q' });
    expect(links.plain).toBeUndefined();
    expect(links.http).toBe('http://a%3Ab:p%3Aq@proxy.test:8080');
  });
  it.each(['2001:db8::1', '[2001:db8::1]'])('handles anonymous IPv6 %s', (dest) => {
    expect(mixedLinks({ dest, port: 1080 })).toEqual({
      socks5: 'socks5://[2001:db8::1]:1080',
      socks5h: 'socks5h://[2001:db8::1]:1080',
      http: 'http://[2001:db8::1]:1080',
      telegram: 'https://t.me/socks?server=2001%3Adb8%3A%3A1&port=1080',
      plain: undefined,
    });
    expect(mixedLinks({ dest, port: 1080 }, { user: 'u', pass: 'p' }).plain).toBeUndefined();
  });
});
