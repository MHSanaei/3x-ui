import type { XrayConfigPayload, XraySettingsValue } from '@/schemas/xray';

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

/** What the core runs besides the template, so that a draft can be judged as the core would. */
export interface ExternalOutbounds {
  reverseTags?: readonly string[];
  /** Subscription outbounds placed before and after the template's own. */
  before?: readonly unknown[];
  after?: readonly unknown[];
}

export function externalOutboundsOf(
  config: Partial<XrayConfigPayload> | null | undefined,
): ExternalOutbounds {
  const subscribed = config?.subscriptionOutbounds ?? [];
  const prepended = config?.subscriptionPrependCount ?? 0;
  return {
    reverseTags: config?.runningReverseTags ?? [],
    before: subscribed.slice(0, prepended),
    after: subscribed.slice(prepended),
  };
}

/** What the core stops running after an edit although the template still holds it. */
export interface OutboundLosses {
  rules: string[];
  /** How many rules pushed by a master panel stop with it. */
  masterRules: number;
  balancers: string[];
  outbounds: string[];
}

/** Names an outbound; the tag is empty for an untagged one, which only its protocol can describe. */
export interface OutboundName {
  tag: string;
  protocol: string;
}

export interface OutboundDisableImpact extends OutboundLosses {
  /** The outbound that becomes the default, when this changes which one it is. */
  nextDefault: OutboundName | null;
  /** No outbound would stay enabled. */
  last: boolean;
}

type Raw = Record<string, unknown>;
type RuleTarget = { outboundTag?: unknown; balancerTag?: unknown };

const text = (value: unknown): string => (typeof value === 'string' ? value : '');
// The core also takes a list as one comma-separated string.
const names = (value: unknown): string[] =>
  typeof value === 'string' ? value.split(',') : Array.isArray(value) ? value.map(text) : [];
const list = (value: unknown): Raw[] =>
  Array.isArray(value) ? value.filter((v): v is Raw => !!v && typeof v === 'object') : [];

const isLoopback = (tag: string) => tag.startsWith(BALANCER_LOOPBACK_PREFIX);

/** A rule the panel wrote for a balancer fallback; the routing table neither shows nor numbers it. */
export const isGeneratedRule = (rule: unknown): boolean =>
  names((rule as Raw | null)?.inboundTag).some(isLoopback);

// The config builder reads the switch in any letter case, the last spelling winning.
const switchKeys = (outbound: Raw) =>
  Object.keys(outbound).filter((key) => key.toLowerCase() === 'enabled');

export function isOutboundDisabled(outbound: unknown): boolean {
  const raw = (outbound ?? {}) as Raw;
  const key = switchKeys(raw).at(-1);
  return key !== undefined && raw[key] === false && !isLoopback(text(raw.tag));
}

export function switchOutboundOn(outbound: object): void {
  for (const key of switchKeys(outbound as Raw)) delete (outbound as Raw)[key];
}

/** An outbound that replaces another keeps its switch: only the switch itself turns it back on. */
export function keepOutboundSwitch<T extends object>(previous: unknown, next: T): T {
  return isOutboundDisabled(previous) ? { ...next, enabled: false } : next;
}

export interface DialerProxyRef {
  tag: string;
  /** Points the reference at another tag, or drops it when there is none. */
  set: (tag: string | undefined) => void;
}

// xhttp downloadSettings and ECH carry their own sockopt, so the key is looked up at any depth.
export function dialerProxyRefs(value: unknown): DialerProxyRef[] {
  if (!value || typeof value !== 'object') return [];
  const holder = value as Raw;
  return Object.entries(holder).flatMap(([key, child]) => {
    if (key.toLowerCase() !== 'dialerproxy' || typeof child !== 'string') {
      return dialerProxyRefs(child);
    }
    const set = (tag: string | undefined) => {
      if (tag === undefined) delete holder[key];
      else holder[key] = tag;
    };
    return [{ tag: child, set }];
  });
}

const lostDialerProxy = (outbound: unknown, lost: ReadonlyMap<string, string>): string =>
  dialerProxyRefs(outbound).find((ref) => lost.has(ref.tag))?.tag ?? '';

