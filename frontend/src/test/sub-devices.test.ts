import { describe, it, expect } from 'vitest';

import { devicesFromPayload, formatRelative } from '@/pages/sub/subPageModel';

describe('sub page devices', () => {
  it('keeps the server order without re-sorting or deduping', () => {
    const devices = devicesFromPayload([
      { ip: '203.0.113.9', lastSeen: 1_800_000_000 },
      { ip: '198.51.100.7', lastSeen: 1_800_000_300 },
    ]);
    expect(devices).toEqual([
      { ip: '203.0.113.9', lastSeenMs: 1_800_000_000_000 },
      { ip: '198.51.100.7', lastSeenMs: 1_800_000_300_000 },
    ]);
  });

  it('ignores malformed payload shapes', () => {
    expect(devicesFromPayload(undefined)).toEqual([]);
    expect(devicesFromPayload('nope')).toEqual([]);
    expect(devicesFromPayload([{ nope: 1 }, null, { ip: 4, lastSeen: 'x' }])).toEqual([]);
    expect(devicesFromPayload([{ ip: '', lastSeen: 1_800_000_000 }])).toEqual([]);
  });

  it('formats relative last-seen times', () => {
    const now = 1_800_000_000_000;
    expect(formatRelative(now, now, 'en-US')).toBe('now');
    expect(formatRelative(now - 5 * 60_000, now, 'en-US')).toBe('5 minutes ago');
    expect(formatRelative(now - 3 * 86_400_000, now, 'en-US')).toBe('3 days ago');
  });
});
