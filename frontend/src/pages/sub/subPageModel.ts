const DAY_MS = 86_400_000;

export type SubStatus = 'active' | 'unlimited' | 'expired' | 'depleted' | 'disabled';

export interface SubUsage {
  enabled: boolean;
  usedByte: number;
  totalByte: number;
  expireMs: number;
}

export function resolveSubStatus(sub: SubUsage, now: number): SubStatus {
  if (!sub.enabled) return 'disabled';
  if (sub.expireMs > 0 && now >= sub.expireMs) return 'expired';
  if (sub.totalByte > 0 && sub.usedByte >= sub.totalByte) return 'depleted';
  if (sub.totalByte <= 0 && sub.expireMs === 0) return 'unlimited';
  return 'active';
}

export function daysUntil(expireMs: number, now: number): number | null {
  if (expireMs <= 0) return null;
  return Math.max(0, Math.ceil((expireMs - now) / DAY_MS));
}

export function usagePercent(usedByte: number, totalByte: number): number {
  if (totalByte <= 0) return 0;
  const pct = (usedByte / totalByte) * 100;
  return Number.isFinite(pct) ? Math.min(100, Math.max(0, pct)) : 0;
}

export type AppPlatform = 'android' | 'ios';

export function detectPlatform(userAgent: string): AppPlatform {
  // iPadOS sends a Macintosh UA, and App Store clients also run on Apple-silicon Macs.
  if (/iphone|ipad|ipod|macintosh/i.test(userAgent)) return 'ios';
  return 'android';
}

export interface SubApp {
  name: string;
  url: string;
}

export interface SubAppSource {
  subUrl: string;
  sId: string;
  subTitle: string;
}

export function buildSubApps({
  subUrl,
  sId,
  subTitle,
}: SubAppSource): Record<AppPlatform, SubApp[]> {
  const encSub = encodeURIComponent(subUrl);
  const profileName = encodeURIComponent(subTitle || sId);

  const v2box = {
    name: 'V2Box',
    url: `v2box://install-sub?url=${encSub}&name=${encodeURIComponent(sId)}`,
  };
  const singBox = {
    name: 'Sing-box',
    url: `sing-box://import-remote-profile?url=${encSub}#${profileName}`,
  };
  const v2raytun = { name: 'V2RayTun', url: `v2raytun://import/${subUrl}` };
  const happ = { name: 'Happ', url: `happ://add/${subUrl}` };
  const incy = { name: 'Incy', url: `incy://add/${subUrl}` };
  const rocketSource = `${subUrl}${subUrl.includes('?') ? '&' : '?'}flag=shadowrocket`;
  const rocketRemark = encodeURIComponent(subTitle || sId || 'Subscription');

  return {
    android: [
      v2box,
      { name: 'V2RayNG', url: `v2rayng://install-config?url=${encSub}` },
      singBox,
      v2raytun,
      happ,
      incy,
    ],
    ios: [
      {
        name: 'Shadowrocket',
        url: `shadowrocket://add/sub://${btoa(rocketSource)}?remark=${rocketRemark}`,
      },
      v2box,
      { name: 'Streisand', url: `streisand://import/${encSub}` },
      v2raytun,
      happ,
      incy,
    ],
  };
}

export interface SubDevice {
  ip: string;
  lastSeenMs: number;
}

const MAX_DEVICES = 20;

/**
 * Parses the __SUB_PAGE_DATA__ devices payload — the Go side emits
 * {ip, lastSeen(unix seconds)} entries newest-first; older panel images and
 * malformed rows must degrade to an empty list, and duplicate addresses
 * (one per inbound) keep only their newest sighting.
 */
export function devicesFromPayload(raw: unknown): SubDevice[] {
  if (!Array.isArray(raw)) return [];
  const byIp = new Map<string, number>();
  for (const entry of raw) {
    if (typeof entry !== 'object' || entry === null) continue;
    const { ip, lastSeen } = entry as Record<string, unknown>;
    if (typeof ip !== 'string' || ip === '') continue;
    if (typeof lastSeen !== 'number' || !Number.isFinite(lastSeen) || lastSeen <= 0) continue;
    const prev = byIp.get(ip);
    if (prev === undefined || lastSeen > prev) byIp.set(ip, lastSeen);
  }
  return [...byIp.entries()]
    .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))
    .slice(0, MAX_DEVICES)
    .map(([ip, lastSeen]) => ({ ip, lastSeenMs: lastSeen * 1000 }));
}

/** Renders a last-seen timestamp as the page language's relative time. */
export function formatRelative(lastSeenMs: number, now: number, lang: string): string {
  const rtf = new Intl.RelativeTimeFormat(lang, { numeric: 'auto' });
  const diffMs = lastSeenMs - now;
  const minute = 60_000;
  const hour = 3_600_000;
  const day = 86_400_000;
  if (Math.abs(diffMs) < minute) return rtf.format(Math.round(diffMs / 1000), 'second');
  if (Math.abs(diffMs) < hour) return rtf.format(Math.round(diffMs / minute), 'minute');
  if (Math.abs(diffMs) < day) return rtf.format(Math.round(diffMs / hour), 'hour');
  return rtf.format(Math.round(diffMs / day), 'day');
}
