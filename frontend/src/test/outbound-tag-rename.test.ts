import { describe, it, expect } from 'vitest';

import type { XraySettingsValue } from '@/hooks/useXraySetting';
import { propagateOutboundTagRename } from '@/pages/xray/basics/helpers';

// The caller has already put the new tag on the outbound itself.
function baseTemplate(): XraySettingsValue {
  return {
    outbounds: [
      { tag: 'external-vps', protocol: 'vless' },
      { tag: 'direct', protocol: 'freedom' },
    ],
    routing: {
      rules: [
        {
          type: 'field',
          inboundTag: ['iran-in'],
          outboundTag: 'To-External-Proxy',
        },
      ],
      balancers: [
        {
          tag: 'lb-1',
          selector: ['To-External-Proxy', 'direct'],
          fallbackTag: 'To-External-Proxy',
        },
      ],
    },
  } as XraySettingsValue;
}

describe('propagateOutboundTagRename', () => {
  it('updates routing rule outboundTag when outbound is renamed', () => {
    const t = baseTemplate();
    propagateOutboundTagRename(t, 'To-External-Proxy', 'external-vps');
    expect(t.routing?.rules?.[0]?.outboundTag).toBe('external-vps');
  });

  it('updates balancer selector and fallbackTag', () => {
    const t = baseTemplate();
    propagateOutboundTagRename(t, 'To-External-Proxy', 'external-vps');
    expect(t.routing?.balancers?.[0]?.selector).toEqual(['external-vps', 'direct']);
    expect(t.routing?.balancers?.[0]?.fallbackTag).toBe('external-vps');
  });

  it('updates sockopt dialerProxy references in other outbounds', () => {
    const t = baseTemplate();
    (
      t.outbounds![1] as {
        streamSettings?: { sockopt?: { dialerProxy?: string } };
      }
    ).streamSettings = {
      sockopt: { dialerProxy: 'To-External-Proxy' },
    };
    propagateOutboundTagRename(t, 'To-External-Proxy', 'external-vps');
    const dialerProxy = (
      t.outbounds![1] as {
        streamSettings?: { sockopt?: { dialerProxy?: string } };
      }
    ).streamSettings?.sockopt?.dialerProxy;
    expect(dialerProxy).toBe('external-vps');
  });

  it('follows the tag into the sockopts nested in xhttp downloadSettings and ECH', () => {
    const t = baseTemplate();
    (t.outbounds![1] as Record<string, unknown>).streamSettings = {
      tlsSettings: { echSockopt: { DialerProxy: 'To-External-Proxy' } },
      xhttpSettings: {
        downloadSettings: { sockopt: { dialerProxy: 'To-External-Proxy' } },
      },
    };
    propagateOutboundTagRename(t, 'To-External-Proxy', 'external-vps');
    expect((t.outbounds![1] as Record<string, unknown>).streamSettings).toEqual({
      tlsSettings: { echSockopt: { DialerProxy: 'external-vps' } },
      xhttpSettings: {
        downloadSettings: { sockopt: { dialerProxy: 'external-vps' } },
      },
    });
  });

  it('keeps the observers probing the renamed outbound', () => {
    const t = baseTemplate();
    t.observatory = { subjectSelector: ['To-External-Proxy'] };
    t.burstObservatory = { subjectSelector: ['direct', 'To-'] };
    propagateOutboundTagRename(t, 'To-External-Proxy', 'external-vps');
    expect(t.observatory).toEqual({ subjectSelector: ['external-vps'] });
    expect(t.burstObservatory).toEqual({
      subjectSelector: ['direct', 'external-vps'],
    });
  });

  it('keeps the geodata download pinned to the renamed outbound', () => {
    const t = baseTemplate();
    t.geodata = { outbound: 'To-External-Proxy' };
    propagateOutboundTagRename(t, 'To-External-Proxy', 'external-vps');
    expect(t.geodata).toEqual({ outbound: 'external-vps' });
  });

  // The outbounds are listed as they stand after the rename to the new tag.
  it.each([
    {
      name: 'keeps a prefix that still matches',
      selector: ['hk-'],
      to: 'hk-9',
      want: ['hk-'],
    },
    {
      name: 'adds a tag the prefix no longer matches',
      selector: ['hk-'],
      to: 'de-1',
      want: ['hk-', 'de-1'],
    },
    {
      name: 'keeps a tag that is the prefix of another',
      selector: ['hk-2'],
      from: 'hk-2',
      to: 'de-1',
      want: ['hk-2', 'de-1'],
    },
    {
      name: 'leaves a selector that never matched it',
      selector: ['us-'],
      to: 'de-1',
      want: ['us-'],
    },
    {
      name: 'does not list the new tag twice',
      selector: ['hk-', 'hk-1'],
      to: 'de-1',
      want: ['hk-', 'de-1'],
    },
  ])('balancer selector: $name', ({ selector, from = 'hk-1', to, want }) => {
    const t = {
      outbounds: [{ tag: to }, { tag: 'hk-22' }],
      routing: { rules: [], balancers: [{ tag: 'lb', selector }] },
    } as unknown as XraySettingsValue;
    propagateOutboundTagRename(t, from, to);
    expect(t.routing?.balancers?.[0]?.selector).toEqual(want);
  });

  it('counts a subscription outbound among what a prefix still matches', () => {
    const t = {
      outbounds: [{ tag: 'de-1' }],
      routing: { rules: [], balancers: [{ tag: 'lb', selector: ['hk-'] }] },
    } as unknown as XraySettingsValue;
    propagateOutboundTagRename(t, 'hk-1', 'de-1', {
      after: [{ tag: 'hk-sub' }],
    });
    expect(t.routing?.balancers?.[0]?.selector).toEqual(['hk-', 'de-1']);
  });

  it('leaves the references with the running outbound that still has the tag', () => {
    const t = baseTemplate();
    t.outbounds = [
      { tag: 'spare', protocol: 'vless', enabled: false },
      { tag: 'To-External-Proxy', protocol: 'vless' },
    ] as never;
    propagateOutboundTagRename(t, 'To-External-Proxy', 'spare');
    expect(t.routing?.rules?.[0]?.outboundTag).toBe('To-External-Proxy');
    expect(t.routing?.balancers?.[0]?.fallbackTag).toBe('To-External-Proxy');
  });

  it('takes the references along when only a disabled outbound keeps the old tag', () => {
    const t = baseTemplate();
    t.outbounds = [
      { tag: 'live', protocol: 'vless' },
      { tag: 'To-External-Proxy', protocol: 'vless', enabled: false },
    ] as never;
    propagateOutboundTagRename(t, 'To-External-Proxy', 'live');
    expect(t.routing?.rules?.[0]?.outboundTag).toBe('live');
  });
});
