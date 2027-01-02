import React from 'react';
import type {
  GroupedGroupSpec,
  GroupedRoutingConfig,
  GroupedRuleSpec,
  RemoteDNSConfig,
  RemoteDNSRule,
  RemoteRoutingConfig,
  StandardRoutingConfig,
} from '@/generated/types';

export type RiftStandardRouting = StandardRoutingConfig;
export type RiftGroupedGroup = GroupedGroupSpec;
export type RiftGroupedRule = GroupedRuleSpec;
export type RiftGroupedRouting = GroupedRoutingConfig;
export type RiftRoutingConfig = RemoteRoutingConfig & { block_ips?: string[] };
export type RiftDNSRule = RemoteDNSRule;
export type RiftDNSConfig = RemoteDNSConfig;

export interface RiftThemeGradient {
  from?: string;
  to?: string;
  angle?: number;
}

export interface RiftTheme {
  bgColor?: string;
  bgGradient?: RiftThemeGradient;
  borderColor?: string;
  titleColor?: string;
  subtitleColor?: string;
  accentColor?: string;
  cardBgColor?: string;
  cardBorderColor?: string;
  cardHoverBgColor?: string;
  cardActiveBgColor?: string;
  cardActiveBorderColor?: string;
  cardTitleColor?: string;
  badgeRadius?: 'pill' | 'soft' | 'sharp';
  progressFromColor?: string;
  progressToColor?: string;
  bannerBgColor?: string;
  bannerBorderColor?: string;
  bannerTextColor?: string;
  linkColor?: string;
}

export interface RiftCustomButton {
  id: string;
  label: string;
  url: string;
  icon?: string;
  style?: 'glass' | 'accent' | 'success' | 'warning' | 'danger';
  bgColor?: string;
  textColor?: string;
  placement?: 'header' | 'banner' | 'both';
}

export interface RiftRemoteConfig {
  version?: number;
  default_mode?: string;
  dns?: RiftDNSConfig;
  routing?: RiftRoutingConfig;
  proxyGroups?: unknown[];
  theme?: RiftTheme;
  buttons?: RiftCustomButton[];
  hideConfig?: boolean;
  disableQr?: boolean;
  disableUrlEdit?: boolean;
  emojiTriggers?: string[];
  pingConcurrency?: number;
  pingConcurrencyScope?: string;
}

export const RIFT_LIMITS = {
  inlineAutoBytes: 4096,
  maxHeaderBytes: 65536,
  maxRemoteBytes: 262144,
  maxGroups: 32,
  maxRules: 2000,
  maxDnsRules: 128,
  maxButtons: 4,
  maxRskHintBytes: 24,
} as const;

const GROUP_ID_RE = /^[a-zA-Z0-9_-]{1,64}$/;
const RESERVED_GROUP_IDS = new Set(['direct', 'proxy', 'block', 'reject', 'auto']);

export function nextUniqueId(prefix: string, existingIds: Iterable<string>, start = 1): string {
  const taken = new Set(existingIds);
  let idx = Math.max(1, start);
  while (taken.has(`${prefix}${idx}`)) {
    idx++;
  }
  return `${prefix}${idx}`;
}

export function isValidGroupId(candidate: string, otherIds: Iterable<string>): boolean {
  const trimmed = candidate.trim();
  if (!GROUP_ID_RE.test(trimmed)) return false;
  if (RESERVED_GROUP_IDS.has(trimmed.toLowerCase())) return false;
  for (const id of otherIds) {
    if (id === trimmed) return false;
  }
  return true;
}

