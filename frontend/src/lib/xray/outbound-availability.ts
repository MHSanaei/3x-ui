import type { XraySettingsValue } from '@/schemas/xray';

export const BALANCER_LOOPBACK_PREFIX = '_bl_';

/**
 * What a disabled outbound takes with it at runtime. The rules mirror
 * suppressUnavailableTargets in internal/web/service/xray_disabled_outbounds.go.
 */
export interface OutboundAvailability {
  /** Each unavailable outbound tag, with the tag it dials through, or '' when it is itself disabled. */
  outbounds: ReadonlyMap<string, string>;
  balancers: ReadonlySet<string>;
}

export interface OutboundDisableImpact {
  rules: string[];
  /** How many rules pushed by a master panel stop with it. */
  masterRules: number;
  balancers: string[];
  outbounds: string[];
  /** The outbound that becomes the default, when the current default is lost. */
  nextDefault: string;
  /** No outbound would stay enabled. */
  last: boolean;
}

type Raw = Record<string, unknown>;
type RuleTarget = { outboundTag?: unknown; balancerTag?: unknown };

const text = (value: unknown): string => (typeof value === 'string' ? value : '');
const list = (value: unknown): Raw[] =>
  Array.isArray(value) ? value.filter((v): v is Raw => !!v && typeof v === 'object') : [];

const isLoopback = (tag: string) => tag.startsWith(BALANCER_LOOPBACK_PREFIX);

export function isOutboundDisabled(outbound: unknown): boolean {
  const { enabled, tag } = (outbound ?? {}) as Raw;
  return enabled === false && !isLoopback(text(tag));
}

/** An outbound that replaces another keeps its switch: only the switch itself turns it back on. */
export function keepOutboundSwitch<T extends object>(previous: unknown, next: T): T {
  return isOutboundDisabled(previous) ? { ...next, enabled: false } : next;
}

// xhttp downloadSettings and ECH carry their own sockopt, so the key is looked up at any depth.
function lostDialerProxy(value: unknown, lost: ReadonlyMap<string, string>): string {
  if (!value || typeof value !== 'object') return '';
  for (const [key, child] of Object.entries(value)) {
    if (key.toLowerCase() === 'dialerproxy' && typeof child === 'string' && lost.has(child)) {
      return child;
    }
    const nested = lostDialerProxy(child, lost);
    if (nested) return nested;
  }
  return '';
}

const hasPrefix = (tags: Iterable<string>, prefix: string) =>
  [...tags].some((tag) => tag.startsWith(prefix));

export function resolveOutboundAvailability(
  settings: XraySettingsValue | null | undefined,
  externalTags: readonly string[] = [],
): OutboundAvailability {
  const outbounds = list(settings?.outbounds);
  const rules = list(settings?.routing?.rules).filter((rule) => rule.enabled !== false);
  const balancers = list(settings?.routing?.balancers);
  const lost = new Map<string, string>();
  const lostBalancers = new Set<string>();

  const active = outbounds.filter((outbound) => !isOutboundDisabled(outbound));
  const available = new Set([...externalTags, ...active.map((o) => text(o.tag))].filter(Boolean));
  for (const outbound of outbounds) {
    const tag = text(outbound.tag);
    if (tag && isOutboundDisabled(outbound) && !available.has(tag)) lost.set(tag, '');
  }
  if (lost.size === 0) return { outbounds: lost, balancers: lostBalancers };

  const feedsLostBalancer = (tag: string) =>
    isLoopback(tag) &&
    rules.some(
      (rule) =>
        Array.isArray(rule.inboundTag) &&
        rule.inboundTag.includes(tag) &&
        lostBalancers.has(text(rule.balancerTag)),
    );
  const balancerLost = (balancer: Raw) => {
    const fallback = text(balancer.fallbackTag);
    if (fallback && !lost.has(fallback)) return false;
    const selectors = Array.isArray(balancer.selector) ? balancer.selector.map(text) : [];
    if (selectors.some((selector) => hasPrefix(available, selector))) return false;
    return selectors.some((selector) => hasPrefix(lost.keys(), selector));
  };

  for (let changed = true; changed;) {
    changed = false;
    for (const outbound of active) {
      const tag = text(outbound.tag);
      if (!tag || lost.has(tag)) continue;
      const via = lostDialerProxy(outbound, lost) || (feedsLostBalancer(tag) ? tag : '');
      if (!via) continue;
      lost.set(tag, via);
      available.delete(tag);
      changed = true;
    }
    for (const balancer of balancers) {
      const tag = text(balancer.tag);
      if (tag && !lostBalancers.has(tag) && balancerLost(balancer)) {
        lostBalancers.add(tag);
        changed = true;
      }
    }
  }
  return { outbounds: lost, balancers: lostBalancers };
}

/** The core reads outboundTag first, so a balancerTag beside it is unused. */
export function lostRuleTarget(rule: RuleTarget, availability: OutboundAvailability): string {
  const outbound = text(rule.outboundTag);
  if (outbound) return availability.outbounds.has(outbound) ? outbound : '';
  const balancer = text(rule.balancerTag);
  return availability.balancers.has(balancer) ? balancer : '';
}

/** The outbounds the core runs, in order: the first one is its default. */
export function runningOutbounds<T>(
  outbounds: readonly T[],
  availability: OutboundAvailability,
): T[] {
  return outbounds.filter(
    (outbound) =>
      !isOutboundDisabled(outbound) &&
      !availability.outbounds.has(text((outbound as Raw | null)?.tag)),
  );
}

export function planOutboundDisable(
  settings: XraySettingsValue,
  index: number,
  externalTags: readonly string[] = [],
  masterRules: readonly RuleTarget[] = [],
): OutboundDisableImpact {
  const outbounds = settings.outbounds ?? [];
  const next: XraySettingsValue = {
    ...settings,
    outbounds: outbounds.map((o, i) => (i === index ? { ...o, enabled: false } : o)),
  };
  const before = resolveOutboundAvailability(settings, externalTags);
  const after = resolveOutboundAvailability(next, externalTags);
  const isNew = (tag: string) => tag !== '' && !isLoopback(tag) && tag !== outbounds[index]?.tag;

  // Rules are numbered the way the routing table shows them, without the generated ones.
  const shown = list(settings.routing?.rules).filter(
    (rule) => !(Array.isArray(rule.inboundTag) && rule.inboundTag.map(text).some(isLoopback)),
  );
  const stops = (rule: RuleTarget) =>
    !lostRuleTarget(rule, before) && !!lostRuleTarget(rule, after);
  const rules = shown.flatMap((rule, i) =>
    rule.enabled !== false && stops(rule) ? [text(rule.ruleTag).trim() || `#${i + 1}`] : [],
  );
  const running = runningOutbounds(next.outbounds ?? [], after);
  const defaultBefore = runningOutbounds(outbounds, before)[0]?.tag ?? '';
  const defaultAfter = running[0]?.tag ?? '';
  return {
    rules,
    masterRules: masterRules.filter(stops).length,
    balancers: [...after.balancers].filter((tag) => !before.balancers.has(tag)),
    outbounds: [...after.outbounds.keys()].filter(
      (tag) => isNew(tag) && !before.outbounds.has(tag),
    ),
    nextDefault: defaultAfter !== defaultBefore ? defaultAfter : '',
    last: running.length === 0,
  };
}
