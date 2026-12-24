// Mirror of web/service/panel.go isNewerVersion: parse a vMAJOR.MINOR.PATCH tag
// and report whether `latest` is ahead of `current`. When either side isn't a
// clean three-part numeric tag, fall back to a normalized string inequality —
// the same heuristic the Go side uses so the node "update available" badge
// agrees with what the server would decide.
export type PanelChannel = 'stable' | 'dev' | 'unknown';

export interface ChannelLatestVersions {
  stable?: string;
  dev?: string;
}

const COMMIT_SHA_RE = /^[0-9a-f]{7,40}$/i;

function parseVersionParts(version: string): [number, number, number] | null {
  const parts = version.trim().replace(/^v/, '').split('.');
  if (parts.length !== 3) return null;
  const out: number[] = [];
  for (const part of parts) {
    if (!/^\d+$/.test(part)) return null;
    out.push(Number(part));
  }
  return [out[0], out[1], out[2]];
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
    const latestCommit = parseDevCommit(latest);
    const currentCommit = parseDevCommit(current);
    if (!latestCommit || !currentCommit) return false;
    return !commitsEqual(latestCommit, currentCommit);
  }
  const a = parseVersionParts(latest);
  const b = parseVersionParts(current);
  if (!a || !b) {
    return latest.trim().replace(/^v/, '') !== current.trim().replace(/^v/, '');
  }
  for (let i = 0; i < 3; i++) {
    if (a[i] > b[i]) return true;
    if (a[i] < b[i]) return false;
  }
  return false;
}

export function isNodePanelUpdateAvailable(
  latestByChannel: ChannelLatestVersions,
  current: string | undefined | null,
): boolean {
  const channel = detectPanelChannel(current);
  if (channel === 'unknown') return false;
  if (channel === 'dev') {
    const latestCommit = parseDevCommit(latestByChannel.dev);
    const currentCommit = parseDevCommit(current);
    if (!latestCommit || !currentCommit) return false;
    return !commitsEqual(latestCommit, currentCommit);
  }
  const latestParts = parseVersionParts(latestByChannel.stable || '');
  const currentParts = parseVersionParts(current || '');
  if (!latestParts || !currentParts) return false;
  for (let i = 0; i < 3; i++) {
    if (latestParts[i] > currentParts[i]) return true;
    if (latestParts[i] < currentParts[i]) return false;
  }
  return false;
}
