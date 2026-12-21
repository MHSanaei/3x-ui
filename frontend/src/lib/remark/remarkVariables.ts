// Template variables an operator can embed in a Host's Remark. At subscription
// time the backend (internal/sub/remark_vars.go) substitutes each {{TOKEN}}
// per client. This file is the single frontend source of truth for the picker
// UI and the live preview — keep the token list in sync with remark_vars.go.

export type RemarkVarGroup = 'client' | 'traffic' | 'time' | 'connection';

export interface RemarkVar {
  /** Bare token name, e.g. "TRAFFIC_LEFT" (rendered as {{TRAFFIC_LEFT}}). */
  token: string;
  group: RemarkVarGroup;
  /** Example value used only for the form's live preview. */
  sample: string;
}

export const REMARK_VAR_GROUPS: RemarkVarGroup[] = ['client', 'traffic', 'time', 'connection'];

export const REMARK_VARIABLES: RemarkVar[] = [
  // Client identity
  { token: 'EMAIL', group: 'client', sample: 'john' },
  { token: 'INBOUND', group: 'client', sample: 'Germany' },
  { token: 'HOST', group: 'client', sample: 'CDN' },
  { token: 'ID', group: 'client', sample: '3f2a9c1b-aaaa-bbbb-cccc-1234567890ab' },
  { token: 'SHORT_ID', group: 'client', sample: '3f2a9c1b' },
  { token: 'TELEGRAM_ID', group: 'client', sample: '123456789' },
  { token: 'SUB_ID', group: 'client', sample: 'subABC' },
  { token: 'COMMENT', group: 'client', sample: 'vip' },
  // Traffic
  { token: 'TRAFFIC_USED', group: 'traffic', sample: '8.40GB' },
  { token: 'TRAFFIC_LEFT', group: 'traffic', sample: '41.60GB' },
  { token: 'TRAFFIC_TOTAL', group: 'traffic', sample: '50.00GB' },
  { token: 'TRAFFIC_USED_BYTES', group: 'traffic', sample: '9019431321' },
  { token: 'TRAFFIC_LEFT_BYTES', group: 'traffic', sample: '44667656679' },
  { token: 'TRAFFIC_TOTAL_BYTES', group: 'traffic', sample: '53687091200' },
  { token: 'UP', group: 'traffic', sample: '5.20GB' },
  { token: 'DOWN', group: 'traffic', sample: '3.20GB' },
  // Time / status
  { token: 'STATUS', group: 'time', sample: 'active' },
  { token: 'STATUS_EMOJI', group: 'time', sample: '✅' },
  { token: 'DAYS_LEFT', group: 'time', sample: '12' },
  { token: 'TIME_LEFT', group: 'time', sample: '12d 4h 30m' },
  { token: 'USAGE_PERCENTAGE', group: 'time', sample: '52.3％' },
  { token: 'EXPIRE_DATE', group: 'time', sample: '2026-09-01' },
  { token: 'JALALI_EXPIRE_DATE', group: 'time', sample: '1405/06/10' },
  { token: 'EXPIRE_UNIX', group: 'time', sample: '1788300000' },
  { token: 'CREATED_UNIX', group: 'time', sample: '1700000000' },
  { token: 'RESET_DAYS', group: 'time', sample: '30' },
  { token: 'RESET_DAY', group: 'time', sample: '15' },
  // Connection (inbound config descriptors)
  { token: 'PROTOCOL', group: 'connection', sample: 'VLESS' },
  { token: 'TRANSPORT', group: 'connection', sample: 'ws' },
  { token: 'SECURITY', group: 'connection', sample: 'TLS' },
];

export const SUBSCRIPTION_METADATA_VARIABLES: RemarkVar[] = REMARK_VARIABLES.filter(
  (v) =>
    v.token === 'EMAIL' ||
    v.token === 'ID' ||
    v.token === 'SHORT_ID' ||
    v.token === 'TELEGRAM_ID' ||
    v.token === 'SUB_ID',
);

const SAMPLE_BY_TOKEN: Record<string, string> = Object.fromEntries(
  REMARK_VARIABLES.map((v) => [v.token, v.sample]),
);

const TOKEN_RE = /\{\{([A-Z_]+)\}\}/g;

/** wrapToken("EMAIL") → "{{EMAIL}}". */
export function wrapToken(token: string): string {
  return `{{${token}}}`;
}

