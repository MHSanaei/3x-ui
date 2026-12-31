import type { GeoKind } from '@/generated/types';
import { splitMatcherCsv } from './csv';

const DEFAULT_SITE_FILE = 'geosite.dat';
const DEFAULT_IP_FILE = 'geoip.dat';

const LONG_FORMS: Array<[RegExp, string]> = [
  [/^ext(?:-domain|-site)?:geosite\.dat:/, 'geosite:'],
  [/^ext(?:-ip)?:geoip\.dat:/, 'geoip:'],
];

export function parseTokens(value: string): string[] {
  return splitMatcherCsv(value);
}

export function formatTokens(tokens: string[]): string {
  return tokens.join(', ');
}

export function tokenFor(file: string, code: string, kind: GeoKind): string {
  if (kind === 'ip' && file === DEFAULT_IP_FILE) return `geoip:${code}`;
  if (kind === 'site' && file === DEFAULT_SITE_FILE) return `geosite:${code}`;
  return `ext:${file}:${code}`;
}

// A database name is compared as typed, unless its file opens in any letter case.
function comparableFile(typed: string, anyCaseFiles: readonly string[]): string {
  const lowered = typed.toLowerCase();
  return anyCaseFiles.some((name) => name.toLowerCase() === lowered) ? lowered : typed;
}

/**
 * Xray treats category codes, not prefixes, case-insensitively and accepts both the
 * `geosite:cn` shorthand and its `ext:geosite.dat:cn` long form, so tokens are
 * compared through this normal form. Only comparison uses it — whatever the
 * user typed is what stays in the rule.
 */
export function canonicalToken(token: string, anyCaseFiles: readonly string[] = []): string {
  const trimmed = token.trim();
  const database = /^(ext(?:-domain|-site|-ip)?):([^:]+):(.+)$/.exec(trimmed);
  if (database) {
    const file = comparableFile(database[2], anyCaseFiles);
    const normalized = `${database[1]}:${file}:${database[3].toLowerCase()}`;
    for (const [pattern, shorthand] of LONG_FORMS) {
      if (pattern.test(normalized)) return normalized.replace(pattern, shorthand);
    }
    return normalized;
  }
  if (/^!*(geoip|geosite):/.test(trimmed)) return trimmed.toLowerCase();
  // Non-geodata matchers are opaque: regex \d and \D differ, GEOSITE:cn is a plain domain.
  return trimmed;
}

export function selectionFromValue(
  value: string,
  known: ReadonlySet<string>,
  anyCaseFiles: readonly string[] = [],
): string[] {
  const canonicalKnown = new Set([...known].map((token) => canonicalToken(token, anyCaseFiles)));
  const selection: string[] = [];
  const seen = new Set<string>();
  for (const token of parseTokens(value)) {
    const canonical = canonicalToken(token, anyCaseFiles);
    if (!canonicalKnown.has(canonical) || seen.has(canonical)) continue;
    seen.add(canonical);
    selection.push(token);
  }
  return selection;
}

export function mergeSelection(
  value: string,
  selected: string[],
  known: ReadonlySet<string>,
  anyCaseFiles: readonly string[] = [],
): string {
  const canonicalKnown = new Set([...known].map((token) => canonicalToken(token, anyCaseFiles)));
  const kept = new Set(
    selected.map((token) => canonicalToken(token, anyCaseFiles)).filter((token) => token !== ''),
  );
  const merged: string[] = [];
  const seen = new Set<string>();
  const append = (token: string) => {
    const canonical = canonicalToken(token, anyCaseFiles);
    if (canonical === '' || seen.has(canonical)) return;
    seen.add(canonical);
    merged.push(token);
  };
  for (const token of parseTokens(value)) {
    const canonical = canonicalToken(token, anyCaseFiles);
    if (canonicalKnown.has(canonical) && !kept.has(canonical)) continue;
    append(token);
  }
  for (const token of selected) {
    append(token.trim());
  }
  return formatTokens(merged);
}
