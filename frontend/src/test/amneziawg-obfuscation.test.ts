import { describe, expect, it } from 'vitest';

import {
  AWG_CLIENT_VERSIONS,
  awgClientVersion,
  generateAwgObfuscation,
} from '@/lib/xray/amneziawg-obfuscation';
import { formValuesToWirePayload } from '@/lib/xray/inbound-form-adapter';
import { InboundFormSchema } from '@/schemas/forms/inbound-form';
import { AmneziawgServerSchema } from '@/schemas/protocols/inbound/amneziawg';
import { ServerSettingsSchema } from '@/generated/zod';

/*
 * Parses "lo-hi" and asserts min <= lo <= hi <= max; mirrors the bounds the
 * Go generator's own test pins (internal/amneziawg/params_test.go), so the
 * two generators cannot drift apart silently.
 */
function expectRangeWithin(value: string, min: number, max: number): [number, number] {
  const m = /^(\d+)-(\d+)$/.exec(value);
  expect(m, `${value} is not a lo-hi range`).not.toBeNull();
  const lo = Number(m![1]);
  const hi = Number(m![2]);
  expect(lo).toBeGreaterThanOrEqual(min);
  expect(hi).toBeLessThanOrEqual(max);
  expect(lo).toBeLessThanOrEqual(hi);
  return [lo, hi];
}

/* Parses a plain integer and asserts min <= n <= max (see expectRangeWithin above for the range form). */
function expectIntWithin(value: string, min: number, max: number): number {
  const m = /^(\d+)$/.exec(value);
  expect(m, `${value} is not a plain integer`).not.toBeNull();
  const n = Number(m![1]);
  expect(n).toBeGreaterThanOrEqual(min);
  expect(n).toBeLessThanOrEqual(max);
  return n;
}

describe('generateAwgObfuscation', () => {
  it('stays inside the Go generator ranges and invariants', () => {
    for (let i = 0; i < 200; i++) {
      const o = generateAwgObfuscation();

      expect(o.jc).toBeGreaterThanOrEqual(3);
      expect(o.jc).toBeLessThanOrEqual(6);
      expect(o.jmin).toBeGreaterThanOrEqual(40);
      expect(o.jmin).toBeLessThanOrEqual(89);
      expect(o.jmax - o.jmin).toBeGreaterThanOrEqual(50);
      expect(o.jmax - o.jmin).toBeLessThanOrEqual(250);
      expect(o.s1 + 56).not.toBe(o.s2);
      expect(o.s3).toBeGreaterThanOrEqual(12);
      expect(o.s3).toBeLessThanOrEqual(55);
      expect(o.s4).toBeGreaterThanOrEqual(12);
      expect(o.s4).toBeLessThanOrEqual(27);

      const hValues = [o.h1, o.h2, o.h3, o.h4].map((h) => expectIntWithin(h, 5, 2147483647));
      for (let j = 1; j < 4; j++) {
        expect(hValues[j], 'H values must be strictly increasing across bands').toBeGreaterThan(
          hValues[j - 1],
        );
      }

      expect(o.i1).toMatch(/^<r \d+>$/);
      expect(o.i2).toBe('');
      expect(o.i5).toBe('');

      const key = atob(o.headerProtectionKey);
      expect(key.length, 'headerProtectionKey must decode to 32 bytes').toBe(32);

      expectRangeWithin(o.contentPaddingAddition, 8, 64);
      const [, rekeyHi] = expectRangeWithin(o.rekeyAfterTime, 100, 160);
      const [rejectLo] = expectRangeWithin(o.rejectAfterTime, 130, 310);
      expect(
        rejectLo,
        'reject window must start >= 30s above the rekey window',
      ).toBeGreaterThanOrEqual(rekeyHi + 30);
      expectRangeWithin(o.rekeyTimeout, 3, 10);
      expectRangeWithin(o.keepaliveTimeout, 8, 20);
      expectRangeWithin(o.maxHandshakeAttempts, 15, 50);

      expect(o.randomTrailers).toBe(true);
      expect(o.disableCookies).toBe(true);
    }
  });

  it('produces values the hand-written schema accepts unchanged', () => {
    const parsed = AmneziawgServerSchema.parse({
      ...generateAwgObfuscation(),
      privateKey: 'p',
      publicKey: 'P',
    });
    expect(parsed.headerProtectionKey).not.toBe('');
  });
});

