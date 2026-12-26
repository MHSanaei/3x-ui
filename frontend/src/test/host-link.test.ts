/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { hostEndpointsFor, withHostEndpoints } from '@/lib/hosts/host-link';
import { inboundFromDb } from '@/lib/xray/inbound-from-db';

describe('withHostEndpoints', () => {
  const inbound = inboundFromDb({
    protocol: 'wireguard',
    port: 4060,
    listen: '127.0.0.1',
    settings: { secretKey: 'iJ2cBkrSGqRwIfYIDIxk7hr5RXfdR93MfJUL7yqkkH8=', peers: [], clients: [] },
    streamSettings: {},
    sniffing: {},
  });

  it('projects enabled raw Hosts onto WireGuard peer endpoints', () => {
    const got = withHostEndpoints(
      inbound,
      7,
      [
        {
          groupId: 'public',
          inboundIds: [7],
          hosts: ['proxy.example.com:443', '[2001:db8::1]'],
          port: 443,
          remark: 'public',
        },
      ],
      '',
      'panel.example.com',
    );
    expect(got.inbound.streamSettings?.externalProxy).toEqual([
      { forceTls: 'same', dest: 'proxy.example.com', port: 443, remark: 'public' },
      { forceTls: 'same', dest: '2001:db8::1', port: 4060, remark: 'public' },
    ]);
    expect(got.managedHostEndpoints).toBe(true);
  });

  it('inherits the inbound address for a port-only Host', () => {
    const got = withHostEndpoints(
      inbound,
      7,
      [{ groupId: 'port-only', inboundIds: [7], hosts: [':8443'], port: 8443 }],
      '',
      'panel.example.com',
    );
    expect(got.inbound.streamSettings?.externalProxy).toEqual([
      { forceTls: 'same', dest: 'panel.example.com', port: 8443, remark: '' },
    ]);
  });

  it('ignores disabled, excluded and unrelated Hosts', () => {
    const got = withHostEndpoints(
      inbound,
      7,
      [
        { groupId: 'disabled', inboundIds: [7], hosts: ['a.example.com:443'], isDisabled: true },
        {
          groupId: 'excluded',
          inboundIds: [7],
          hosts: ['b.example.com:443'],
          excludeFromSubTypes: ['raw'],
        },
        { groupId: 'other', inboundIds: [8], hosts: ['c.example.com:443'] },
        { groupId: 'served', inboundIds: [7], hosts: ['d.example.com:443'] },
      ],
      '',
      'panel.example.com',
    );
    expect(got.inbound.streamSettings?.externalProxy).toEqual([
      { forceTls: 'same', dest: 'd.example.com', port: 443, remark: '' },
    ]);
  });

  it('keeps the inbound as is when it has no enabled Host of its own', () => {
    const got = withHostEndpoints(
      inbound,
      7,
      [
        { groupId: 'disabled', inboundIds: [7], hosts: ['a.example.com:443'], isDisabled: true },
        { groupId: 'other', inboundIds: [8], hosts: ['c.example.com:443'] },
      ],
      '',
      'panel.example.com',
    );
    expect(got.inbound).toBe(inbound);
    expect(got.managedHostEndpoints).toBe(false);
  });
});

describe('hostEndpointsFor - multi SNI', () => {
  it('applies the same random SNI to all endpoints when sniSharedRandom is true', () => {
    const snis = ['sni1.example.com', 'sni2.example.com'];
    const makeGroup = () =>
      hostEndpointsFor(
        [
          {
            groupId: 'shared',
            inboundIds: [1],
            hosts: ['h1.example.com', 'h2.example.com', 'h3.example.com'],
            port: 443,
            snis,
            sniSharedRandom: true,
          },
        ],
        1,
        443,
        'default.com',
      );

    const eps = makeGroup();
    expect(eps).toHaveLength(3);
    const chosenSni = eps[0]!.sni;
    expect(snis).toContain(chosenSni);
    for (const ep of eps) {
      expect(ep.sni).toBe(chosenSni);
    }

    // Verify that across repeated calls, selection is randomized across the pool
    const picks = new Set(Array.from({ length: 30 }, () => makeGroup()[0]!.sni));
    expect(picks.size).toBeGreaterThan(1);
  });

  it('randomizes SNI per endpoint for a multi-SNI pool', () => {
    const snis = ['sni1.example.com', 'sni2.example.com'];
    const hosts = Array.from({ length: 30 }, (_, i) => `h${i}.example.com`);
    const eps = hostEndpointsFor(
      [
        {
          groupId: 'rand',
          inboundIds: [1],
          hosts,
          port: 443,
          snis,
        },
      ],
      1,
      443,
      'default.com',
    );
    expect(eps).toHaveLength(30);
    const seen = new Set<string>();
    for (const ep of eps) {
      expect(snis).toContain(ep.sni);
      if (ep.sni) seen.add(ep.sni);
    }
    expect(seen.size).toBeGreaterThan(1);
  });

  it('gives precedence to overrideSniFromAddress and keepSniBlank over snis', () => {
    const snis = ['sni1.example.com', 'sni2.example.com'];
    const eps = hostEndpointsFor(
      [
        {
          groupId: 'override',
          inboundIds: [1],
          hosts: ['dest.example.com'],
          port: 443,
          snis,
          overrideSniFromAddress: true,
        },
        {
          groupId: 'blank',
          inboundIds: [1],
          hosts: ['blank.example.com'],
          port: 443,
          snis,
          keepSniBlank: true,
        },
      ],
      1,
      443,
      'default.com',
    );
    expect(eps).toHaveLength(2);
    expect(eps[0]!.sni).toBe('dest.example.com');
    expect(eps[1]!.sni).toBeUndefined();
  });
});
