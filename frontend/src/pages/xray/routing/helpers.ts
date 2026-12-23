import { splitCsv, splitMatcherCsv } from '@/lib/xray/csv';
import type { RoutingRule } from './RuleFormModal';
import type { RuleRow } from './types';

export function arrJoin(v: unknown): string | undefined {
  if (v == null) return undefined;
  if (Array.isArray(v)) return v.join(',');
  return String(v);
}

export interface RuleAliasFields {
  domain?: unknown;
  domains?: unknown;
  sourceIP?: unknown;
  source?: unknown;
}

/**
 * Resolve the effective domain matcher using Xray's `infra/conf/router.go`
 * precedence: `domain` is parsed first and overwritten by `domains` whenever
 * `domains` is non-null (including an explicit empty array `[]`).
 */
export function resolveEffectiveRuleDomain(rule: RuleAliasFields): unknown {
  return rule.domains ?? rule.domain;
}

/**
 * Resolve the effective source matcher using Xray's `infra/conf/router.go`
 * precedence: `sourceIP` wins whenever non-null (including an explicit empty
 * array `[]`), falling back to `source` only when `sourceIP` is null/absent.
 */
export function resolveEffectiveRuleSource(rule: RuleAliasFields): unknown {
  return rule.sourceIP ?? rule.source;
}

/**
 * Translate a table row's positional index into that rule's index in the full,
 * unfiltered routing.rules array. The table hides balancer-loopback rules but
 * keeps each visible row's original index in `key`, so any handler that mutates
 * routing.rules must map the positional index back through `key` or it operates
 * on the wrong rule once a hidden loopback precedes it.
 */
export function originalRuleIndex(rows: RuleRow[], positionalIndex: number): number {
  const row = rows[positionalIndex];
  return row ? row.key : positionalIndex;
}

export function csv(value?: string): string[] {
  return splitCsv(value);
}

export { splitMatcherCsv };

/**
 * Decode a stored matcher value following Xray-core's `StringList.UnmarshalJSON`
 * (`infra/conf/common.go`): arrays keep each entry verbatim (including `""`),
 * while stored strings split literally on `,` (so `""` decodes to `[""]`)
 * without trimming whitespace or honoring `{...}`/`\\`.
 */
export function toMatcherEntries(value: unknown): string[] {
  if (value == null) return [];
  if (Array.isArray(value)) return value.map((v) => String(v));
  return String(value).split(',');
}

export function chipPreviewParts(parts: string[]): string {
  if (parts.length === 0) return '';
  if (parts.length === 1) return parts[0];
  return `${parts[0]} +${parts.length - 1}`;
}

export function chipPreview(value?: string): string {
  return chipPreviewParts(splitMatcherCsv(value));
}

/** Same lookup as RuleFormModal inbound select: remark first, else tag. */
export function buildRemarkByTag(
  options: Array<{ tag?: string; remark?: string }>,
): Record<string, string> {
  const map: Record<string, string> = {};
  for (const ib of options) {
    if (ib.tag) map[ib.tag] = ib.remark?.trim() || ib.tag;
  }
  return map;
}

/** Format a single inbound tag as `tag (remark)`, or just `tag` when no distinct remark. */
export function formatInboundTag(tag: string, remarkByTag: Record<string, string> = {}): string {
  const label = remarkByTag[tag]?.trim();
  if (!label || label === tag) return tag;
  return `${tag} (${label})`;
}

/**
 * Formatted inbound entries — `tag (remark)` when a distinct remark exists, else
 * `tag`. Returns an array (not a joined string) so callers never have to re-split
 * on commas, which a remark may legitimately contain.
 */
export function formatInboundTagList(
  tags?: string,
  remarkByTag: Record<string, string> = {},
): string[] {
  return csv(tags).map((tag) => formatInboundTag(tag, remarkByTag));
}

export function inboundTagsDisplayTitle(
  tags?: string,
  remarkByTag: Record<string, string> = {},
): string | undefined {
  const list = formatInboundTagList(tags, remarkByTag);
  return list.length > 0 ? list.join(', ') : undefined;
}

export function inboundTagChipPreview(
  tags?: string,
  remarkByTag: Record<string, string> = {},
): string {
  return chipPreviewParts(formatInboundTagList(tags, remarkByTag));
}

export function toRuleRow(rule: RoutingRule, key: number): RuleRow {
  const row: RuleRow = { key };
  row.enabled = rule.enabled !== false;
  row.domain = arrJoin(resolveEffectiveRuleDomain(rule));
  row.ip = arrJoin(rule.ip);
  row.port = rule.port != null ? String(rule.port) : undefined;
  row.sourcePort = rule.sourcePort != null ? String(rule.sourcePort) : undefined;
  row.vlessRoute = rule.vlessRoute != null ? String(rule.vlessRoute) : undefined;
  row.network = arrJoin(rule.network);
  row.sourceIP = arrJoin(resolveEffectiveRuleSource(rule));
  row.user = arrJoin(rule.user);
  row.inboundTag = arrJoin(rule.inboundTag);
  row.protocol = arrJoin(rule.protocol);
  if (rule.attrs && typeof rule.attrs === 'object' && !Array.isArray(rule.attrs)) {
    row.attrs = JSON.stringify(rule.attrs, null, 2);
  }
  row.localIP = arrJoin(rule.localIP);
  row.localPort = rule.localPort != null ? String(rule.localPort) : undefined;
  row.process = arrJoin(rule.process);
  row.localOS = arrJoin(rule.localOS);
  row.ruleTag = rule.ruleTag || undefined;
  row.webhook = rule.webhook?.url || undefined;
  row.comment = rule.comment || undefined;
  row.outboundTag = rule.outboundTag;
  row.balancerTag = rule.balancerTag;
  return row;
}

/** The internal api rule (stats traffic) — its enabled state must stay locked on. */
export function isApiRule(rule: { outboundTag?: string; inboundTag?: string | string[] }): boolean {
  if (rule.outboundTag !== 'api') return false;
  const tags = Array.isArray(rule.inboundTag) ? rule.inboundTag : csv(rule.inboundTag);
  return tags.includes('api');
}

export function ruleCriteriaChips(rule: RuleRow) {
  const chips: { label: string; value?: string }[] = [];
  if (rule.domain) chips.push({ label: 'Domain', value: rule.domain });
  if (rule.ip) chips.push({ label: 'IP', value: rule.ip });
  if (rule.port) chips.push({ label: 'Port', value: rule.port });
  if (rule.sourceIP) chips.push({ label: 'Src IP', value: rule.sourceIP });
  if (rule.sourcePort) chips.push({ label: 'Src Port', value: rule.sourcePort });
  if (rule.network) chips.push({ label: 'L4', value: rule.network.toUpperCase() });
  if (rule.protocol) chips.push({ label: 'Protocol', value: rule.protocol });
  if (rule.user) chips.push({ label: 'User', value: rule.user });
  if (rule.vlessRoute) chips.push({ label: 'VLESS', value: rule.vlessRoute });
  if (rule.localIP) chips.push({ label: 'Local IP', value: rule.localIP });
  if (rule.localPort) chips.push({ label: 'Local Port', value: rule.localPort });
  if (rule.process) chips.push({ label: 'Process', value: rule.process });
  if (rule.localOS) chips.push({ label: 'OS', value: rule.localOS });
  if (rule.ruleTag) chips.push({ label: 'Tag', value: rule.ruleTag });
  if (rule.webhook) chips.push({ label: 'Webhook', value: rule.webhook });
  return chips;
}
