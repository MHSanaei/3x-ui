import type { XraySettingsValue } from '@/hooks/useXraySetting';
import type { BalancerObject, RuleObject } from '@/schemas/routing';
import {
  changedDefault,
  defaultOutboundEntry,
  dialerProxyRefs,
  externalOutboundTags,
  isGeneratedRule,
  outboundLosses,
  selectorMatches,
  type ExternalOutbounds,
  type OutboundLosses,
  type OutboundName,
} from '@/lib/xray/outbound-availability';
import { syncObservatories } from './balancers/balancer-helpers';
import { loopbackTagFor } from './balancers/balancer-loopback';

// A dangling balancerTag stops the core and a dangling outboundTag closes the traffic it matches,
// so a deletion repairs, in the same edit, everything that named what it removes.

export type RuleFate = 'removed' | 'modified';

export interface RuleImpact {
  index: number;
  label: string;
  fate: RuleFate;
  keeps?: string;
}

export interface BalancerImpact {
  tag: string;
  reason: 'selectorEmptied';
}

export interface DeletionImpact {
  rules: RuleImpact[];
  balancers: BalancerImpact[];
  /** Balancers that stay but fall back to nothing from now on. */
  fallbacks: string[];
  observatory: boolean;
  burst: boolean;
  /** How many rules pushed by a master panel lose their target. */
  masterRules: number;
  /** Outbounds that dialled through a deleted one and connect directly from now on. */
  chained: string[];
  /** What stays but stops, because only a switched-off outbound still carries what it names. */
  stopped: Omit<OutboundLosses, 'masterRules'>;
  /** The outbound that becomes the default, when this changes which one it is. */
  nextDefault: OutboundName | null;
}

