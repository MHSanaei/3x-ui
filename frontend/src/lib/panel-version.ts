// Mirror of internal/util/version: classify official 3x-ui stable tags
// ("vMAJOR.MINOR.PATCH") and dev builds ("dev+<hex>"), and compare versions
// strictly within a channel.
export type PanelChannel = 'stable' | 'dev' | 'unknown';

export interface ChannelLatestVersions {
  stable?: string;
  dev?: string;
}

export const MIN_EXPLICIT_UPDATE_CHANNEL_VERSION = '3.4.1';

const MAX_VERSION_PART = 2147483647;
const COMMIT_SHA_RE = /^[0-9a-f]{7,40}$/i;

function parseVersionParts(version: string): [number, number, number] | null {
  const parts = version.trim().replace(/^v/, '').split('.');
  if (parts.length !== 3) return null;
  const out: number[] = [];
  for (const part of parts) {
    if (!/^\d+$/.test(part)) return null;
    const n = Number(part);
    if (!Number.isSafeInteger(n) || n < 0 || n > MAX_VERSION_PART) return null;
    out.push(n);
  }
  return [out[0], out[1], out[2]];
}

function compareVersionParts(a: [number, number, number], b: [number, number, number]): number {
  for (let i = 0; i < 3; i++) {
    if (a[i] > b[i]) return 1;
    if (a[i] < b[i]) return -1;
  }
  return 0;
}

export function parseDevCommit(version: string | undefined | null): string | null {
  const s = (version || '').trim();
  if (!s.startsWith('dev+')) return null;
  const commit = s.slice('dev+'.length);
  return COMMIT_SHA_RE.test(commit) ? commit.toLowerCase() : null;
}

export function commitsEqual(a: string, b: string): boolean {
  const left = a.trim().toLowerCase();
  const right = b.trim().toLowerCase();
  if (!COMMIT_SHA_RE.test(left) || !COMMIT_SHA_RE.test(right)) return false;
  return left.length <= right.length ? right.startsWith(left) : left.startsWith(right);
}

export function detectPanelChannel(version: string | undefined | null): PanelChannel {
  const s = (version || '').trim();
  if (!s) return 'unknown';
  if (parseDevCommit(s)) return 'dev';
  if (parseVersionParts(s)) return 'stable';
  return 'unknown';
}

export function supportsExplicitUpdateChannel(version: string | undefined | null): boolean {
  const channel = detectPanelChannel(version);
  if (channel === 'dev') return true;
  if (channel !== 'stable') return false;
  const parts = parseVersionParts(version || '');
  const floor = parseVersionParts(MIN_EXPLICIT_UPDATE_CHANNEL_VERSION);
  return !!parts && !!floor && compareVersionParts(parts, floor) >= 0;
}

function isBehindWithinChannel(
  channel: 'stable' | 'dev',
  latest: string,
  current: string,
): boolean {
  if (channel === 'dev') {
    const latestCommit = parseDevCommit(latest);
    const currentCommit = parseDevCommit(current);
    if (!latestCommit || !currentCommit) return false;
    return !commitsEqual(latestCommit, currentCommit);
  }
  const latestParts = parseVersionParts(latest);
  const currentParts = parseVersionParts(current);
  if (!latestParts || !currentParts) return false;
  return compareVersionParts(latestParts, currentParts) > 0;
}

// Format a panel version for display. Dev builds report a "dev+<commit>"
// identity (see config.GetPanelVersion); show those — and any other
// non-numeric label — verbatim. Semantic versions get a single normalized "v"
// prefix, so a raw "v3.4.0" tag and a bare "3.4.0" both render as "v3.4.0"
// instead of doubling up to "vv3.4.0".
export function formatPanelVersion(version: string | undefined | null): string {
  const v = (version || '').trim();
  if (!v) return '';
  const normalized = v.replace(/^v/i, '');
  return /^\d/.test(normalized) ? `v${normalized}` : v;
}

export function isPanelUpdateAvailable(latest: string, current: string): boolean {
  if (!latest || !current) return false;
  // A dev+<sha> label and a release tag sit on different channels and carry no
  // order, so a node moved to the other channel is not "behind" the master's latest.
  if (latest.trim().startsWith('dev+') !== current.trim().startsWith('dev+')) return false;
  if (latest.trim().startsWith('dev+')) {
    return isBehindWithinChannel('dev', latest, current);
  }
  if (parseVersionParts(latest) && parseVersionParts(current)) {
    return isBehindWithinChannel('stable', latest, current);
  }
  return latest.trim().replace(/^v/, '') !== current.trim().replace(/^v/, '');
}

export function isNodePanelUpdateAvailable(
  latestByChannel: ChannelLatestVersions | undefined,
  current: string | undefined | null,
): boolean {
  if (!latestByChannel || !supportsExplicitUpdateChannel(current)) return false;
  const channel = detectPanelChannel(current);
  if (channel === 'unknown') return false;
  const latest = channel === 'dev' ? latestByChannel.dev : latestByChannel.stable;
  if (!latest) return false;
  return isBehindWithinChannel(channel, latest, current || '');
}
