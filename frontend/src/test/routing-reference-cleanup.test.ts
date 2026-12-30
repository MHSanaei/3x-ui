import { describe, expect, it } from 'vitest';

import {
  applyBalancerDeletion,
  applyOutboundDeletion,
  applyOutboundsDeletion,
  emptyImpact,
  planBalancerDeletion,
  planOutboundDeletion,
  planOutboundsDeletion,
} from '@/pages/xray/reference-cleanup';
import type { XraySettingsValue } from '@/hooks/useXraySetting';

function tpl(parts: Record<string, unknown>): XraySettingsValue {
  return parts as unknown as XraySettingsValue;
}

function dialerProxyOf(tt: XraySettingsValue, tag: string): string | undefined {
  const o = tt.outbounds?.find((x) => x?.tag === tag);
  return (o as { streamSettings?: { sockopt?: { dialerProxy?: string } } } | undefined)
    ?.streamSettings?.sockopt?.dialerProxy;
}

describe('outbound deletion', () => {
  it('drops a rule whose only destination was the deleted outbound', () => {
    const tt = tpl({
      outbounds: [{ tag: 'proxy-us' }],
      routing: {
        rules: [{ type: 'field', inboundTag: ['in-443'], outboundTag: 'proxy-us' }],
        balancers: [],
      },
    });
    applyOutboundDeletion(tt, 0);
    expect(tt.routing!.rules).toEqual([]);
    expect(tt.outbounds).toEqual([]);
  });

  it('keeps a rule that still has a balancer, dropping only the dead outboundTag', () => {
    const tt = tpl({
      outbounds: [{ tag: 'proxy-us' }],
      routing: {
        rules: [{ type: 'field', outboundTag: 'proxy-us', balancerTag: 'eu-pool' }],
        balancers: [{ tag: 'eu-pool', selector: ['direct'] }],
      },
    });
    applyOutboundDeletion(tt, 0);
    expect(tt.routing!.rules).toHaveLength(1);
    expect(tt.routing!.rules![0].outboundTag).toBeUndefined();
    expect(tt.routing!.rules![0].balancerTag).toBe('eu-pool');
  });

  it('reduces a multi-target selector and leaves the balancer and its rules intact', () => {
    const tt = tpl({
      outbounds: [{ tag: 'proxy-us' }, { tag: 'proxy-uk' }],
      routing: {
        rules: [{ type: 'field', inboundTag: ['in'], balancerTag: 'pool' }],
        balancers: [{ tag: 'pool', selector: ['proxy-us', 'proxy-uk'] }],
      },
    });
    applyOutboundDeletion(tt, 0);
    expect(tt.routing!.balancers![0].selector).toEqual(['proxy-uk']);
    expect(tt.routing!.rules).toHaveLength(1);
    expect(tt.routing!.rules![0].balancerTag).toBe('pool');
    expect((tt.outbounds || []).map((o) => o?.tag)).toEqual(['proxy-uk']);
  });

  it('cascade-removes a balancer whose selector is emptied, repairing its rules', () => {
    const tt = tpl({
      outbounds: [{ tag: 'proxy-us' }],
      routing: {
        rules: [
          { type: 'field', inboundTag: ['in'], balancerTag: 'pool' },
          { type: 'field', outboundTag: 'direct', balancerTag: 'pool' },
        ],
        balancers: [{ tag: 'pool', selector: ['proxy-us'] }],
      },
    });
    const impact = planOutboundDeletion(tt, 0);
    expect(impact.balancers).toEqual([{ tag: 'pool', reason: 'selectorEmptied' }]);
    expect(impact.rules).toEqual([
      { index: 0, label: '#1', fate: 'removed' },
      { index: 1, label: '#2', fate: 'modified', keeps: 'direct' },
    ]);

    applyOutboundDeletion(tt, 0);
    expect(tt.routing!.balancers).toEqual([]);
    expect(tt.routing!.rules).toHaveLength(1);
    expect(tt.routing!.rules![0].outboundTag).toBe('direct');
    expect(tt.routing!.rules![0].balancerTag).toBeUndefined();
  });

  it('cascade-removes the burst observer when deleting an outbound removes the last leastLoad balancer', () => {
    const tt = tpl({
      outbounds: [{ tag: 'll-out' }],
      routing: {
        rules: [],
        balancers: [{ tag: 'll', selector: ['ll-out'], strategy: { type: 'leastLoad' } }],
      },
      burstObservatory: { subjectSelector: ['ll-out'] },
    });
    const impact = planOutboundDeletion(tt, 0);
    expect(impact.balancers).toEqual([{ tag: 'll', reason: 'selectorEmptied' }]);
    expect(impact.burst).toBe(true);
    applyOutboundDeletion(tt, 0);
    expect(tt.burstObservatory).toBeUndefined();
    expect(tt.routing!.balancers).toEqual([]);
  });

  it('cascade-switches from burst to regular observer when only leastPing remains', () => {
    const tt = tpl({
      outbounds: [{ tag: 'lp-out' }, { tag: 'll-out' }],
      routing: {
        rules: [],
        balancers: [
          { tag: 'lp', selector: ['lp-out'], strategy: { type: 'leastPing' } },
          { tag: 'll', selector: ['ll-out'], strategy: { type: 'leastLoad' } },
        ],
      },
      burstObservatory: { subjectSelector: ['lp-out', 'll-out'] },
    });
    const impact = planOutboundDeletion(tt, 1);
    expect(impact.balancers).toEqual([{ tag: 'll', reason: 'selectorEmptied' }]);
    expect(impact.burst).toBe(true);
    applyOutboundDeletion(tt, 1);
    expect(tt.burstObservatory).toBeUndefined();
    expect((tt.observatory as { subjectSelector: string[] }).subjectSelector).toEqual(['lp-out']);
    expect(tt.routing!.balancers).toEqual([
      { tag: 'lp', selector: ['lp-out'], strategy: { type: 'leastPing' } },
    ]);
  });

  it('cascade-keeps burst observer when leastPing is removed but leastLoad remains', () => {
    const tt = tpl({
      outbounds: [{ tag: 'lp-out' }, { tag: 'll-out' }],
      routing: {
        rules: [],
        balancers: [
          { tag: 'lp', selector: ['lp-out'], strategy: { type: 'leastPing' } },
          { tag: 'll', selector: ['ll-out'], strategy: { type: 'leastLoad' } },
        ],
      },
      burstObservatory: { subjectSelector: ['lp-out', 'll-out'] },
    });
    const impact = planOutboundDeletion(tt, 0);
    expect(impact.balancers).toEqual([{ tag: 'lp', reason: 'selectorEmptied' }]);
    expect(impact.burst).toBe(false);
    applyOutboundDeletion(tt, 0);
    expect(tt.observatory).toBeUndefined();
    expect((tt.burstObservatory as { subjectSelector: string[] }).subjectSelector).toEqual([
      'll-out',
    ]);
    expect(tt.routing!.balancers).toEqual([
      { tag: 'll', selector: ['ll-out'], strategy: { type: 'leastLoad' } },
    ]);
  });

  it('clears a fallbackTag and a dialerProxy pointing at the deleted outbound', () => {
    const tt = tpl({
      outbounds: [
        { tag: 'proxy-us' },
        {
          tag: 'chain',
          streamSettings: { sockopt: { dialerProxy: 'proxy-us' } },
        },
      ],
      routing: {
        rules: [],
        balancers: [
          {
            tag: 'pool',
            selector: ['proxy-us', 'proxy-uk'],
            fallbackTag: 'proxy-us',
          },
        ],
      },
    });
    applyOutboundDeletion(tt, 0);
    expect(tt.routing!.balancers![0].selector).toEqual(['proxy-uk']);
    expect(tt.routing!.balancers![0].fallbackTag).toBe('');
    expect(dialerProxyOf(tt, 'chain')).toBeUndefined();
  });

  it('never cascade-removes a tagless balancer (an empty tag must not match others)', () => {
    const tt = tpl({
      outbounds: [{ tag: 'proxy-us' }],
      routing: {
        rules: [],
        balancers: [
          { tag: '', selector: ['proxy-us'] },
          { tag: '', selector: ['keep-me'] },
        ],
      },
    });
    applyOutboundDeletion(tt, 0);
    expect(tt.routing!.balancers).toHaveLength(2);
  });

  it('does not throw on null entries in rules/balancers/outbounds (unvalidated config)', () => {
    const tt = tpl({
      outbounds: [{ tag: 'proxy-us' }, null],
      routing: {
        rules: [null, { type: 'field', inboundTag: ['in'], outboundTag: 'proxy-us' }],
        balancers: [null, { tag: 'pool', selector: ['keep'] }],
      },
    });
    expect(() => planOutboundDeletion(tt, 0)).not.toThrow();
    expect(() => applyOutboundDeletion(tt, 0)).not.toThrow();
    expect(tt.routing!.balancers).toEqual([{ tag: 'pool', selector: ['keep'] }]);
  });

  it('drops a rule that loses BOTH destinations in one cascade', () => {
    const tt = tpl({
      outbounds: [{ tag: 'proxy-us' }],
      routing: {
        rules: [{ type: 'field', outboundTag: 'proxy-us', balancerTag: 'pool' }],
        balancers: [{ tag: 'pool', selector: ['proxy-us'] }],
      },
    });
    applyOutboundDeletion(tt, 0);
    expect(tt.routing!.rules).toEqual([]);
    expect(tt.routing!.balancers).toEqual([]);
  });

  it('cleans a disabled rule too', () => {
    const tt = tpl({
      outbounds: [{ tag: 'proxy-us' }],
      routing: {
        rules: [
          {
            type: 'field',
            enabled: false,
            inboundTag: ['in'],
            outboundTag: 'proxy-us',
          },
        ],
        balancers: [],
      },
    });
    applyOutboundDeletion(tt, 0);
    expect(tt.routing!.rules).toEqual([]);
  });

  it('leaves unrelated rules and outbounds untouched', () => {
    const tt = tpl({
      outbounds: [{ tag: 'proxy-us' }, { tag: 'direct' }],
      routing: {
        rules: [
          { type: 'field', inboundTag: ['in'], outboundTag: 'proxy-us' },
          { type: 'field', inboundTag: ['in2'], outboundTag: 'direct' },
        ],
        balancers: [],
      },
    });
    applyOutboundDeletion(tt, 0);
    expect(tt.routing!.rules).toHaveLength(1);
    expect(tt.routing!.rules![0].outboundTag).toBe('direct');
    expect((tt.outbounds || []).map((o) => o?.tag)).toEqual(['direct']);
  });

  it('removes a referenced outbound with no rules and reports an empty impact', () => {
    const tt = tpl({
      outbounds: [{ tag: 'lonely' }],
      routing: { rules: [], balancers: [] },
    });
    expect(planOutboundDeletion(tt, 0)).toEqual({
      rules: [],
      balancers: [],
      fallbacks: [],
      observatory: false,
      burst: false,
      masterRules: 0,
      chained: [],
      stopped: { rules: [], balancers: [], outbounds: [] },
      nextDefault: null,
    });
    applyOutboundDeletion(tt, 0);
    expect(tt.outbounds).toEqual([]);
  });

  it('uses ruleTag as the impact label when present', () => {
    const tt = tpl({
      outbounds: [{ tag: 'x' }],
      routing: {
        rules: [{ type: 'field', ruleTag: 'block-ads', outboundTag: 'x' }],
        balancers: [],
      },
    });
    expect(planOutboundDeletion(tt, 0).rules[0].label).toBe('block-ads');
  });

  it('does not mutate the template when only planning', () => {
    const tt = tpl({
      outbounds: [{ tag: 'proxy-us' }],
      routing: {
        rules: [{ type: 'field', outboundTag: 'proxy-us', balancerTag: 'pool' }],
        balancers: [{ tag: 'pool', selector: ['proxy-us'] }],
      },
      burstObservatory: { subjectSelector: ['proxy-us'] },
    });
    const before = JSON.stringify(tt);
    planOutboundDeletion(tt, 0);
    expect(JSON.stringify(tt)).toBe(before);
  });

  // The routing table hides the generated rules, so "#2" in the dialog has to be its second row.
  it('names rules by their number in the routing table and leaves generated ones out', () => {
    const tt = tpl({
      outbounds: [{ tag: 'a' }, { tag: '_bl_pool', protocol: 'loopback' }],
      routing: {
        rules: [
          { type: 'field', inboundTag: ['_bl_pool'], balancerTag: 'pool' },
          { type: 'field', inboundTag: ['in'], outboundTag: 'direct' },
          { type: 'field', inboundTag: ['in'], outboundTag: 'a' },
        ],
        balancers: [{ tag: 'pool', selector: ['a'] }],
      },
    });
    expect(planOutboundDeletion(tt, 0).rules.map((r) => r.label)).toEqual(['#2']);
  });

  it('predicts the surviving rule count exactly (plan/apply parity)', () => {
    const make = () =>
      tpl({
        outbounds: [{ tag: 'proxy-us' }],
        routing: {
          rules: [
            { type: 'field', inboundTag: ['a'], outboundTag: 'proxy-us' },
            { type: 'field', outboundTag: 'proxy-us', balancerTag: 'pool' },
            { type: 'field', inboundTag: ['b'], outboundTag: 'direct' },
            { type: 'field', inboundTag: ['c'], balancerTag: 'pool' },
          ],
          balancers: [{ tag: 'pool', selector: ['proxy-us'] }],
        },
      });
    const planned = make();
    const applied = make();
    const total = planned.routing!.rules!.length;
    const removed = planOutboundDeletion(planned, 0).rules.filter(
      (r) => r.fate === 'removed',
    ).length;
    applyOutboundDeletion(applied, 0);
    expect(applied.routing!.rules!.length).toBe(total - removed);
  });
});