export const emptyImpact = (): DeletionImpact => ({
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

/** What one edit takes away: the tags nothing carries afterwards, and the tags still there. */
interface Removal {
  outbounds: ReadonlySet<string>;
  balancers: ReadonlySet<string>;
  remaining: readonly string[];
}

function ruleList(tt: XraySettingsValue): RuleObject[] {
  const r = tt.routing?.rules;
  return Array.isArray(r) ? r : [];
}

function balancerList(tt: XraySettingsValue): BalancerObject[] {
  const b = tt.routing?.balancers;
  return Array.isArray(b) ? b : [];
}

function outboundTagAt(tt: XraySettingsValue, index: number): string {
  const o = tt.outbounds?.[index];
  return typeof o?.tag === 'string' ? o.tag : '';
}

function balancerTagAt(tt: XraySettingsValue, index: number): string {
  const b = balancerList(tt)[index];
  return typeof b?.tag === 'string' ? b.tag : '';
}

function ruleLabel(rule: RuleObject, row: number): string {
  const tag = typeof rule.ruleTag === 'string' ? rule.ruleTag.trim() : '';
  return tag || `#${row}`;
}

// A selector entry is a tag prefix; it goes only when all it matched is deleted.
const keptSelector = (
  selector: string[],
  removed: Iterable<string>,
  remaining: Iterable<string>,
): string[] =>
  selector.filter((entry) => selectorMatches(remaining, entry) || !selectorMatches(removed, entry));

/** Balancers whose selector is left empty once `removed` are gone. */
function balancersEmptiedBy(
  tt: XraySettingsValue,
  removed: ReadonlySet<string>,
  remaining: readonly string[],
): string[] {
  return balancerList(tt).flatMap((b) => {
    const selector = Array.isArray(b?.selector) ? b.selector : [];
    if (!b?.tag || selector.length === 0) return [];
    return keptSelector(selector, removed, remaining).length === 0 ? [b.tag] : [];
  });
}

/**
 * How a deletion affects one rule, for the preview and the edit alike: null when untouched, else
 * `keeps` names the surviving destination, or is '' when none is left and the rule must go.
 */
function classifyRule(
  rule: RuleObject,
  removal: Removal,
): { losesOut: boolean; losesBal: boolean; keeps: string } | null {
  const out = typeof rule?.outboundTag === 'string' ? rule.outboundTag : '';
  const bal = typeof rule?.balancerTag === 'string' ? rule.balancerTag : '';
  const losesOut = out !== '' && removal.outbounds.has(out);
  const losesBal = bal !== '' && removal.balancers.has(bal);
  if (!losesOut && !losesBal) return null;
  const keptOut = out !== '' && !losesOut ? out : '';
  const keptBal = bal !== '' && !losesBal ? bal : '';
  return { losesOut, losesBal, keeps: keptOut || keptBal };
}

function ruleImpacts(tt: XraySettingsValue, removal: Removal): RuleImpact[] {
  const impacts: RuleImpact[] = [];
  let row = 0;
  ruleList(tt).forEach((rule, index) => {
    if (isGeneratedRule(rule)) return;
    row += 1;
    const verdict = classifyRule(rule, removal);
    if (!verdict) return;
    const label = ruleLabel(rule, row);
    impacts.push(
      verdict.keeps
        ? { index, label, fate: 'modified', keeps: verdict.keeps }
        : { index, label, fate: 'removed' },
    );
  });
  return impacts;
}

const losesFallback = (balancer: BalancerObject, removal: Removal): boolean =>
  typeof balancer?.fallbackTag === 'string' && removal.outbounds.has(balancer.fallbackTag);

function applyCleanup(tt: XraySettingsValue, removal: Removal): void {
  if (removal.outbounds.size === 0 && removal.balancers.size === 0) return;

  if (tt.routing && Array.isArray(tt.routing.rules)) {
    const next: RuleObject[] = [];
    for (const rule of tt.routing.rules) {
      const verdict = classifyRule(rule, removal);
      if (!verdict) {
        next.push(rule);
        continue;
      }
      if (verdict.losesOut) delete rule.outboundTag;
      if (verdict.losesBal) delete rule.balancerTag;
      if (verdict.keeps) next.push(rule);
    }
    tt.routing.rules = next;
  }

  if (tt.routing && Array.isArray(tt.routing.balancers)) {
    const survivors: BalancerObject[] = [];
    for (const balancer of tt.routing.balancers) {
      if (!balancer) continue;
      if (removal.balancers.has(balancer.tag)) continue;
      if (Array.isArray(balancer.selector)) {
        balancer.selector = keptSelector(balancer.selector, removal.outbounds, removal.remaining);
      }
      if (losesFallback(balancer, removal)) balancer.fallbackTag = '';
      survivors.push(balancer);
    }
    tt.routing.balancers = survivors;
  }

  for (const ref of (tt.outbounds ?? []).flatMap(dialerProxyRefs)) {
    if (removal.outbounds.has(ref.tag)) ref.set(undefined);
  }

  syncObservatories(tt);
}

const copyOf = (tt: XraySettingsValue) => JSON.parse(JSON.stringify(tt)) as XraySettingsValue;

type RuleTarget = Pick<RuleObject, 'outboundTag' | 'balancerTag'>;

/** A master's rule is stored elsewhere and skipped by the core config once its target is gone. */
const lostMasterRules = (rules: readonly RuleTarget[], removal: Removal): number =>
  rules.filter((rule) =>
    rule.outboundTag
      ? removal.outbounds.has(rule.outboundTag)
      : removal.balancers.has(rule.balancerTag ?? ''),
  ).length;

function impactOf(
  tt: XraySettingsValue,
  removal: Removal,
  masterRules: readonly RuleTarget[],
): DeletionImpact {
  const after = copyOf(tt);
  applyCleanup(after, removal);
  return {
    ...emptyImpact(),
    rules: ruleImpacts(tt, removal),
    fallbacks: balancerList(tt)
      .filter((b) => losesFallback(b, removal) && !removal.balancers.has(b.tag))
      .map((b) => b.tag),
    observatory: !!tt.observatory && !after.observatory,
    burst: !!tt.burstObservatory && !after.burstObservatory,
    masterRules: lostMasterRules(masterRules, removal),
  };
}

const balancerRemoval = (tag: string): Removal => ({
  outbounds: new Set(),
  balancers: new Set([tag]),
  remaining: [],
});

export function planBalancerDeletion(
  tt: XraySettingsValue,
  index: number,
  masterRules: readonly RuleTarget[] = [],
): DeletionImpact {
  const tag = balancerTagAt(tt, index);
  return tag ? impactOf(tt, balancerRemoval(tag), masterRules) : emptyImpact();
}

export function applyBalancerDeletion(tt: XraySettingsValue, index: number): void {
  const tag = balancerTagAt(tt, index);
  if (!tag) {
    if (tt.routing && Array.isArray(tt.routing.balancers)) tt.routing.balancers.splice(index, 1);
    syncObservatories(tt);
    return;
  }
  applyCleanup(tt, balancerRemoval(tag));
}

/** Drops the outbounds at `indices` and says what goes with them; tags can be repeated or missing. */
function takeOutbounds(
  tt: XraySettingsValue,
  indices: number[],
  external: ExternalOutbounds,
): Removal {
  const doomed = new Set(indices);
  const tags = (tt.outbounds ?? []).map((_, index) => outboundTagAt(tt, index));
  const loopbacks = new Set<string>();
  for (;;) {
    const goes = (tag: string, index: number) => doomed.has(index) || loopbacks.has(tag);
    const kept = tags.filter((tag, index) => tag !== '' && !goes(tag, index));
    const remaining = [...kept, ...externalOutboundTags(external)];
    const gone = tags.filter((tag, i) => tag !== '' && goes(tag, i) && !remaining.includes(tag));
    const outbounds = new Set([...gone, ...loopbacks]);
    const balancers = new Set(balancersEmptiedBy(tt, outbounds, remaining));
    // A removed balancer is no longer reachable as a fallback either, which can empty another one.
    const unreachable = [...balancers].map(loopbackTagFor).filter((tag) => !loopbacks.has(tag));
    if (unreachable.length === 0) {
      if (tt.outbounds) tt.outbounds = tt.outbounds.filter((_, i) => !goes(tags[i], i));
      return { outbounds, balancers, remaining };
    }
    for (const tag of unreachable) loopbacks.add(tag);
  }
}

/** Impact of deleting several outbounds in one edit; a balancer is removed only if all its targets go. */
export function planOutboundsDeletion(
  tt: XraySettingsValue,
  indices: number[],
  external: ExternalOutbounds = {},
  masterRules: readonly RuleTarget[] = [],
): DeletionImpact {
  const next = copyOf(tt);
  const previousDefault = defaultOutboundEntry(next, external);
  const removal = takeOutbounds(next, indices, external);
  const impact = impactOf(next, removal, masterRules);
  const chained = (next.outbounds ?? [])
    .filter((o) => dialerProxyRefs(o).some((ref) => removal.outbounds.has(ref.tag)))
    .map((o) => o?.tag || String(o?.protocol ?? ''));
  applyCleanup(next, removal);
  const { masterRules: stoppedMasterRules, ...stopped } = outboundLosses(
    tt,
    next,
    external,
    masterRules,
  );
  return {
    ...impact,
    balancers: [...removal.balancers].map((tag) => ({ tag, reason: 'selectorEmptied' as const })),
    masterRules: impact.masterRules + stoppedMasterRules,
    chained,
    stopped,
    nextDefault: changedDefault(previousDefault, defaultOutboundEntry(next, external)),
  };
}

export function applyOutboundsDeletion(
  tt: XraySettingsValue,
  indices: number[],
  external: ExternalOutbounds = {},
): void {
  applyCleanup(tt, takeOutbounds(tt, indices, external));
}

export function planOutboundDeletion(
  tt: XraySettingsValue,
  index: number,
  external: ExternalOutbounds = {},
  masterRules: readonly RuleTarget[] = [],
): DeletionImpact {
  return planOutboundsDeletion(tt, [index], external, masterRules);
}

export function applyOutboundDeletion(
  tt: XraySettingsValue,
  index: number,
  external: ExternalOutbounds = {},
): void {
  applyOutboundsDeletion(tt, [index], external);
}
