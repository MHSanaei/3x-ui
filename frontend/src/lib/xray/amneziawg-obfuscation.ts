import type { z } from 'zod';

import { AmneziawgServerSchema } from '@/schemas/protocols/inbound/amneziawg';

/*
 * Client-side AmneziaWG obfuscation generator; its 3.1 set mirrors the ranges and
 * constraints of the Go backend's amneziawg.GenerateObfuscation31
 * (internal/amneziawg/params.go). Exact parity isn't required — the user can
 * edit any field afterward and the backend validates on save — but the two
 * generators must stay range-compatible so a value produced here always
 * passes the Go-side ValidateObfuscation.
 */

const ObfuscationSchema = AmneziawgServerSchema.pick({
  jc: true,
  jmin: true,
  jmax: true,
  s1: true,
  s2: true,
  s3: true,
  s4: true,
  h1: true,
  h2: true,
  h3: true,
  h4: true,
  i1: true,
  i2: true,
  i3: true,
  i4: true,
  i5: true,
  headerProtectionKey: true,
  contentPaddingAddition: true,
  rekeyAfterTime: true,
  rekeyTimeout: true,
  rejectAfterTime: true,
  keepaliveTimeout: true,
  maxHandshakeAttempts: true,
  randomTrailers: true,
  disableCookies: true,
});

export type AwgObfuscation = z.infer<typeof ObfuscationSchema>;

const randInt = (min: number, max: number) => min + Math.floor(Math.random() * (max - min + 1));

// WireGuard's usual tunnel MTU on a 1500-byte host link.
export const DEFAULT_MTU = 1420;

/** Floor for the S4-adjusted default, so a large s4 cannot shrink the tunnel
 * below what clients reliably tolerate. */
export const MIN_MTU = 1280;

// amneziawg-go keeps the MTU as an int32, and Go's MaxMTU bounds rows saved before it was checked.
const MAX_MTU = 65535;

// s4 junk is prepended to every transport packet and never clamped to the MTU,
// so a plain 1420 tunnel fragments once s4 passes 20. Mirrors Go's EffectiveMTU.
export function effectiveMtu(configuredMtu: number | undefined, s4: number | undefined): number {
  if (configuredMtu && configuredMtu > 0) return Math.min(configuredMtu, MAX_MTU);
  const junk = Math.max(s4 ?? 0, 0);
  return Math.max(DEFAULT_MTU - junk, MIN_MTU);
}

/*
 * base64 of 32 crypto-grade random bytes — the exact HeaderProtectionKey
 * shape amneziawg-tools parses and the Go backend validates.
 */
const generateHeaderProtectionKey = (): string => {
  const bytes = new Uint8Array(32);
  crypto.getRandomValues(bytes);
  return btoa(String.fromCharCode(...bytes));
};

/** AmneziaWG client generations a preset targets; a client refuses config lines newer than its own. */
export const AWG_CLIENT_VERSIONS = ['1.0', '2.0', '3.1'] as const;
export type AwgClientVersion = (typeof AWG_CLIENT_VERSIONS)[number];

// One band per H1-H4 keeps them apart; low bound >= 5 (1-4 are vanilla WG message types).
const H_LO = 5;
const H_BAND_SIZE = Math.floor((2147483647 - H_LO + 1) / 4);

const generateHeaders = (pick: (bandLo: number, bandHi: number) => string) => {
  const [h1, h2, h3, h4] = [0, 1, 2, 3].map((i) => {
    const bandLo = H_LO + i * H_BAND_SIZE;
    return pick(bandLo, bandLo + H_BAND_SIZE - 1);
  });
  return { h1, h2, h3, h4 };
};

// Single values, not ranges: with randomTrailers on, a wide range misclassifies transport packets as handshakes (amnezia-vpn/amneziawg-go#183).
const generateHValues = () => generateHeaders((lo, hi) => `${randInt(lo, hi)}`);

// Without a headerProtectionKey a single value puts the same 4 bytes on every packet; a range varies them.
const generateHRanges = () =>
  generateHeaders((lo, hi) => {
    const width = randInt(Math.floor(H_BAND_SIZE / 32), Math.floor(H_BAND_SIZE / 4));
    const start = randInt(lo, hi - width);
    return `${start}-${start + width}`;
  });

const generateJunkAndHandshakePadding = () => {
  const jmin = randInt(40, 89);
  const s1 = randInt(15, 150);
  let s2 = randInt(15, 150);
  while (s1 + 56 === s2) {
    s2 = randInt(15, 150);
  }
  return { jc: randInt(3, 6), jmin, jmax: jmin + randInt(50, 250), s1, s2 };
};

