import type { SubscriptionItem, XrayConfigPayload, XraySettingsValue } from '@/schemas/xray';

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
  /** Tags of disabled subscription outbounds that the provider does not list now. */
  disabledTags?: readonly string[];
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
    disabledTags: (config?.subscriptionUnlistedItems ?? []).map((item) => item.tag),
  };
}

/** Unsaved switches of subscription outbounds, by subscriptionItemId. */
export type SubscriptionSwitches = ReadonlyMap<string, boolean>;

/** Names an item for as long as its subscription lists it; '' when it cannot be told apart. */
export function subscriptionItemId(item: SubscriptionItem | undefined): string {
  return item?.key ? `${item.subscriptionId}/${item.key}` : '';
}

/** The payload as it would read once the switches are saved. */
export function withSubscriptionSwitches<T extends Partial<XrayConfigPayload>>(
  config: T,
  switches: SubscriptionSwitches,
): T {
  if (switches.size === 0) return config;
  const subscriptionOutbounds = (config.subscriptionOutbounds ?? []).map((outbound, i) => {
    const enabled = switches.get(subscriptionItemId(config.subscriptionOutboundItems?.[i]));
    if (enabled === undefined || enabled === !isOutboundDisabled(outbound)) return outbound;
    const { enabled: _stored, ...rest } = outbound as Raw;
    return enabled ? rest : { ...rest, enabled: false };
  });
  const subscriptionUnlistedItems = config.subscriptionUnlistedItems?.filter(
    (item) => !switches.get(subscriptionItemId(item)),
  );
  return { ...config, subscriptionOutbounds, subscriptionUnlistedItems };
}

/** The switches that still differ from what the panel has stored. */
export function pendingSubscriptionSwitches(
  config: Partial<XrayConfigPayload>,
  switches: SubscriptionSwitches,
): Map<string, boolean> {
  const pending = new Map<string, boolean>();
  config.subscriptionOutbounds?.forEach((outbound, i) => {
    const id = subscriptionItemId(config.subscriptionOutboundItems?.[i]);
    const enabled = switches.get(id);
    if (enabled !== undefined && enabled === isOutboundDisabled(outbound)) pending.set(id, enabled);
  });
  config.subscriptionUnlistedItems?.forEach((item) => {
    const id = subscriptionItemId(item);
    if (switches.get(id)) pending.set(id, true);
  });
  return pending;
}

