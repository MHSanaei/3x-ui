import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';

import {
  effectiveDefaultOutbound,
  planOutboundDisable,
  resolveOutboundAvailability,
  runningOutbounds,
  type ExternalOutbounds,
} from '@/lib/xray/outbound-availability';
import type { XraySettingsValue } from '@/schemas/xray';

const template = (value: unknown) => value as XraySettingsValue;
const lost = (settings: XraySettingsValue, external: ExternalOutbounds = {}) => {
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
    expect(lost(settings, { after: [{ tag: 'sub-1' }] }).balancers).toEqual(['empty']);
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

interface SharedCase {
  name: string;
  outbounds: unknown[];
  balancers?: unknown[];
  rules?: unknown[];
  reverseTags?: string[];
  prepend?: unknown[];
  append?: unknown[];
  disabledTags?: string[];
  want: { outbounds: string[]; balancers: string[]; running: string[] };
}

// The Go config builder runs the same cases, so the page cannot drift from what the core gets.
describe('cases shared with the config builder', () => {
  const cases = JSON.parse(
    readFileSync('../internal/web/service/testdata/outbound_availability.json', 'utf8'),
  ) as SharedCase[];

  it.each(cases)('$name', ({ outbounds, balancers, rules, want, ...rest }) => {
    const settings = template({ outbounds, routing: { balancers, rules } });
    const { reverseTags, prepend, append, disabledTags } = rest;
    const external = { reverseTags, before: prepend, after: append, disabledTags };
    const availability = resolveOutboundAvailability(settings, external);
    const everything = [...(prepend ?? []), ...outbounds, ...(append ?? [])] as Array<{
      tag?: string;
      protocol: string;
    }>;
    expect({
      outbounds: [...availability.outbounds.keys()].sort(),
      balancers: [...availability.balancers].sort(),
      running: runningOutbounds(everything, availability).map((o) => o.tag ?? o.protocol),
    }).toEqual(want);
    const shown = effectiveDefaultOutbound(settings, external);
    expect(shown?.tag || shown?.protocol).toBe(want.running[0]);
  });
});

it('loses a loopback fed by a rule that lists its inbounds in one string', () => {
  const lost = resolveOutboundAvailability(
    template({
      outbounds: [
        { tag: 'direct' },
        { tag: 'us-1', enabled: false },
        { tag: '_bl_us', protocol: 'loopback' },
      ],
      routing: {
        rules: [{ inboundTag: '_bl_us,_bl_other', balancerTag: 'us' }],
        balancers: [{ tag: 'us', selector: ['us-1'] }],
      },
    }),
  );
  expect([...lost.outbounds.keys()]).toEqual(['us-1', '_bl_us']);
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
    expect(planOutboundDisable(settings, 0, {}, fromMaster)).toEqual({
      rules: ['#2', 'streaming', 'by chain'],
      balancers: ['pool'],
      outbounds: ['chained'],
      nextDefault: { tag: 'direct', protocol: '' },
      masterRules: 2,
      last: false,
    });
  });

  it('reports no impact for an outbound nothing uses', () => {
    expect(planOutboundDisable(template({ outbounds: [{ tag: 'a' }, { tag: 'b' }] }), 1)).toEqual({
      rules: [],
      balancers: [],
      outbounds: [],
      nextDefault: null,
      masterRules: 0,
      last: false,
    });
  });

  it('flags the last outbound still enabled', () => {
    const only = template({ outbounds: [{ tag: 'a' }, { tag: 'b', enabled: false }] });
    expect(planOutboundDisable(only, 0).last).toBe(true);
  });

  describe('the default outbound', () => {
    const nextDefault = (outbounds: unknown[], index: number, external?: ExternalOutbounds) =>
      planOutboundDisable(template({ outbounds }), index, external).nextDefault;
    const freedom = { protocol: 'freedom' };
    const via = (tag: string) => ({
      protocol: 'socks',
      streamSettings: { sockopt: { dialerProxy: tag } },
    });

    it('names an untagged one that takes over from a tagged one', () => {
      expect(nextDefault([{ tag: 'proxy' }, freedom], 0)).toEqual({ tag: '', protocol: 'freedom' });
    });

    it('tells two untagged ones apart', () => {
      expect(nextDefault([{ protocol: 'socks' }, freedom], 0)).toEqual({
        tag: '',
        protocol: 'freedom',
      });
    });

    it('skips an untagged one that dials through the disabled outbound', () => {
      expect(nextDefault([{ tag: 'proxy' }, via('proxy'), freedom], 0)).toEqual({
        tag: '',
        protocol: 'freedom',
      });
    });

    it('changes when an untagged default loses the outbound it dials through', () => {
      expect(nextDefault([via('hop'), { tag: 'hop' }, freedom], 1)).toEqual({
        tag: '',
        protocol: 'freedom',
      });
    });

    it('stays with a subscription placed before the template', () => {
      const external = { before: [{ tag: 'sub-1' }] };
      expect(nextDefault([{ tag: 'proxy' }, freedom], 0, external)).toBeNull();
    });

    it('moves past a subscription outbound that is lost too', () => {
      const external = { before: [{ tag: 'sub-1', ...via('proxy') }] };
      expect(nextDefault([{ tag: 'proxy' }, freedom], 0, external)).toEqual({
        tag: '',
        protocol: 'freedom',
      });
    });

    it('falls to a subscription placed after the template once every own outbound is off', () => {
      const own = [{ tag: 'proxy' }, { tag: 'spare', enabled: false }];
      const impact = planOutboundDisable(template({ outbounds: own }), 0, {
        after: [{ tag: 'sub-1', protocol: 'vless' }],
      });
      expect(impact.nextDefault).toEqual({ tag: 'sub-1', protocol: 'vless' });
      expect(impact.last).toBe(false);
    });
  });
});