describe('balancer deletion', () => {
  it('drops a rule whose only destination was the deleted balancer', () => {
    const tt = tpl({
      routing: {
        rules: [{ type: 'field', inboundTag: ['in'], balancerTag: 'pool' }],
        balancers: [{ tag: 'pool', selector: ['a'] }],
      },
    });
    applyBalancerDeletion(tt, 0);
    expect(tt.routing!.balancers).toEqual([]);
    expect(tt.routing!.rules).toEqual([]);
  });

  it('keeps a rule that still has an outbound, dropping only the dead balancerTag', () => {
    const tt = tpl({
      routing: {
        rules: [{ type: 'field', outboundTag: 'direct', balancerTag: 'pool' }],
        balancers: [{ tag: 'pool', selector: ['a'] }],
      },
    });
    applyBalancerDeletion(tt, 0);
    expect(tt.routing!.rules).toHaveLength(1);
    expect(tt.routing!.rules![0].balancerTag).toBeUndefined();
    expect(tt.routing!.rules![0].outboundTag).toBe('direct');
  });

  it('reports and removes the observer when deleting the last leastPing balancer', () => {
    const tt = tpl({
      routing: {
        rules: [],
        balancers: [{ tag: 'b1', selector: ['a'], strategy: { type: 'leastPing' } }],
      },
      observatory: { subjectSelector: ['a'] },
    });
    expect(planBalancerDeletion(tt, 0).observatory).toBe(true);
    applyBalancerDeletion(tt, 0);
    expect(tt.observatory).toBeUndefined();
    expect(tt.routing!.balancers).toEqual([]);
  });

  it('reports and removes the burst observer when deleting the last leastLoad balancer', () => {
    const tt = tpl({
      routing: {
        rules: [],
        balancers: [{ tag: 'll', selector: ['a'], strategy: { type: 'leastLoad' } }],
      },
      burstObservatory: { subjectSelector: ['a'] },
    });
    expect(planBalancerDeletion(tt, 0).burst).toBe(true);
    applyBalancerDeletion(tt, 0);
    expect(tt.burstObservatory).toBeUndefined();
    expect(tt.routing!.balancers).toEqual([]);
  });

  it('reports and removes the burst observer when deleting the last fallback balancer', () => {
    const tt = tpl({
      routing: {
        rules: [],
        balancers: [{ tag: 'rf', selector: ['a'], fallbackTag: 'direct' }],
      },
      burstObservatory: { subjectSelector: ['a'] },
    });
    expect(planBalancerDeletion(tt, 0).burst).toBe(true);
    applyBalancerDeletion(tt, 0);
    expect(tt.burstObservatory).toBeUndefined();
    expect(tt.routing!.balancers).toEqual([]);
  });

  it('switches from burst to regular observer when the deleted balancer was the last burst-required one', () => {
    const tt = tpl({
      routing: {
        rules: [],
        balancers: [
          { tag: 'lp', selector: ['lp-out'], strategy: { type: 'leastPing' } },
          { tag: 'll', selector: ['ll-out'], strategy: { type: 'leastLoad' } },
        ],
      },
      burstObservatory: { subjectSelector: ['lp-out', 'll-out'] },
    });
    const impact = planBalancerDeletion(tt, 1);
    expect(impact.burst).toBe(true);
    expect(impact.observatory).toBe(false);
    applyBalancerDeletion(tt, 1);
    expect(tt.burstObservatory).toBeUndefined();
    expect((tt.observatory as { subjectSelector: string[] }).subjectSelector).toEqual(['lp-out']);
    expect(tt.routing!.balancers).toEqual([
      { tag: 'lp', selector: ['lp-out'], strategy: { type: 'leastPing' } },
    ]);
  });

  it('keeps burst observer when deleting leastPing but a burst-required balancer remains', () => {
    const tt = tpl({
      routing: {
        rules: [],
        balancers: [
          { tag: 'lp', selector: ['lp-out'], strategy: { type: 'leastPing' } },
          { tag: 'll', selector: ['ll-out'], strategy: { type: 'leastLoad' } },
        ],
      },
      burstObservatory: { subjectSelector: ['lp-out', 'll-out'] },
    });
    const impact = planBalancerDeletion(tt, 0);
    expect(impact.burst).toBe(false);
    expect(impact.observatory).toBe(false);
    applyBalancerDeletion(tt, 0);
    expect(tt.observatory).toBeUndefined();
    expect((tt.burstObservatory as { subjectSelector: string[] }).subjectSelector).toEqual([
      'll-out',
    ]);
    expect(tt.routing!.balancers).toEqual([
      { tag: 'll', selector: ['ll-out'], strategy: { type: 'leastLoad' } },
    ]);
  });

  it('does not report rules when the deleted balancer is unreferenced', () => {
    const tt = tpl({
      routing: {
        rules: [{ type: 'field', inboundTag: ['in'], outboundTag: 'direct' }],
        balancers: [{ tag: 'pool', selector: ['a'] }],
      },
    });
    expect(planBalancerDeletion(tt, 0).rules).toEqual([]);
    applyBalancerDeletion(tt, 0);
    expect(tt.routing!.rules).toHaveLength(1);
  });
});

