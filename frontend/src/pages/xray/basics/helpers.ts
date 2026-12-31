import type { XraySettingsValue } from '@/hooks/useXraySetting';
import {
  dialerProxyRefs,
  externalOutboundTags,
  isDefaultOutbound,
  isOutboundDisabled,
  selectorMatches,
  type ExternalOutbounds,
} from '@/lib/xray/outbound-availability';
import { freedomDomainStrategyFromWire } from '@/lib/xray/outbound-form-adapter';
import { toMatcherEntries } from '../routing/helpers';
import { blockedSettings, directSettings } from './constants';

// Freedom resolves through the socket layer, so the outbound root and its own
// settings only hold legacy aliases the core warns about (infra/conf/xray.go).
const LEGACY_FREEDOM_STRATEGY_KEYS = ['domainStrategy', 'targetStrategy'] as const;

type Outbound = Record<string, unknown>;

// The core lowercases a protocol id before it resolves the handler, so matching
// it exactly would append a second "direct" the core refuses to load.
export function isDirectFreedomOutbound(o: Outbound | undefined): boolean {
  const protocol = o?.protocol;
  return (
    typeof protocol === 'string' && protocol.toLowerCase() === 'freedom' && o?.tag === 'direct'
  );
}

function directFreedom(t: XraySettingsValue | null): Outbound | undefined {
  return t?.outbounds?.find((o) => isDirectFreedomOutbound(o)) as Outbound | undefined;
}

export function directFreedomStrategy(t: XraySettingsValue | null): string {
  const outbound = directFreedom(t);
  if (!outbound) return 'AsIs';
  return freedomDomainStrategyFromWire(outbound) || 'AsIs';
}

// The core refuses to load two outbounds sharing a tag, so a "direct" held by
// a non-freedom egress keeps it and the Basics controls have nothing to edit.
export function isDirectTagTaken(t: XraySettingsValue | null): boolean {
  return !directFreedom(t) && !!t?.outbounds?.some((o) => o?.tag === 'direct');
}

export function ensureDirectFreedomOutbound(t: XraySettingsValue): Outbound | undefined {
  if (!Array.isArray(t.outbounds)) t.outbounds = [];
  const found = directFreedom(t);
  if (found) return found;
  if (isDirectTagTaken(t)) return undefined;
  const created: Outbound = { protocol: 'freedom', tag: 'direct', settings: {} };
  t.outbounds.push(created as never);
  return created;
}

export function setDirectFreedomStrategy(t: XraySettingsValue, next: string): void {
  const ob = ensureDirectFreedomOutbound(t);
  if (!ob) return;
  // Drop the legacy placements, or the loader keeps warning and the core keeps
  // preferring the root key it resets over the sockopt value set here.
  const settings = (ob.settings ?? {}) as Outbound;
  for (const key of LEGACY_FREEDOM_STRATEGY_KEYS) delete settings[key];
  ob.settings = settings;
  const stream = (ob.streamSettings ?? {}) as Outbound;
  const sockopt = (stream.sockopt ?? {}) as Outbound;
  if (next === 'AsIs') delete sockopt.domainStrategy;
  else sockopt.domainStrategy = next;
  if (Object.keys(sockopt).length === 0) delete stream.sockopt;
  else stream.sockopt = sockopt;
  if (Object.keys(stream).length === 0) delete ob.streamSettings;
  else ob.streamSettings = stream;
}

type Rule = Record<string, unknown>;

// Basic Routing speaks for all traffic, so a rule narrowed by any other key, switched off or
// named by someone belongs to its author.
function isBasicRule(rule: Rule | null | undefined, outboundTag: string, property: string) {
  if (!rule || rule.outboundTag !== outboundTag || rule.enabled === false) return false;
  if (rule[property] == null) return false;
  const basicKeys = ['type', 'enabled', 'outboundTag', property];
  return Object.entries(rule).every(
    ([key, value]) => basicKeys.includes(key) || value == null || value === '',
  );
}

export function ruleGetter(
  t: XraySettingsValue | null,
  outboundTag: string,
  property: string,
): string[] {
  const rules = (t?.routing?.rules ?? []) as Rule[];
  return rules
    .filter((rule) => isBasicRule(rule, outboundTag, property))
    .flatMap((rule) => toMatcherEntries(rule[property]));
}