/** Whether a remark uses any {{VAR}} token; single-brace aliases count only
 * when the field accepts them (opt-in, e.g. Host remarks). */
export function hasRemarkTokens(template: string, singleBraceAliases = false): boolean {
  return singleBraceAliases
    ? tokenSpans(translateSingleBrace(template)).length > 0
    : template.includes('{{');
}

/**
 * previewRemark renders a template against the sample values, mirroring the
 * backend substitution closely enough for an at-a-glance preview. Unknown
 * tokens collapse to empty by default; metadata fields can keep unsupported
 * tokens literal because the backend does the same for backwards compatibility.
 */
export function previewRemark(
  template: string,
  variables: RemarkVar[] = REMARK_VARIABLES,
  keepUnknown = false,
  singleBraceAliases = false,
): string {
  const normalized = singleBraceAliases ? translateSingleBrace(template) : template;
  if (!hasRemarkTokens(normalized)) return template;
  const allowed = new Set(variables.map((v) => v.token));
  return normalized.replace(TOKEN_RE, (match, tok: string) => {
    if (!allowed.has(tok)) return keepUnknown ? match : '';
    return SAMPLE_BY_TOKEN[tok] ?? '';
  });
}

export interface HostRemarkDisplayContext {
  email?: string;
  subId?: string;
  uuid?: string;
  comment?: string;
  tgId?: number | string;
  reset?: number;
  resetDay?: number;
  createdAt?: number;
}

const UI_SINGLE_BRACE: Record<string, string> = {
  EMAIL: 'EMAIL',
  DATA_USAGE: 'TRAFFIC_USED',
  DATA_LEFT: 'TRAFFIC_LEFT',
  DATA_LIMIT: 'TRAFFIC_TOTAL',
  DAYS_LEFT: 'DAYS_LEFT',
  EXPIRE_DATE: 'EXPIRE_DATE',
  JALALI_EXPIRE_DATE: 'JALALI_EXPIRE_DATE',
  TIME_LEFT: 'TIME_LEFT',
  STATUS_EMOJI: 'STATUS_EMOJI',
  USAGE_PERCENTAGE: 'USAGE_PERCENTAGE',
  PROTOCOL: 'PROTOCOL',
  TRANSPORT: 'TRANSPORT',
  SECURITY: 'SECURITY',
};

// Matches Go displayRemoveTokens: usage/status/connection tokens never reach panel views.
const DISPLAY_REMOVE: ReadonlySet<string> = new Set([
  'TRAFFIC_USED',
  'TRAFFIC_LEFT',
  'TRAFFIC_TOTAL',
  'TRAFFIC_USED_BYTES',
  'TRAFFIC_LEFT_BYTES',
  'TRAFFIC_TOTAL_BYTES',
  'UP',
  'DOWN',
  'DAYS_LEFT',
  'EXPIRE_DATE',
  'EXPIRE_UNIX',
  'STATUS',
  'STATUS_EMOJI',
  'USAGE_PERCENTAGE',
  'TIME_LEFT',
  'JALALI_EXPIRE_DATE',
  'PROTOCOL',
  'TRANSPORT',
  'SECURITY',
]);

function translateSingleBrace(template: string): string {
  let out = '';
  for (let i = 0; i < template.length; i++) {
    if (template[i] === '{' && (i === 0 || template[i - 1] !== '{')) {
      const j = template.indexOf('}', i + 1);
      if (j !== -1) {
        const mapped = UI_SINGLE_BRACE[template.slice(i + 1, j)];
        if (mapped) {
          out += `{{${mapped}}}`;
          i = j;
          continue;
        }
      }
    }
    out += template[i];
  }
  return out;
}

interface RemarkTokenSpan {
  name: string;
  start: number;
  end: number;
}

function tokenSpans(seg: string): RemarkTokenSpan[] {
  const out: RemarkTokenSpan[] = [];
  for (const m of seg.matchAll(/\{\{([A-Z_]+)\}\}/g)) {
    const start = m.index ?? 0;
    out.push({ name: m[1] ?? '', start, end: start + m[0].length });
  }
  return out;
}

