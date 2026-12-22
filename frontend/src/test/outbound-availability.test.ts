import { describe, expect, it } from 'vitest';

import {
  planOutboundDisable,
  resolveOutboundAvailability,
  runningOutbounds,
} from '@/lib/xray/outbound-availability';
import type { XraySettingsValue } from '@/schemas/xray';

const template = (value: unknown) => value as XraySettingsValue;
const lost = (settings: XraySettingsValue, external: string[] = []) => {
  const { outbounds, balancers } = resolveOutboundAvailability(settings, external);
  return { outbounds: Object.fromEntries(outbounds), balancers: [...balancers] };
};

describe('resolveOutboundAvailability', () => {
  it('follows a chain through every hop and names the hop each outbound lost', () => {
    const settings = template({
      outbounds: [
        { tag: 'hop', enabled: false },
        { tag: 'mid', streamSettings: { sockopt: { dialerProxy: 'hop' } } },
        {
          tag: 'end',
          streamSettings: {
            xhttpSettings: { downloadSettings: { sockopt: { dialerProxy: 'mid' } } },
          },
        },
        { tag: 'direct' },
      ],
    });
    expect(lost(settings)).toEqual({
      outbounds: { hop: '', mid: 'hop', end: 'mid' },
      balancers: [],
    });
  });

  it('loses a balancer only when no member and no fallback is left', () => {
    const settings = template({
      outbounds: [
        { tag: 'eu-1', enabled: false },
        { tag: 'us-1', enabled: false },
        { tag: 'us-2' },
        { tag: 'spare' },
      ],
      routing: {
        balancers: [
          { tag: 'empty', selector: ['eu-'] },
          { tag: 'member', selector: ['us-'] },
          { tag: 'fallback', selector: ['eu-'], fallbackTag: 'spare' },
          { tag: 'external', selector: ['eu-', 'sub-'] },
          { tag: 'foreign', selector: ['nothing-'] },
        ],
      },
    });
    expect(lost(settings, ['sub-1']).balancers).toEqual(['empty']);
  });

  it('loses a balancer whose fallback loopback leads to a lost balancer', () => {
    const settings = template({
      outbounds: [
        { tag: 'eu-1', enabled: false },
        { tag: 'us-1', enabled: false },
        { tag: '_bl_us', protocol: 'loopback' },
      ],
      routing: {
        rules: [{ inboundTag: ['_bl_us'], balancerTag: 'us' }],
        balancers: [
          { tag: 'eu', selector: ['eu-1'], fallbackTag: '_bl_us' },
          { tag: 'us', selector: ['us-1'] },
        ],
      },
    });
    expect(lost(settings).balancers.sort()).toEqual(['eu', 'us']);
  });
});

describe('runningOutbounds', () => {
  it('drops the disabled outbounds and the ones chained through them', () => {
    const settings = template({
      outbounds: [
        { tag: 'hop', enabled: false },
        { tag: 'mid', streamSettings: { sockopt: { dialerProxy: 'hop' } } },
        { tag: 'direct', enabled: true },
      ],
    });
    const running = runningOutbounds(
      settings.outbounds ?? [],
      resolveOutboundAvailability(settings),
    );
    expect(running.map((o) => o.tag)).toEqual(['direct']);
  });
});

describe('planOutboundDisable', () => {
  const settings = template({
    outbounds: [
      { tag: 'proxy' },
      { tag: 'direct' },
      { tag: 'chained', streamSettings: { sockopt: { dialerProxy: 'proxy' } } },
    ],
    routing: {
      rules: [
        { inboundTag: ['_bl_pool'], balancerTag: 'pool' },
        { outboundTag: 'direct' },
        { outboundTag: 'proxy' },
        { ruleTag: 'streaming', balancerTag: 'pool' },
        { ruleTag: 'already off', outboundTag: 'proxy', enabled: false },
        { ruleTag: 'by chain', outboundTag: 'chained' },
      ],
      balancers: [{ tag: 'pool', selector: ['proxy'] }],
    },
  });

  it('lists only what this outbound newly takes down, numbered as the routing table shows it', () => {
    const fromMaster = [
      { outboundTag: 'chained' },
      { balancerTag: 'pool' },
      { outboundTag: 'direct' },
    ];
    expect(planOutboundDisable(settings, 0, [], fromMaster)).toEqual({
      rules: ['#2', 'streaming', 'by chain'],
      balancers: ['pool'],
      outbounds: ['chained'],
      nextDefault: 'direct',
      masterRules: 2,
      last: false,
    });
  });

  it('reports no impact for an outbound nothing uses', () => {
    expect(planOutboundDisable(template({ outbounds: [{ tag: 'a' }, { tag: 'b' }] }), 1)).toEqual({
      rules: [],
      balancers: [],
      outbounds: [],
      nextDefault: '',
      masterRules: 0,
      last: false,
    });
  });

  it('flags the last outbound still enabled', () => {
    const only = template({ outbounds: [{ tag: 'a' }, { tag: 'b', enabled: false }] });
    expect(planOutboundDisable(only, 0).last).toBe(true);
  });
});