export function ruleSetter(
  t: XraySettingsValue,
  outboundTag: string,
  property: string,
  data: string[],
): void {
  if (!t.routing) return;
  const rules = (t.routing.rules ?? []) as Rule[];
  const own = rules.find((rule) => isBasicRule(rule, outboundTag, property));
  const next = rules.filter((rule) => rule === own || !isBasicRule(rule, outboundTag, property));
  if (own && data.length > 0) own[property] = data;
  else if (own) next.splice(next.indexOf(own), 1);
  else if (data.length > 0) next.push({ type: 'field', outboundTag, [property]: data });
  t.routing.rules = next as typeof t.routing.rules;
}

export function syncOutbound(
  t: XraySettingsValue,
  tag: string,
  settings: Record<string, unknown>,
  external?: ExternalOutbounds,
) {
  if (!t.outbounds || !t.routing) return;
  const rules = t.routing.rules || [];
  const haveRules = rules.some((r) => r?.outboundTag === tag);
  const idx = t.outbounds.findIndex((o) => o?.tag === tag);
  // The default is the first outbound the core runs, which a disabled one ahead of it moves.
  if (!haveRules && idx > 0 && !isDefaultOutbound(t, idx, external)) t.outbounds.splice(idx, 1);
  if (haveRules && idx < 0) t.outbounds.push(settings as never);
}

export function setDefaultOutboundTag(t: XraySettingsValue, tag: string): void {
  if (!tag) return;
  if (!Array.isArray(t.outbounds)) t.outbounds = [];
  const idx = t.outbounds.findIndex((o) => o?.tag === tag);
  if (idx < 0) {
    if (tag === 'direct') t.outbounds.push(directSettings as never);
    else if (tag === 'blocked') t.outbounds.push(blockedSettings as never);
    else return;
    const newIdx = t.outbounds.length - 1;
    const [moved] = t.outbounds.splice(newIdx, 1);
    t.outbounds.unshift(moved);
  } else if (idx > 0) {
    const [moved] = t.outbounds.splice(idx, 1);
    t.outbounds.unshift(moved);
  }
}

// A selector is a tag prefix: it stays while it matches something, and the renamed outbound joins
// under its new tag when the prefix no longer reaches it.
function renameInSelector(
  selector: string[],
  oldTag: string,
  newTag: string,
  otherTags: string[],
): string[] {
  const next = selector.flatMap((entry) => {
    if (!oldTag.startsWith(entry)) return [entry];
    const reachesNew = newTag.startsWith(entry);
    if (selectorMatches(otherTags, entry)) return reachesNew ? [entry] : [entry, newTag];
    return reachesNew && entry !== oldTag ? [entry] : [newTag];
  });
  return [...new Set(next)];
}

/** Repoints what named an outbound; call it once the outbound itself carries the new tag. */
export function propagateOutboundTagRename(
  t: XraySettingsValue,
  oldTag: string,
  newTag: string,
  external: ExternalOutbounds = {},
): void {
  if (!oldTag || !newTag || oldTag === newTag) return;

  const externalTags = externalOutboundTags(external);
  const outbounds = (Array.isArray(t.outbounds) ? t.outbounds : []) as (Outbound | null)[];
  const stillRuns = (o: Outbound | null) => o?.tag === oldTag && !isOutboundDisabled(o);
  if (externalTags.includes(oldTag) || outbounds.some(stillRuns)) return;

  for (const rule of Array.isArray(t.routing?.rules) ? t.routing.rules : []) {
    if (rule?.outboundTag === oldTag) rule.outboundTag = newTag;
  }

  const ownTags = outbounds.map((o) => o?.tag);
  const otherTags = [...externalTags, ...ownTags].filter(
    (tag): tag is string => typeof tag === 'string' && tag !== '' && tag !== newTag,
  );
  const repoint = (holder: unknown, key: 'selector' | 'subjectSelector') => {
    const list = (holder as Outbound | null | undefined)?.[key];
    if (!Array.isArray(list)) return;
    (holder as Outbound)[key] = renameInSelector(list, oldTag, newTag, otherTags);
  };
  for (const balancer of Array.isArray(t.routing?.balancers) ? t.routing.balancers : []) {
    if (balancer?.fallbackTag === oldTag) balancer.fallbackTag = newTag;
    repoint(balancer, 'selector');
  }
  repoint(t.observatory, 'subjectSelector');
  repoint(t.burstObservatory, 'subjectSelector');

  for (const ref of outbounds.flatMap(dialerProxyRefs)) {
    if (ref.tag === oldTag) ref.set(newTag);
  }

  const geodata = t.geodata as Outbound | null | undefined;
  if (geodata?.outbound === oldTag) geodata.outbound = newTag;
}