function appendKeptRun(
  runs: string[],
  run: string,
  leftRemoved: boolean,
  rightRemoved: boolean,
): void {
  const tokens = tokenSpans(run);
  const first = tokens[0];
  const last = tokens[tokens.length - 1];
  if (!first || !last) return;
  const start = leftRemoved ? first.start : 0;
  const end = rightRemoved ? last.end : run.length;
  const frag = run.slice(start, end).trim();
  if (frag) runs.push(frag);
}

function filterDisplaySegment(seg: string, remove: ReadonlySet<string>): string {
  const tokens = tokenSpans(seg);
  if (!tokens.some((t) => remove.has(t.name))) return seg.trim();
  const runs: string[] = [];
  let runStart = 0;
  let leftRemoved = false;
  for (const tok of tokens) {
    if (!remove.has(tok.name)) continue;
    appendKeptRun(runs, seg.slice(runStart, tok.start), leftRemoved, true);
    runStart = tok.end;
    leftRemoved = true;
  }
  appendKeptRun(runs, seg.slice(runStart), leftRemoved, false);
  return runs.join(' ');
}

function displayTokenValue(
  name: string,
  ctx: HostRemarkDisplayContext,
  inboundRemark: string,
): string {
  switch (name) {
    case 'EMAIL':
    case 'USERNAME':
      return ctx.email ?? '';
    case 'INBOUND':
      return inboundRemark;
    case 'HOST':
      return '';
    case 'ID':
      return ctx.uuid ?? '';
    case 'SHORT_ID': {
      const id = ctx.uuid ?? '';
      return id.length >= 8 ? id.slice(0, 8) : id;
    }
    case 'TELEGRAM_ID': {
      const tg = Number(ctx.tgId ?? 0);
      return tg !== 0 ? String(tg) : '';
    }
    case 'SUB_ID':
      return ctx.subId ?? '';
    case 'COMMENT':
      return ctx.comment ?? '';
    case 'RESET_DAYS':
      return (ctx.reset ?? 0) > 0 ? String(ctx.reset) : '';
    case 'RESET_DAY':
      return (ctx.resetDay ?? 0) > 0 ? String(ctx.resetDay) : '';
    case 'CREATED_UNIX':
      return ctx.createdAt ? String(Math.trunc(ctx.createdAt / 1000)) : '';
    default:
      return '';
  }
}

function expandDisplaySegment(
  seg: string,
  ctx: HostRemarkDisplayContext,
  inboundRemark: string,
): string | null {
  const tokens = tokenSpans(seg);
  if (tokens.length === 0) return seg;
  const values = tokens.map((t) => displayTokenValue(t.name, ctx, inboundRemark));
  if (!values.some((v) => v !== '')) return null;
  let out = '';
  let start = 0;
  let wroteValue = false;
  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    if (!tok) continue;
    out += seg.slice(start, tok.start) + (values[i] ?? '');
    wroteValue = wroteValue || (values[i] ?? '') !== '';
    start = tok.end;
    const next = tokens[i + 1];
    if (next) {
      const between = seg.slice(start, next.start);
      if (between.trim() === '-' && (!wroteValue || (values[i + 1] ?? '') === '')) {
        start = next.start;
      }
    }
  }
  out += seg.slice(start);
  return out;
}

/** Host-remark token detection after single-brace alias translation. */
export function hasHostRemarkTokens(remark: string): boolean {
  return tokenSpans(translateSingleBrace(remark)).length > 0;
}

/** Expands a host remark the way the Go display path does for a panel preview. */
export function expandHostRemarkDisplay(
  remark: string,
  ctx: HostRemarkDisplayContext,
  inboundRemark = '',
): string {
  const normalized = translateSingleBrace(remark);
  if (tokenSpans(normalized).length === 0) return remark;
  const filtered = normalized
    .split('|')
    .map((seg) => filterDisplaySegment(seg, DISPLAY_REMOVE))
    .filter((seg) => seg !== '')
    .join('|');
  return filtered
    .split('|')
    .map((seg) => expandDisplaySegment(seg, ctx, inboundRemark))
    .filter((seg): seg is string => seg !== null)
    .join('|');
}

/** Managed Host endpoint remark for panel config names: empty without a Host
 * endpoint, otherwise expanded per client under the display policy. */
export function managedHostEndpointRemark(
  endpointRemark: string | undefined,
  client: HostRemarkDisplayContext,
  inboundRemark?: string,
): string {
  if (!endpointRemark) return '';
  return expandHostRemarkDisplay(endpointRemark, client, inboundRemark ?? '');
}