describe('deleting several outbounds at once', () => {
  it('removes every selected outbound and repairs the rules that used them', () => {
    const tt = tpl({
      outbounds: [{ tag: 'a' }, { tag: 'b' }, { tag: 'c' }],
      routing: {
        rules: [
          { type: 'field', outboundTag: 'a' },
          { type: 'field', outboundTag: 'b' },
          { type: 'field', outboundTag: 'c' },
        ],
        balancers: [],
      },
    });
    const impact = planOutboundsDeletion(tt, [0, 2]);
    expect(impact.rules.map((r) => r.index)).toEqual([0, 2]);
    applyOutboundsDeletion(tt, [0, 2]);
    expect(tt.outbounds).toEqual([{ tag: 'b' }]);
    expect(tt.routing!.rules).toEqual([{ type: 'field', outboundTag: 'b' }]);
  });

  it('removes a balancer only when every one of its targets is deleted together', () => {
    const make = () =>
      tpl({
        outbounds: [{ tag: 'a' }, { tag: 'b' }, { tag: 'c' }],
        routing: {
          rules: [{ type: 'field', balancerTag: 'pool' }],
          balancers: [{ tag: 'pool', selector: ['a', 'b'] }],
        },
      });

    const partial = make();
    expect(planOutboundsDeletion(partial, [0]).balancers).toEqual([]);
    applyOutboundsDeletion(partial, [0]);
    expect(partial.routing!.balancers).toEqual([{ tag: 'pool', selector: ['b'] }]);

    const both = make();
    expect(planOutboundsDeletion(both, [0, 1]).balancers).toEqual([
      { tag: 'pool', reason: 'selectorEmptied' },
    ]);
    applyOutboundsDeletion(both, [0, 1]);
    expect(both.routing!.balancers).toEqual([]);
    expect(both.routing!.rules).toEqual([]);
    expect(both.outbounds).toEqual([{ tag: 'c' }]);
  });

  it('clears fallbackTag and dialerProxy for every outbound deleted together', () => {
    const tt = tpl({
      outbounds: [
        { tag: 'a' },
        { tag: 'b' },
        { tag: 'chain-a', streamSettings: { sockopt: { dialerProxy: 'a' } } },
        { tag: 'chain-b', streamSettings: { sockopt: { dialerProxy: 'b' } } },
      ],
      routing: {
        rules: [],
        balancers: [{ tag: 'pool', selector: ['a', 'b', 'keep'], fallbackTag: 'a' }],
      },
    });
    applyOutboundsDeletion(tt, [0, 1]);
    expect(tt.routing!.balancers![0].selector).toEqual(['keep']);
    expect(tt.routing!.balancers![0].fallbackTag).toBe('');
    expect(dialerProxyOf(tt, 'chain-a')).toBeUndefined();
    expect(dialerProxyOf(tt, 'chain-b')).toBeUndefined();
  });

  it('removes both observers when multiple deletions empty every balancer', () => {
    const tt = tpl({
      outbounds: [{ tag: 'lp-out' }, { tag: 'll-out' }],
      routing: {
        rules: [],
        balancers: [
          { tag: 'lp', selector: ['lp-out'], strategy: { type: 'leastPing' } },
          { tag: 'll', selector: ['ll-out'], strategy: { type: 'leastLoad' } },
        ],
      },
      observatory: { subjectSelector: ['lp-out', 'll-out'] },
      burstObservatory: { subjectSelector: ['lp-out', 'll-out'] },
    });
    const impact = planOutboundsDeletion(tt, [0, 1]);
    expect(impact.balancers.map((b) => b.tag)).toEqual(['lp', 'll']);
    expect(impact.observatory).toBe(true);
    expect(impact.burst).toBe(true);
    applyOutboundsDeletion(tt, [0, 1]);
    expect(tt.observatory).toBeUndefined();
    expect(tt.burstObservatory).toBeUndefined();
    expect(tt.routing!.balancers).toEqual([]);
  });

  it('drops untagged outbounds by position without shifting the others', () => {
    const tt = tpl({
      outbounds: [{ protocol: 'freedom' }, { tag: 'a' }, { protocol: 'blackhole' }, { tag: 'b' }],
      routing: { rules: [], balancers: [] },
    });
    applyOutboundsDeletion(tt, [0, 2, 3]);
    expect(tt.outbounds).toEqual([{ tag: 'a' }]);
  });
});