export function isValidGoRE2Regex(pattern: string, maxBytes = 2048): boolean {
  const trimmed = pattern.trim();
  if (!trimmed) return true;
  if (utf8ByteLength(trimmed) > maxBytes) return false;
  // Reject JS-only constructs unsupported by Go RE2 (lookarounds and backreferences).
  if (
    /(^|[^\\])(\\\\)*\(\?(<[=!]|[=!])/.test(trimmed) ||
    /(^|[^\\])(\\\\)*\\([1-9]|k<)/.test(trimmed)
  ) {
    return false;
  }
  // Translate Go RE2 named groups and inline flags for JS syntax preview.
  const translated = trimmed
    .replace(/\(\?P<([A-Za-z_][A-Za-z0-9_]*)>/g, '(?<$1>')
    .replace(/\(\?[imsU-]+:/g, '(?:')
    .replace(/\(\?[imsU-]+\)/g, '');
  try {
    new RegExp(translated);
    return true;
  } catch {
    return false;
  }
}

export function isValidUserAgentRegex(pattern: string): boolean {
  return isValidGoRE2Regex(pattern, 2048);
}

const HEX_COLOR_RE = /^#[0-9a-fA-F]{6}([0-9a-fA-F]{2})?$/;

export function isValidHexColor(raw: string): boolean {
  return HEX_COLOR_RE.test(raw.trim());
}

export function isValidUpdateInterval(raw: string): boolean {
  const s = (raw || '').trim();
  if (!s) return true;
  if (!/^\d+$/.test(s)) return false;
  const n = Number.parseInt(s, 10);
  return n >= 1 && n <= 168;
}

export function isValidPublicHttpsUrl(raw: string): boolean {
  const v = (raw || '').trim();
  if (!v || Array.from(v).length > 512) return false;
  try {
    const u = new URL(v);
    if (u.protocol !== 'https:') return false;
    if (u.username || u.password) return false;
    const rawHost = u.hostname.toLowerCase();
    if (!rawHost || rawHost.includes('%')) return false;
    const host = rawHost.replace(/\.+$/, '');
    if (
      !host ||
      host === 'localhost' ||
      host.endsWith('.localhost') ||
      host.endsWith('.local') ||
      host.endsWith('.internal')
    ) {
      return false;
    }
    if (
      host === '127.0.0.1' ||
      host === '0.0.0.0' ||
      host === '[::1]' ||
      host === '::1' ||
      host === '[::]' ||
      host === '::' ||
      /^10\./.test(host) ||
      /^127\./.test(host) ||
      /^0\./.test(host) ||
      /^169\.254\./.test(host) ||
      /^192\.168\./.test(host) ||
      /^172\.(1[6-9]|2\d|3[01])\./.test(host) ||
      /^100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\./.test(host)
    ) {
      return false;
    }
    return true;
  } catch {
    return false;
  }
}

export function isValidExternalLinkUrl(raw: string): boolean {
  const v = (raw || '').trim();
  if (!v) return true;
  if (Array.from(v).length > 512) return false;
  const lower = v.toLowerCase();
  if (lower.startsWith('tg:') || lower.startsWith('mailto:')) return true;
  return isValidPublicHttpsUrl(v);
}

export function isValidRskMirrors(raw: string): boolean {
  const lines = (raw || '')
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean);
  if (lines.length > 2) return false;
  return lines.every((l) => isValidPublicHttpsUrl(l));
}

export function isValidDnsServer(raw: string): boolean {
  const v = (raw || '').trim();
  if (!v) return true;
  if (Array.from(v).length > 512 || /\s/.test(v)) return false;
  if (v.includes('://')) {
    const lower = v.toLowerCase();
    return (
      lower.startsWith('https://') || lower.startsWith('tls://') || lower.startsWith('quic://')
    );
  }
  return true;
}

export function isValidRuleMatch(raw: string): boolean {
  const v = (raw || '').trim();
  if (!v || Array.from(v).length > 512) return false;
  for (let i = 0; i < v.length; i++) {
    const code = v.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return false;
  }
  return true;
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return !!v && typeof v === 'object' && !Array.isArray(v);
}

function isStringArray(v: unknown): boolean {
  return Array.isArray(v) && v.every((item) => typeof item === 'string');
}

export type RiftTranslateFn = (key: string, opts?: Record<string, unknown>) => string;

export function validateRiftConfigShape(parsed: unknown, t?: RiftTranslateFn): string | null {
  const msgObj = (field: string) =>
    t ? t('pages.settings.subRiftShapeFieldObject', { field }) : `${field} must be an object`;
  const msgArr = (field: string) =>
    t ? t('pages.settings.subRiftShapeFieldArray', { field }) : `${field} must be an array`;
  const msgStrArr = (field: string) =>
    t
      ? t('pages.settings.subRiftShapeFieldStringArray', { field })
      : `${field} must be an array of strings`;
  const msgObjArr = (field: string) =>
    t
      ? t('pages.settings.subRiftShapeFieldObjectArray', { field })
      : `${field} must be an array of objects`;

  if (!isPlainObject(parsed)) {
    return t ? t('pages.settings.subRiftShapeNotObject') : 'Config must be a JSON object';
  }
  if (parsed.routing !== undefined) {
    if (!isPlainObject(parsed.routing)) return msgObj('routing');
    const r = parsed.routing;
    for (const k of [
      'direct_domains',
      'proxy_domains',
      'block_domains',
      'direct_ips',
      'proxy_ips',
      'block_ips',
    ]) {
      if (r[k] !== undefined && !isStringArray(r[k])) return msgStrArr(`routing.${k}`);
    }
    if (r.standard !== undefined) {
      if (!isPlainObject(r.standard)) return msgObj('routing.standard');
      for (const k of ['direct', 'proxy', 'block', 'direct_ips', 'proxy_ips', 'block_ips']) {
        if (r.standard[k] !== undefined && !isStringArray(r.standard[k])) {
          return msgStrArr(`routing.standard.${k}`);
        }
      }
    }
    if (r.grouped !== undefined) {
      if (!isPlainObject(r.grouped)) return msgObj('routing.grouped');
      if (r.grouped.groups !== undefined) {
        if (!Array.isArray(r.grouped.groups) || !r.grouped.groups.every(isPlainObject)) {
          return msgObjArr('routing.grouped.groups');
        }
      }
      if (r.grouped.rules !== undefined) {
        if (!Array.isArray(r.grouped.rules) || !r.grouped.rules.every(isPlainObject)) {
          return msgObjArr('routing.grouped.rules');
        }
      }
    }
  }
  if (parsed.dns !== undefined) {
    if (!isPlainObject(parsed.dns)) return msgObj('dns');
    if (parsed.dns.rules !== undefined && !Array.isArray(parsed.dns.rules)) {
      return msgArr('dns.rules');
    }
  }
  if (parsed.theme !== undefined && !isPlainObject(parsed.theme)) return msgObj('theme');
  if (parsed.buttons !== undefined) {
    if (!Array.isArray(parsed.buttons) || !parsed.buttons.every(isPlainObject)) {
      return msgObjArr('buttons');
    }
  }
  if (parsed.proxyGroups !== undefined && !Array.isArray(parsed.proxyGroups)) {
    return msgArr('proxyGroups');
  }
  if (parsed.emojiTriggers !== undefined && !isStringArray(parsed.emojiTriggers)) {
    return msgStrArr('emojiTriggers');
  }
  return null;
}

export function normalizeV1RoutingToStandard(
  r?: RiftRoutingConfig | null,
): RiftRoutingConfig | undefined {
  if (!r) return undefined;
  const hasV1 =
    (r.direct_domains?.length ?? 0) > 0 ||
    (r.proxy_domains?.length ?? 0) > 0 ||
    (r.block_domains?.length ?? 0) > 0 ||
    (r.direct_ips?.length ?? 0) > 0 ||
    (r.proxy_ips?.length ?? 0) > 0 ||
    (r.block_ips?.length ?? 0) > 0;
  if (!hasV1) return r;
  const std: RiftStandardRouting = {
    ...(r.standard ?? {}),
    direct: [...(r.standard?.direct ?? []), ...(r.direct_domains ?? [])],
    proxy: [...(r.standard?.proxy ?? []), ...(r.proxy_domains ?? [])],
    block: [...(r.standard?.block ?? []), ...(r.block_domains ?? [])],
    direct_ips: [...(r.standard?.direct_ips ?? []), ...(r.direct_ips ?? [])],
    proxy_ips: [...(r.standard?.proxy_ips ?? []), ...(r.proxy_ips ?? [])],
    block_ips: [...(r.standard?.block_ips ?? []), ...(r.block_ips ?? [])],
  };
  return {
    preferred_mode: r.preferred_mode,
    standard: std,
    grouped: r.grouped,
  };
}

export function parseRiftConfigJson(
  raw: string,
  t?: RiftTranslateFn,
): {
  config: RiftRemoteConfig;
  error: string | null;
} {
  const trimmed = (raw || '').trim();
  if (!trimmed) {
    return { config: { version: 1 }, error: null };
  }
  try {
    const parsed = JSON.parse(trimmed);
    const shapeErr = validateRiftConfigShape(parsed, t);
    if (shapeErr) {
      return { config: { version: 1 }, error: shapeErr };
    }
    return { config: parsed as RiftRemoteConfig, error: null };
  } catch {
    return {
      config: { version: 1 },
      error: t ? t('pages.settings.subRiftInvalidJson') : 'Invalid JSON',
    };
  }
}

export function serializeRiftConfig(cfg: RiftRemoteConfig): string {
  const clean: Record<string, unknown> = { version: 1, ...cfg };
  if (
    clean.theme &&
    typeof clean.theme === 'object' &&
    !Array.isArray(clean.theme) &&
    Object.keys(clean.theme as Record<string, unknown>).length === 0
  ) {
    delete clean.theme;
  }
  if (Array.isArray(clean.buttons) && clean.buttons.length === 0) {
    delete clean.buttons;
  }
  if (Array.isArray(clean.emojiTriggers) && clean.emojiTriggers.length === 0) {
    delete clean.emojiTriggers;
  }
  for (const [k, v] of Object.entries(clean)) {
    if (v === undefined) delete clean[k];
  }
  const meaningfulKeys = Object.keys(clean).filter((k) => {
    if (k === 'version') return false;
    const v = clean[k];
    if (v === false || v === '' || v === 0 || v === null) return false;
    return true;
  });
  if (meaningfulKeys.length === 0 && (clean.version === undefined || clean.version === 1)) {
    return '';
  }
  return JSON.stringify(clean, null, 2);
}

export function utf8ByteLength(str: string): number {
  return new TextEncoder().encode(str || '').length;
}

export function linesToArray(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean);
}

export function arrayToLines(arr?: string[]): string {
  return (arr || []).join('\n');
}

/** Concept A "Split Crystal" Rift SVG icon (scales cleanly at 14-18px in Ant Design tabs). */
export function RiftCrystalIcon({ size = 14 }: { size?: number }) {
  return React.createElement(
    'svg',
    {
      width: size,
      height: size,
      viewBox: '0 0 24 24',
      fill: 'none',
      'aria-hidden': true,
      style: { display: 'inline-block', verticalAlign: '-0.15em', flexShrink: 0 },
    },
    React.createElement('path', {
      d: 'M12 2L4 12.2L10.3 11.4L12 2Z',
      fill: 'currentColor',
      opacity: 0.92,
    }),
    React.createElement('path', {
      d: 'M12 2L13.7 11.4L20 12.2L12 2Z',
      fill: 'currentColor',
      opacity: 0.58,
    }),
    React.createElement('path', {
      d: 'M4 13.8L12 22L10.4 13.1L4 13.8Z',
      fill: 'currentColor',
      opacity: 0.55,
    }),
    React.createElement('path', {
      d: 'M20 13.8L13.6 13.1L12 22L20 13.8Z',
      fill: 'currentColor',
      opacity: 0.9,
    }),
  );
}
