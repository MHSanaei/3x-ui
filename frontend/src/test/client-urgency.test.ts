import { describe, expect, it } from 'vitest';

import { clientUrgency } from '@/lib/clients/urgency';

const DAY = 86_400_000;
const NOW = 2_000_000_000_000;

const active = { enable: true, expiryTime: 0, totalGB: 0, traffic: { up: 0, down: 0 } };

describe('clientUrgency', () => {
  it('leaves a healthy unlimited client unmarked', () => {
    expect(clientUrgency(active, { now: NOW, expireDiffMs: 0, trafficDiffBytes: 0 })).toBeNull();
  });

  it('marks a client close to expiry even when no warning threshold is configured', () => {
    const client = { ...active, expiryTime: NOW + 2 * DAY };
    expect(clientUrgency(client, { now: NOW, expireDiffMs: 0, trafficDiffBytes: 0 })).toBe(
      'expiring',
    );
  });

  it('keeps the tenant warning horizon when it is longer than three days', () => {
    const client = { ...active, expiryTime: NOW + 10 * DAY };
    expect(clientUrgency(client, { now: NOW, expireDiffMs: 14 * DAY, trafficDiffBytes: 0 })).toBe(
      'expiring',
    );
  });

  it('marks an expired client as depleted even when it is disabled', () => {
    const client = { ...active, enable: false, expiryTime: NOW - 1 };
    expect(clientUrgency(client, { now: NOW, expireDiffMs: 0, trafficDiffBytes: 0 })).toBe(
      'depleted',
    );
  });

  it('marks a client with less than 15 percent of its quota left as expiring', () => {
    const client = { ...active, totalGB: 100, traffic: { up: 50, down: 40 } };
    expect(clientUrgency(client, { now: NOW, expireDiffMs: 0, trafficDiffBytes: 0 })).toBe(
      'expiring',
    );
  });

  it('marks an exhausted client as depleted', () => {
    const client = { ...active, totalGB: 100, traffic: { up: 60, down: 40 } };
    expect(clientUrgency(client, { now: NOW, expireDiffMs: 0, trafficDiffBytes: 0 })).toBe(
      'depleted',
    );
  });

  it('does not highlight a disabled client that is only close to expiry', () => {
    const client = { ...active, enable: false, expiryTime: NOW + DAY };
    expect(clientUrgency(client, { now: NOW, expireDiffMs: 0, trafficDiffBytes: 0 })).toBeNull();
  });

  it('ignores a delayed-start timestamp', () => {
    const client = { ...active, expiryTime: -2 * DAY };
    expect(clientUrgency(client, { now: NOW, expireDiffMs: 0, trafficDiffBytes: 0 })).toBeNull();
  });
});