/** A balancer or observer selector takes every outbound whose tag starts with it. */
export const selectorMatches = (tags: Iterable<string>, selector: string): boolean =>
  [...tags].some((tag) => tag.startsWith(selector));

/** The tags the core knows besides the template's own outbounds. */
export function externalOutboundTags(external: ExternalOutbounds): string[] {
  const subscribed = [...list(external.before), ...list(external.after)].map((o) => text(o.tag));
  return [...(external.reverseTags ?? []), ...subscribed].filter(Boolean);
}

export function resolveOutboundAvailability(
  settings: XraySettingsValue | null | undefined,
  external: ExternalOutbounds = {},
): OutboundAvailability {
  const outbounds = list(settings?.outbounds);
  const rules = list(settings?.routing?.rules).filter((rule) => rule.enabled !== false);
  const balancers = list(settings?.routing?.balancers);
  const lost = new Map<string, string>();
  const lostBalancers = new Set<string>();

  const active = [
    ...list(external.before),
    ...outbounds.filter((outbound) => !isOutboundDisabled(outbound)),
    ...list(external.after),
  ];
  const available = new Set(
    [...(external.reverseTags ?? []), ...active.map((o) => text(o.tag))].filter(Boolean),
  );
  for (const outbound of outbounds) {
    const tag = text(outbound.tag);
    if (tag && isOutboundDisabled(outbound) && !available.has(tag)) lost.set(tag, '');
  }
  if (lost.size === 0) return { outbounds: lost, balancers: lostBalancers };

  const feedsLostBalancer = (tag: string) =>
    isLoopback(tag) &&
    rules.some(
      (rule) => names(rule.inboundTag).includes(tag) && lostBalancers.has(text(rule.balancerTag)),
    );
  const balancerLost = (balancer: Raw) => {
    const fallback = text(balancer.fallbackTag);
    if (available.has(fallback)) return false;
    const selectors = names(balancer.selector);
    if (selectors.some((selector) => selectorMatches(available, selector))) return false;
    return (
      lost.has(fallback) || selectors.some((selector) => selectorMatches(lost.keys(), selector))
    );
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

/**
 * Whether an egress pinned to an outbound's tag still gets one. A balancer owns the tag it shares,
 * so a lost one takes the pin with it even while the outbound runs.
 */
export function isPinnableOutbound(tag: string, availability: OutboundAvailability): boolean {
  return !availability.outbounds.has(tag) && !availability.balancers.has(tag);
}

/** The core reads outboundTag first, so a balancerTag beside it is unused. */
export function lostRuleTarget(rule: RuleTarget, availability: OutboundAvailability): string {
  const outbound = text(rule.outboundTag);
  if (outbound) return availability.outbounds.has(outbound) ? outbound : '';
  const balancer = text(rule.balancerTag);
  return availability.balancers.has(balancer) ? balancer : '';
}

/**
 * Why the core does not run an outbound: the tag it dials through, or '' when it is itself
 * disabled; undefined while it runs. An untagged chain is found by what it dials.
 */
export function outboundLostVia(
  outbound: unknown,
  availability: OutboundAvailability,
): string | undefined {
  if (isOutboundDisabled(outbound)) return '';
  const tag = text((outbound as Raw | null)?.tag);
  return (
    availability.outbounds.get(tag) ??
    (lostDialerProxy(outbound, availability.outbounds) || undefined)
  );
}

/** The outbounds the core runs, in order: the first one is its default. */
export function runningOutbounds<T>(
  outbounds: readonly T[],
  availability: OutboundAvailability,
): T[] {
  return outbounds.filter((outbound) => outboundLostVia(outbound, availability) === undefined);
}

const inCoreOrder = (own: readonly unknown[], external: ExternalOutbounds) =>
  [...(external.before ?? []), ...own, ...(external.after ?? [])] as (Raw | null)[];

const defaultIndex = (ordered: readonly unknown[], availability: OutboundAvailability) =>
  ordered.findIndex((outbound) => outboundLostVia(outbound, availability) === undefined);

export interface DefaultOutbound extends OutboundName {
  /** A subscription holds the first place, so reordering the template cannot change it. */
  subscribed: boolean;
}

/** The outbound the core sends unmatched traffic to: the first one it runs. */
export function effectiveDefaultOutbound(
  settings: XraySettingsValue | null | undefined,
  external: ExternalOutbounds = {},
): DefaultOutbound | null {
  const own = settings?.outbounds ?? [];
  const ordered = inCoreOrder(own, external);
  const index = defaultIndex(ordered, resolveOutboundAvailability(settings, external));
  if (index < 0) return null;
  const ownIndex = index - (external.before?.length ?? 0);
  return {
    tag: text(ordered[index]?.tag),
    protocol: text(ordered[index]?.protocol),
    subscribed: ownIndex < 0 || ownIndex >= own.length,
  };
}

/** Whether the template outbound at this index is the one unmatched traffic leaves through. */
export function isDefaultOutbound(
  settings: XraySettingsValue,
  index: number,
  external: ExternalOutbounds = {},
): boolean {
  const ordered = inCoreOrder(settings.outbounds ?? [], external);
  const running = defaultIndex(ordered, resolveOutboundAvailability(settings, external));
  return running >= 0 && running === index + (external.before?.length ?? 0);
}

/** The stored entry the core uses as its default, for comparing two versions of one template. */
export function defaultOutboundEntry(
  settings: XraySettingsValue,
  external: ExternalOutbounds = {},
): object | undefined {
  const ordered = inCoreOrder(settings.outbounds ?? [], external);
  return (
    ordered[defaultIndex(ordered, resolveOutboundAvailability(settings, external))] ?? undefined
  );
}

/** Names the default outbound after an edit, or null when the edit leaves it as it was. */
export function changedDefault(
  before: object | undefined,
  after: object | undefined,
): OutboundName | null {
  if (!after || after === before) return null;
  const { tag, protocol } = after as Raw;
  return { tag: text(tag), protocol: text(protocol) };
}

const runs = (outbound: unknown, availability: OutboundAvailability) =>
  outboundLostVia(outbound, availability) === undefined;

/** Compares two versions of the template; rules are numbered as the routing table shows `settings`. */
export function outboundLosses(
  settings: XraySettingsValue,
  next: XraySettingsValue,
  external: ExternalOutbounds = {},
  masterRules: readonly RuleTarget[] = [],
): OutboundLosses {
  const before = resolveOutboundAvailability(settings, external);
  const after = resolveOutboundAvailability(next, external);
  const shown = list(settings.routing?.rules).filter((rule) => !isGeneratedRule(rule));
  const stops = (rule: RuleTarget) =>
    !lostRuleTarget(rule, before) && !!lostRuleTarget(rule, after);
  return {
    rules: shown.flatMap((rule, i) =>
      rule.enabled !== false && stops(rule) ? [text(rule.ruleTag).trim() || `#${i + 1}`] : [],
    ),
    masterRules: masterRules.filter(stops).length,
    balancers: [...after.balancers].filter((tag) => !before.balancers.has(tag)),
    outbounds: inCoreOrder(next.outbounds ?? [], external)
      .filter((o) => runs(o, before) && !runs(o, after))
      .filter((o) => !isLoopback(text(o?.tag)))
      .map((o) => text(o?.tag) || text(o?.protocol)),
  };
}

export function planOutboundDisable(
  settings: XraySettingsValue,
  index: number,
  external: ExternalOutbounds = {},
  masterRules: readonly RuleTarget[] = [],
): OutboundDisableImpact {
  const outbounds = settings.outbounds ?? [];
  const next: XraySettingsValue = {
    ...settings,
    outbounds: outbounds.map((o, i) => (i === index ? { ...o, enabled: false } : o)),
  };

  const after = defaultOutboundEntry(next, external);
  return {
    ...outboundLosses(settings, next, external, masterRules),
    nextDefault: changedDefault(defaultOutboundEntry(settings, external), after),
    last: after === undefined,
  };
}
