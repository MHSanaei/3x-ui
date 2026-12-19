/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { SockoptStreamSettingsSchema } from '@/schemas/protocols/stream';

const fixtures = import.meta.glob<unknown>('./golden/fixtures/sockopt/*.json', {
  eager: true,
  import: 'default',
});

function fixtureName(path: string): string {
  const file = path.split('/').pop() ?? path;
  return file.replace(/\.json$/, '');
}

describe('SockoptStreamSettingsSchema fixtures', () => {
  const entries = Object.entries(fixtures).sort(([a], [b]) => a.localeCompare(b));
  expect(
    entries.length,
    'expected at least one fixture under golden/fixtures/sockopt',
  ).toBeGreaterThan(0);

  for (const [path, raw] of entries) {
    it(`parses ${fixtureName(path)} byte-stably`, () => {
      const parsed = SockoptStreamSettingsSchema.parse(raw);
      expect(parsed).toMatchSnapshot();
    });
  }
});

const INT32_MIN = -2_147_483_648;
const INT32_MAX = 2_147_483_647;

describe('signed keep-alive values', () => {
  it.each([-1, -2, 0, 15, INT32_MIN, INT32_MAX])('accepts %d for idle and interval', (value) => {
    const parsed = SockoptStreamSettingsSchema.parse({
      tcpKeepAliveIdle: value,
      tcpKeepAliveInterval: value,
    });
    expect(parsed.tcpKeepAliveIdle).toBe(value);
    expect(parsed.tcpKeepAliveInterval).toBe(value);
  });

  it.each([INT32_MIN - 1, INT32_MAX + 1, 1.5])('rejects %d', (value) => {
    expect(SockoptStreamSettingsSchema.safeParse({ tcpKeepAliveIdle: value }).success).toBe(false);
    expect(SockoptStreamSettingsSchema.safeParse({ tcpKeepAliveInterval: value }).success).toBe(
      false,
    );
  });

  it('keeps unrelated tuning fields non-negative', () => {
    expect(SockoptStreamSettingsSchema.safeParse({ tcpMaxSeg: -1 }).success).toBe(false);
    expect(SockoptStreamSettingsSchema.safeParse({ tcpUserTimeout: -1 }).success).toBe(false);
  });
});