// Every line an AmneziaWG 3.x client reads beyond 2.0; an older client refuses a config carrying one.
const NO_3X_LINES = {
  headerProtectionKey: '',
  contentPaddingAddition: '',
  rekeyAfterTime: '',
  rekeyTimeout: '',
  rejectAfterTime: '',
  keepaliveTimeout: '',
  maxHandshakeAttempts: '',
  randomTrailers: false,
  disableCookies: false,
};

describe('generateAwgObfuscation client version presets', () => {
  it('1.0 sets only the fields a 1.0 client parses', () => {
    for (let i = 0; i < 200; i++) {
      const o = generateAwgObfuscation('1.0');

      expect(o).toMatchObject({
        ...NO_3X_LINES,
        s3: 0,
        s4: 0,
        i1: '',
        i2: '',
        i3: '',
        i4: '',
        i5: '',
      });
      expect(o.jc).toBeGreaterThanOrEqual(3);
      expect(o.jmax).toBeGreaterThanOrEqual(o.jmin);
      expect(o.s1 + 56).not.toBe(o.s2);
      const hValues = [o.h1, o.h2, o.h3, o.h4].map((h) => expectIntWithin(h, 5, 2147483647));
      for (let j = 1; j < 4; j++) expect(hValues[j]).toBeGreaterThan(hValues[j - 1]);
    }
  });

  it('2.0 varies H1-H4 within ranges that never overlap and drops the 3.x lines', () => {
    for (let i = 0; i < 200; i++) {
      const o = generateAwgObfuscation('2.0');

      expect(o).toMatchObject({ ...NO_3X_LINES, i2: '', i3: '', i4: '', i5: '' });
      expect(o.i1).toMatch(/^<r \d+>$/);
      expect(o.s3).toBeGreaterThanOrEqual(12);
      expect(o.s3).toBeLessThanOrEqual(55);
      expect(o.s4).toBeGreaterThanOrEqual(12);
      expect(o.s4).toBeLessThanOrEqual(27);
      expect(o.s1 + 56).not.toBe(o.s2);
      const ranges = [o.h1, o.h2, o.h3, o.h4].map((h) => expectRangeWithin(h, 5, 2147483647));
      // The narrowest width the generator draws is a 32nd of a band: 2^24 - 1.
      for (const [lo, hi] of ranges) {
        expect(hi - lo, 'a range this narrow barely varies the header').toBeGreaterThanOrEqual(
          (1 << 24) - 1,
        );
      }
      for (let j = 1; j < 4; j++) expect(ranges[j][0]).toBeGreaterThan(ranges[j - 1][1]);
    }
  });

  // amneziawg-go tests H1-H3 only on packets of the exact handshake length while randomTrailers is
  // off, so a 2.0 range cannot drop transport packets as #183 did unless a length matches.
  it('2.0 keeps every handshake length off the lengths transport packets take', () => {
    for (let i = 0; i < 500; i++) {
      const o = generateAwgObfuscation('2.0');
      const handshakes = [o.s1 + 148, o.s2 + 92, o.s3 + 64];
      // WireGuard pads the payload to a multiple of 16 behind a 32-byte header and tag.
      for (let payload = 0; payload <= 1440; payload += 16) {
        expect(handshakes).not.toContain(o.s4 + 32 + payload);
      }
      // A cookie reply of a response's length would be tested against the H2 range first.
      expect(new Set(handshakes).size).toBe(3);
    }
  });

  it.each(AWG_CLIENT_VERSIONS)('reads %s back from the values its preset generates', (version) => {
    expect(awgClientVersion(generateAwgObfuscation(version))).toBe(version);
  });

  it('places a hand-edited set on the oldest version that parses every field set', () => {
    const v10 = generateAwgObfuscation('1.0');
    expect(awgClientVersion({ ...v10, h2: '600000000-700000000' })).toBe('2.0');
    expect(awgClientVersion({ ...v10, i1: '<r 64>' })).toBe('2.0');
    const v31WithoutKey = { ...generateAwgObfuscation('3.1'), headerProtectionKey: '' };
    expect(awgClientVersion(v31WithoutKey)).toBe('3.1');
    expect(awgClientVersion({ ...v10, keepaliveTimeout: '8-12' })).toBe('3.1');
    // The save keeps a blank-looking value and every emitter writes its line.
    expect(awgClientVersion({ ...v10, i1: ' ' })).toBe('2.0');
    expect(awgClientVersion({ ...v10, rekeyTimeout: ' ' })).toBe('3.1');
  });

  // What the inbound form sends: the form schema, then the wire adapter.
  const savedServer = (server: Record<string, unknown>): unknown => {
    const values = { port: 51820, protocol: 'amneziawg', settings: { server, clients: [] } };
    const parsed = InboundFormSchema.parse(values);
    const wire = formValuesToWirePayload(parsed, { omitClients: true });
    return (JSON.parse(wire.settings) as { server: unknown }).server;
  };

  it.each([
    ['explicit zero S3/S4', { s3: 0, s4: 0 }, '1.0'],
    ['cleared S3', { s3: null }, '2.0'],
    ['cleared S4', { s4: null }, '2.0'],
    ['missing S3/S4', { s3: undefined, s4: undefined }, '2.0'],
    ['a hand-added I1', { i1: '<r 64>' }, '2.0'],
    ['a hand-added range', { h3: '1200000000-1300000000' }, '2.0'],
    ['a hand-added timing', { rekeyAfterTime: '110-130' }, '3.1'],
  ])('shows on a 1.0 set with %s the version the save writes', (_name, edit, version) => {
    const draft = { ...generateAwgObfuscation('1.0'), ...edit };
    expect(awgClientVersion(draft)).toBe(version);
    expect(awgClientVersion(savedServer(draft))).toBe(version);
  });

  it('shows a 2.0 set with cleared S3 and S4 as 2.0, as the save fills both back', () => {
    const draft = { ...generateAwgObfuscation('2.0'), s3: null, s4: null };
    expect(savedServer(draft)).toMatchObject({ s3: 10, s4: 5 });
    expect(awgClientVersion(draft)).toBe('2.0');
  });

  it('claims no older client for a draft the save would reject', () => {
    const draft = { ...generateAwgObfuscation('1.0'), s1: 5000 };
    expect(() => savedServer(draft)).toThrow();
    expect(awgClientVersion(draft)).toBe('3.1');
  });

  it.each(AWG_CLIENT_VERSIONS)(
    'produces %s values the hand-written schema keeps as they are',
    (version) => {
      const o = generateAwgObfuscation(version);
      expect(AmneziawgServerSchema.parse({ ...o, privateKey: 'p', publicKey: 'P' })).toMatchObject(
        o,
      );
    },
  );
});

/*
 * Drift guard for the three-way mirror: the hand-written AmneziawgServerSchema,
 * the Go ServerSettings struct, and the openapigen output must agree on the
 * field set. Comparing hand-written vs generated keys catches a field added on
 * one side but forgotten on the other before it silently drops from configs.
 */
describe('AmneziawgServerSchema parity with generated ServerSettings', () => {
  it('declares exactly the generated key set', () => {
    const handwritten = Object.keys(AmneziawgServerSchema.shape).sort();
    const generated = Object.keys(ServerSettingsSchema.shape).sort();
    expect(handwritten).toEqual(generated);
  });
});
