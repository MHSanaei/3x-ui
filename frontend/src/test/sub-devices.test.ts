import { describe, it, expect } from 'vitest';

import { devicesFromPayload, formatRelative } from '@/pages/sub/subPageModel';

describe('sub page devices', () => {
  it('parses the payload, sorts newest first and drops empty addresses', () => {
    const devices = devicesFromPayload([
      { ip: '203.0.113.9', lastSeen: 1_800_000_000 },
      { ip: '', lastSeen: 1_800_000_500 },
      { ip: '198.51.100.7', lastSeen: 1_800_000_300 },
      { ip: '198.51.100.7', lastSeen: 1_799_000_000 },
    ]);
    expect(devices).toEqual([
      { ip: '198.51.100.7', lastSeenMs: 1_800_000_300_000 },
      { ip: '203.0.113.9', lastSeenMs: 1_800_000_000_000 },
    ]);
  });

  it('ignores malformed payload shapes', () => {
    expect(devicesFromPayload(undefined)).toEqual([]);
    expect(devicesFromPayload('nope')).toEqual([]);
    expect(devicesFromPayload([{ nope: 1 }, null, { ip: 4, lastSeen: 'x' }])).toEqual([]);
  });

  it('caps the list at the 20 newest devices', () => {
    const entries = Array.from({ length: 25 }, (_, i) => ({
      ip: `198.51.100.${i + 1}`,
      lastSeen: 1_700_000_000 + i,
    }));
    const devices = devicesFromPayload(entries);
    expect(devices).toHaveLength(20);
    expect(devices[0]).toEqual({ ip: '198.51.100.25', lastSeenMs: 1_700_000_024_000 });
  });

  it('formats relative last-seen times', () => {
    const now = 1_800_000_000_000;
    expect(formatRelative(now, now, 'en-US')).toBe('now');
    expect(formatRelative(now - 5 * 60_000, now, 'en-US')).toBe('5 minutes ago');
    expect(formatRelative(now - 3 * 86_400_000, now, 'en-US')).toBe('3 days ago');
  });
});