describe('deleting an outbound that shares its reach', () => {
  const pool = (selector: string[], outbounds: unknown[]) =>
    tpl({
      outbounds,
      routing: {
        rules: [{ type: 'field', balancerTag: 'pool' }],
        balancers: [{ tag: 'pool', selector }],
      },
    });

  it.each([
    { name: 'another own outbound', outbounds: [{ tag: 'hk' }, { tag: 'hk-2' }], external: {} },
    {
      name: 'a subscription outbound',
      outbounds: [{ tag: 'hk' }],
      external: { before: [{ tag: 'hk-sub' }] },
    },
    { name: 'a reverse portal', outbounds: [{ tag: 'hk' }], external: { reverseTags: ['hk-r'] } },
  ])('keeps a selector that $name still answers', ({ outbounds, external }) => {
    const tt = pool(['hk'], outbounds);
    expect(planOutboundDeletion(tt, 0, external)).toMatchObject({ rules: [], balancers: [] });
    applyOutboundDeletion(tt, 0, external);
    expect(tt.routing!.balancers).toEqual([{ tag: 'pool', selector: ['hk'] }]);
    expect(tt.routing!.rules).toHaveLength(1);
  });

  it('removes the balancer once nothing answers its prefix any more', () => {
    const tt = pool(['hk-'], [{ tag: 'hk-1' }, { tag: 'de-1' }]);
    expect(planOutboundDeletion(tt, 0).balancers).toEqual([
      { tag: 'pool', reason: 'selectorEmptied' },
    ]);
    applyOutboundDeletion(tt, 0);
    expect(tt.routing).toEqual({ rules: [], balancers: [] });
  });

  it('keeps a selector that matched nothing before the deletion either', () => {
    const tt = pool(['later-'], [{ tag: 'hk-1' }, { tag: 'de-1' }]);
    applyOutboundDeletion(tt, 0);
    expect(tt.routing!.balancers![0].selector).toEqual(['later-']);
  });

  it('deletes only the chosen one of two outbounds with one tag', () => {
    const tt = tpl({
      outbounds: [
        { tag: 'twin', protocol: 'vless' },
        { tag: 'twin', protocol: 'trojan', enabled: false },
        {
          tag: 'chained',
          streamSettings: { sockopt: { dialerProxy: 'twin' } },
        },
      ],
      routing: {
        rules: [{ type: 'field', outboundTag: 'twin' }],
        balancers: [{ tag: 'pool', selector: ['twin'], fallbackTag: 'twin' }],
      },
    });
    expect(planOutboundDeletion(tt, 1)).toMatchObject({
      rules: [],
      balancers: [],
      chained: [],
    });
    applyOutboundDeletion(tt, 1);
    expect(tt.outbounds!.map((o) => o?.protocol)).toEqual(['vless', undefined]);
    expect(dialerProxyOf(tt, 'chained')).toBe('twin');
    expect(tt.routing).toEqual({
      rules: [{ type: 'field', outboundTag: 'twin' }],
      balancers: [{ tag: 'pool', selector: ['twin'], fallbackTag: 'twin' }],
    });
  });
});