export interface OutboundDisableImpact {
  rules: string[];
  /** How many rules pushed by a master panel stop with it. */
  masterRules: number;
  balancers: string[];
  outbounds: string[];
  /** The outbound that becomes the default, when this changes which one it is. */
  nextDefault: { tag: string; protocol: string } | null;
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

/** The loopback the panel generates for a balancer; an imported outbound may just share its prefix. */
export function isBalancerLoopback(outbound: unknown): boolean {
  const { protocol, tag } = (outbound ?? {}) as Raw;
  return text(protocol).toLowerCase() === 'loopback' && isLoopback(text(tag));
}

// The config builder reads the switch in any letter case, the last spelling winning.
const switchKeys = (outbound: Raw) =>
  Object.keys(outbound).filter((key) => key.toLowerCase() === 'enabled');

export function isOutboundDisabled(outbound: unknown): boolean {
  const raw = (outbound ?? {}) as Raw;
  const key = switchKeys(raw).at(-1);
  return key !== undefined && raw[key] === false && !isBalancerLoopback(raw);
}

export function switchOutboundOn(outbound: object): void {
  for (const key of switchKeys(outbound as Raw)) delete (outbound as Raw)[key];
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
  external: ExternalOutbounds = {},
): OutboundAvailability {
  const outbounds = list(settings?.outbounds);
  const rules = list(settings?.routing?.rules).filter((rule) => rule.enabled !== false);
  const balancers = list(settings?.routing?.balancers);
  const lost = new Map<string, string>();
  const lostBalancers = new Set<string>();

  const everything = [...list(external.before), ...outbounds, ...list(external.after)];
  const active = everything.filter((outbound) => !isOutboundDisabled(outbound));
  const available = new Set(
    [...(external.reverseTags ?? []), ...active.map((o) => text(o.tag))].filter(Boolean),
  );
  const disabled = everything.filter(isOutboundDisabled).map((o) => text(o.tag));
  for (const tag of [...disabled, ...(external.disabledTags ?? [])]) {
    if (tag && !available.has(tag)) lost.set(tag, '');
  }
  if (lost.size === 0) return { outbounds: lost, balancers: lostBalancers };

  const feedsLostBalancer = (outbound: Raw, tag: string) =>
    isBalancerLoopback(outbound) &&
    rules.some(
      (rule) => names(rule.inboundTag).includes(tag) && lostBalancers.has(text(rule.balancerTag)),
    );
  const balancerLost = (balancer: Raw) => {
    const fallback = text(balancer.fallbackTag);
    if (available.has(fallback)) return false;
    const selectors = names(balancer.selector);
    if (selectors.some((selector) => hasPrefix(available, selector))) return false;
    return lost.has(fallback) || selectors.some((selector) => hasPrefix(lost.keys(), selector));
  };

  for (let changed = true; changed;) {
    changed = false;
    for (const outbound of active) {
      const tag = text(outbound.tag);
      if (!tag || lost.has(tag)) continue;
      const via = lostDialerProxy(outbound, lost) || (feedsLostBalancer(outbound, tag) ? tag : '');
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

export interface DefaultOutbound {
  /** Empty for an untagged outbound, which only its protocol can describe. */
  tag: string;
  protocol: string;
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

export function planOutboundDisable(
  settings: XraySettingsValue,
  index: number,
  external: ExternalOutbounds = {},
  masterRules: readonly RuleTarget[] = [],
): OutboundDisableImpact {
  const outbounds = (settings.outbounds ?? []).map((o, i) =>
    i === index ? { ...o, enabled: false } : o,
  );
  const target = (external.before?.length ?? 0) + index;
  return disableImpact(
    { settings, external },
    { settings: { ...settings, outbounds }, external },
    new Set([target]),
    masterRules,
  );
}

/** What switching a subscription outbound off takes with it; next has the switch applied. */
export function planSubscriptionDisable(
  settings: XraySettingsValue,
  external: ExternalOutbounds,
  next: ExternalOutbounds,
  masterRules: readonly RuleTarget[] = [],
): OutboundDisableImpact {
  const listed = inCoreOrder(settings.outbounds ?? [], external);
  const targets = new Set<number>();
  inCoreOrder(settings.outbounds ?? [], next).forEach((outbound, i) => {
    if (isOutboundDisabled(outbound) && !isOutboundDisabled(listed[i])) targets.add(i);
  });
  return disableImpact({ settings, external }, { settings, external: next }, targets, masterRules);
}

interface Draft {
  settings: XraySettingsValue;
  external: ExternalOutbounds;
}

// Both drafts hold the same outbounds in the same places; targets are the places switched off.
function disableImpact(
  from: Draft,
  to: Draft,
  targets: ReadonlySet<number>,
  masterRules: readonly RuleTarget[],
): OutboundDisableImpact {
  const before = resolveOutboundAvailability(from.settings, from.external);
  const after = resolveOutboundAvailability(to.settings, to.external);

  // Rules are numbered the way the routing table shows them, without the generated ones.
  const shown = list(from.settings.routing?.rules).filter(
    (rule) => !(Array.isArray(rule.inboundTag) && rule.inboundTag.map(text).some(isLoopback)),
  );
  const stops = (rule: RuleTarget) =>
    !lostRuleTarget(rule, before) && !!lostRuleTarget(rule, after);
  const rules = shown.flatMap((rule, i) =>
    rule.enabled !== false && stops(rule) ? [text(rule.ruleTag).trim() || `#${i + 1}`] : [],
  );

  // Compared by position in the core's order, since tags can be missing or repeated.
  const listAfter = inCoreOrder(to.settings.outbounds ?? [], to.external);
  const runs = (outbound: unknown, availability: OutboundAvailability) =>
    outboundLostVia(outbound, availability) === undefined;
  const defaultBefore = defaultIndex(
    inCoreOrder(from.settings.outbounds ?? [], from.external),
    before,
  );
  const defaultAfter = defaultIndex(listAfter, after);
  const nextDefault = defaultAfter === defaultBefore ? undefined : listAfter[defaultAfter];

  return {
    rules,
    masterRules: masterRules.filter(stops).length,
    balancers: [...after.balancers].filter((tag) => !before.balancers.has(tag)),
    outbounds: listAfter
      .filter((o, i) => !targets.has(i) && runs(o, before) && !runs(o, after))
      .filter((o) => !isBalancerLoopback(o))
      .map((o) => text(o?.tag) || text(o?.protocol)),
    nextDefault: nextDefault
      ? { tag: text(nextDefault.tag), protocol: text(nextDefault.protocol) }
      : null,
    last: defaultAfter === -1,
  };
}
