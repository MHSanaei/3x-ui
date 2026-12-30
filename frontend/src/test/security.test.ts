/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { SecuritySettingsSchema } from '@/schemas/protocols';
import { RealityStreamSettingsSchema } from '@/schemas/protocols/security/reality';
import { TlsStreamSettingsSchema } from '@/schemas/protocols/security/tls';

const securityFixtures = import.meta.glob<unknown>('./golden/fixtures/security/*.json', {
  eager: true,
  import: 'default',
});

function fixtureName(path: string): string {
  const file = path.split('/').pop() ?? path;
  return file.replace(/\.json$/, '');
}

describe('SecuritySettingsSchema fixtures', () => {
  const entries = Object.entries(securityFixtures).sort(([a], [b]) => a.localeCompare(b));
  expect(
    entries.length,
    'expected at least one fixture under golden/fixtures/security',
  ).toBeGreaterThan(0);

  for (const [path, raw] of entries) {
    it(`parses ${fixtureName(path)} byte-stably`, () => {
      const parsed = SecuritySettingsSchema.parse(raw);
      expect(parsed).toMatchSnapshot();
    });
  }
});

describe('RealityStreamSettingsSchema dest -> target alias', () => {
  it('maps legacy `dest` to `target` when `target` is absent', () => {
    const parsed = RealityStreamSettingsSchema.parse({
      dest: 'example.com:443',
      serverNames: ['example.com'],
    });
    expect(parsed.target).toBe('example.com:443');
  });

  it('keeps `target` when both keys are present', () => {
    const parsed = RealityStreamSettingsSchema.parse({
      target: 'example.com:443',
      dest: 'other.com:443',
    });
    expect(parsed.target).toBe('example.com:443');
  });

  it('does not let an empty `target` shadow a present `dest`', () => {
    const parsed = RealityStreamSettingsSchema.parse({
      target: '',
      dest: 'example.com:443',
    });
    expect(parsed.target).toBe('example.com:443');
  });

  it('migrates `dest` through the security discriminated union', () => {
    const parsed = SecuritySettingsSchema.parse({
      security: 'reality',
      realitySettings: { dest: 'caddy:443', serverNames: ['volov.online'] },
    });
    if (parsed.security !== 'reality') throw new Error('expected reality branch');
    expect(parsed.realitySettings.target).toBe('caddy:443');
  });
});

describe('RealityStreamSettingsSchema values the core reads another way', () => {
  it('keeps maxTimeDiff, the spelling the core documents', () => {
    expect(RealityStreamSettingsSchema.parse({ maxTimeDiff: 60000 }).maxTimediff).toBe(60000);
  });

  it('reads a bare port as the target', () => {
    expect(RealityStreamSettingsSchema.parse({ target: 8443 }).target).toBe('8443');
  });

  it.each([
    [2, true],
    [3, false],
  ])('answers PROXY protocol version %d with %s, like the core', (xver, accepted) => {
    expect(RealityStreamSettingsSchema.safeParse({ xver }).success).toBe(accepted);
  });
});

describe('uTLS fingerprints', () => {
  // REALITY needs uTLS, so the core refuses "unsafe" there; TLS uses it to apply cipherSuites.
  it('turns a stored unsafe into chrome under REALITY only', () => {
    const settings = { fingerprint: 'unsafe' };
    expect(RealityStreamSettingsSchema.parse({ settings }).settings.fingerprint).toBe('chrome');
    expect(TlsStreamSettingsSchema.parse({ settings }).settings.fingerprint).toBe('unsafe');
  });

  it.each(['hellofirefox_148', 'hellochrome_131', 'hellochrome_155', 'hellosafari_26_3'])(
    'accepts the pinned browser version %s',
    (fingerprint) => {
      const settings = { fingerprint };
      expect(TlsStreamSettingsSchema.parse({ settings }).settings.fingerprint).toBe(fingerprint);
      expect(RealityStreamSettingsSchema.parse({ settings }).settings.fingerprint).toBe(
        fingerprint,
      );
    },
  );
});