// Everything 1.0 does not read: S3, S4, I1-I5 and H ranges (2.0 reads them all), then 3.x lines.
const UNSET_AFTER_1_0 = {
  s3: 0,
  s4: 0,
  i1: '',
  i2: '',
  i3: '',
  i4: '',
  i5: '',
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

// With trailers and content padding off a transport packet is S4 + 32 bytes plus a multiple of 16,
// so a handshake length off that grid never sends a transport packet through the H1-H3 checks.
const offTransportLengths = (padding: number, messageSize: number, s4: number) =>
  (padding + messageSize - s4 - 32) % 16 !== 0;

const HANDSHAKE_SIZES = { s1: 148, s2: 92, s3: 64 } as const;

/** Whether the given handshake paddings of a profile stay off the transport grid of the S4 it saves. */
export function handshakesOffTransportGrid(
  server: unknown,
  paddings: readonly (keyof typeof HANDSHAKE_SIZES)[],
): boolean {
  const parsed = ObfuscationSchema.safeParse(server ?? {});
  if (!parsed.success) return true;
  const o = parsed.data;
  return paddings.every((s) => offTransportLengths(o[s], HANDSHAKE_SIZES[s], o.s4));
}

const generateAwgObfuscation20 = (): AwgObfuscation => {
  const s4 = randInt(12, 27);
  let handshake = generateJunkAndHandshakePadding();
  while (
    !offTransportLengths(handshake.s1, 148, s4) ||
    !offTransportLengths(handshake.s2, 92, s4)
  ) {
    handshake = generateJunkAndHandshakePadding();
  }
  let s3 = randInt(12, 55);
  // A cookie reply as long as a response would be tested against the H2 range first.
  while (!offTransportLengths(s3, 64, s4) || s3 + 64 === handshake.s2 + 92) {
    s3 = randInt(12, 55);
  }
  return {
    ...UNSET_AFTER_1_0,
    ...handshake,
    s3,
    s4,
    ...generateHRanges(),
    i1: `<r ${randInt(32, 256)}>`,
  };
};

const H_FIELDS = ['h1', 'h2', 'h3', 'h4'] as const;
const V2_SIGNATURE_FIELDS = ['i1', 'i2', 'i3', 'i4', 'i5'] as const;
const V3_STRING_FIELDS = [
  'headerProtectionKey',
  'contentPaddingAddition',
  'rekeyAfterTime',
  'rekeyTimeout',
  'rejectAfterTime',
  'keepaliveTimeout',
  'maxHandshakeAttempts',
] as const;

/** The oldest client generation that reads every field the save would write: the draft goes through
 * the same schema as the save, so a cleared S3/S4 counts as its default. */
export function awgClientVersion(server: unknown): AwgClientVersion {
  const parsed = ObfuscationSchema.safeParse(server ?? {});
  // An invalid draft cannot be saved, so claim no compatibility with older clients.
  if (!parsed.success) return '3.1';
  const o = parsed.data;
  const isSet = (v: string) => v !== '';
  if (o.randomTrailers || o.disableCookies || V3_STRING_FIELDS.some((k) => isSet(o[k]))) {
    return '3.1';
  }
  const hRange = H_FIELDS.some((k) => o[k].includes('-'));
  const signature = V2_SIGNATURE_FIELDS.some((k) => isSet(o[k]));
  if (o.s3 > 0 || o.s4 > 0 || signature || hRange) return '2.0';
  return '1.0';
}

const generateAwgObfuscation10 = (): AwgObfuscation => ({
  ...UNSET_AFTER_1_0,
  ...generateJunkAndHandshakePadding(),
  ...generateHValues(),
});

const generateAwgObfuscation31 = (): AwgObfuscation => {
  const { jc, jmin, jmax, s1, s2 } = generateJunkAndHandshakePadding();
  const { h1, h2, h3, h4 } = generateHValues();

  /*
   * Timing windows bracket WireGuard's stock constants (rekey 120s, reject
   * 180s, retry 5s, keepalive 10s); every reject value exceeds every rekey
   * value by >= 30s by construction, matching the Go generator and its
   * ValidateObfuscation cross-check. Content padding stays <= 64 total for
   * the same MTU-headroom reason that caps s4 at 32.
   */
  const cpLo = randInt(8, 24);
  const rekeyLo = randInt(100, 120);
  const rekeyHi = rekeyLo + randInt(10, 40);
  const rejectLo = rekeyHi + randInt(30, 60);
  const rekeyTimeoutLo = randInt(3, 6);
  const keepaliveLo = randInt(8, 12);
  const attemptsLo = randInt(15, 25);

  return {
    jc,
    jmin,
    jmax,
    s1,
    s2,
    // Floored at 12, not the protocol's 0/8/4 minima: headerProtectionKey is
    // always generated below, and IpcSet rejects it unless every s1-s4 >= 12.
    s3: randInt(12, 55),
    s4: randInt(12, 27),
    h1,
    h2,
    h3,
    h4,
    i1: `<r ${randInt(32, 256)}>`,
    i2: '',
    i3: '',
    i4: '',
    i5: '',
    headerProtectionKey: generateHeaderProtectionKey(),
    contentPaddingAddition: `${cpLo}-${cpLo + randInt(8, 40)}`,
    rekeyAfterTime: `${rekeyLo}-${rekeyHi}`,
    rekeyTimeout: `${rekeyTimeoutLo}-${rekeyTimeoutLo + randInt(1, 4)}`,
    rejectAfterTime: `${rejectLo}-${rejectLo + randInt(30, 90)}`,
    keepaliveTimeout: `${keepaliveLo}-${keepaliveLo + randInt(2, 8)}`,
    maxHandshakeAttempts: `${attemptsLo}-${attemptsLo + randInt(5, 25)}`,
    randomTrailers: true,
    disableCookies: true,
  };
};

const AWG_OBFUSCATION_GENERATORS: Record<AwgClientVersion, () => AwgObfuscation> = {
  '1.0': generateAwgObfuscation10,
  '2.0': generateAwgObfuscation20,
  '3.1': generateAwgObfuscation31,
};

export function generateAwgObfuscation(version: AwgClientVersion = '3.1'): AwgObfuscation {
  return AWG_OBFUSCATION_GENERATORS[version]();
}