describe('a deletion that leaves its tag on a switched-off outbound', () => {
  const pair = () =>
    tpl({
      outbounds: [
        { tag: 'direct' },
        { tag: 'twin' },
        { tag: 'twin', enabled: false },
        { tag: 'chain', streamSettings: { sockopt: { dialerProxy: 'twin' } } },
      ],
      routing: {
        rules: [
          { type: 'field', outboundTag: 'twin' },
          { type: 'field', outboundTag: 'direct' },
          { type: 'field', ruleTag: 'pooled', balancerTag: 'pool' },
        ],
        balancers: [{ tag: 'pool', selector: ['tw'] }],
      },
    });

  it('names what stops working and keeps it for when the other one is switched on', () => {
    const tt = pair();
    expect(planOutboundDeletion(tt, 1, {}, [{ outboundTag: 'twin' }])).toEqual({
      ...emptyImpact(),
      masterRules: 1,
      stopped: { rules: ['#1', 'pooled'], balancers: ['pool'], outbounds: ['chain'] },
    });
    applyOutboundDeletion(tt, 1);
    expect(tt.routing).toEqual(pair().routing);
    expect(tt.outbounds!.map((o) => o.tag)).toEqual(['direct', 'twin', 'chain']);
  });

  it('has nothing to say when the switched-off one goes', () => {
    expect(planOutboundDeletion(pair(), 2)).toEqual(emptyImpact());
  });

  it('does not list a balancer both as removed and as out of use', () => {
    const tt = tpl({
      outbounds: [{ tag: 'a' }, { tag: 'spare', enabled: false }],
      routing: {
        rules: [{ type: 'field', balancerTag: 'pool' }],
        balancers: [{ tag: 'pool', selector: ['a'], fallbackTag: 'spare' }],
      },
    });
    const impact = planOutboundDeletion(tt, 0);
    expect(impact.balancers.map((b) => b.tag)).toEqual(['pool']);
    expect(impact.stopped).toEqual(emptyImpact().stopped);
  });
});

describe('a deletion of the outbound unmatched traffic leaves through', () => {
  const stock = tpl({
    outbounds: [
      { tag: 'direct', protocol: 'freedom' },
      { tag: 'off', protocol: 'socks', enabled: false },
      { protocol: 'blackhole' },
      { tag: 'proxy', protocol: 'socks' },
    ],
    routing: { rules: [], balancers: [] },
  });

  it.each([
    ['the first running one', [0], { tag: '', protocol: 'blackhole' }],
    ['it and the next', [0, 2], { tag: 'proxy', protocol: 'socks' }],
    ['a later one', [2], null],
    ['a switched-off one', [1], null],
  ])('names the new default outbound: %s', (_name, indices, nextDefault) => {
    expect(planOutboundsDeletion(stock, indices).nextDefault).toEqual(nextDefault);
  });

  it('is none while a subscription holds the first place', () => {
    const external = { before: [{ tag: 'sub', protocol: 'vless' }] };
    expect(planOutboundDeletion(stock, 0, external).nextDefault).toBeNull();
  });
});

describe('a deletion that takes no tag away', () => {
  // The dialog lists nothing here, so an observatory the operator wrote by hand has to stay too.
  it.each([
    ['a tag nothing carries', -1],
    ['one of two outbounds with one tag', 1],
    ['an untagged outbound', 3],
  ])('leaves the observatory alone: %s', (_name, index) => {
    const observatory = { subjectSelector: ['twin'], probeInterval: '5m' };
    const tt = tpl({
      outbounds: [{ tag: 'direct' }, { tag: 'twin' }, { tag: 'twin' }, { protocol: 'freedom' }],
      routing: { rules: [], balancers: [] },
      observatory,
    });
    expect(planOutboundDeletion(tt, index)).toEqual(emptyImpact());
    applyOutboundDeletion(tt, index);
    expect(tt.observatory).toEqual(observatory);
  });
});

describe('what a deletion says about chains and master rules', () => {
  it('names the outbounds that lose the hop, wherever it is set', () => {
    const chain = (extra: Record<string, unknown>) => ({
      protocol: 'vless',
      ...extra,
    });
    const tt = tpl({
      outbounds: [
        chain({ tag: 'hop' }),
        chain({
          tag: 'plain',
          streamSettings: { sockopt: { dialerProxy: 'hop' } },
        }),
        chain({
          tag: 'split',
          streamSettings: {
            xhttpSettings: {
              downloadSettings: { sockopt: { dialerproxy: 'hop' } },
            },
          },
        }),
        chain({
          streamSettings: {
            tlsSettings: { echSockopt: { dialerProxy: 'hop' } },
          },
        }),
        chain({
          tag: 'other',
          streamSettings: { sockopt: { dialerProxy: 'plain' } },
        }),
      ],
      routing: { rules: [], balancers: [] },
    });
    expect(planOutboundDeletion(tt, 0).chained).toEqual(['plain', 'split', 'vless']);
    applyOutboundDeletion(tt, 0);
    expect(JSON.stringify(tt.outbounds)).not.toContain('"hop"');
    expect(dialerProxyOf(tt, 'other')).toBe('plain');
  });

  it('does not name a chained outbound that is deleted along with the hop', () => {
    const tt = tpl({
      outbounds: [
        { tag: 'hop' },
        { tag: 'plain', streamSettings: { sockopt: { dialerProxy: 'hop' } } },
      ],
      routing: { rules: [], balancers: [] },
    });
    expect(planOutboundsDeletion(tt, [0, 1]).chained).toEqual([]);
  });

  it('counts the master rules that lose their outbound or balancer', () => {
    const master = [
      { outboundTag: 'hop' },
      { balancerTag: 'pool' },
      { outboundTag: 'direct', balancerTag: 'pool' },
      { outboundTag: 'direct' },
    ];
    const make = () =>
      tpl({
        outbounds: [{ tag: 'hop' }, { tag: 'direct' }],
        routing: { rules: [], balancers: [{ tag: 'pool', selector: ['hop'] }] },
      });
    expect(planOutboundDeletion(make(), 0, {}, master).masterRules).toBe(2);
    expect(planBalancerDeletion(make(), 0, master).masterRules).toBe(1);
  });
});
