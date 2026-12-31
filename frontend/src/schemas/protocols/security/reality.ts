import { z } from 'zod';

import { StoredFingerprintSchema } from '@/schemas/protocols/security/tls';

// Reality client-side handshake config (sits under the inbound's
// realitySettings.settings on the wire — the panel's class names the field
// `settings` even though it's the "client" half of Reality).
export const RealityClientSettingsSchema = z.object({
  publicKey: z.string().default(''),
  fingerprint: StoredFingerprintSchema.default('chrome'),
  serverName: z.string().default(''),
  spiderX: z.string().default('/'),
  mldsa65Verify: z.string().default(''),
});
export type RealityClientSettings = z.infer<typeof RealityClientSettingsSchema>;

// REALITY fallback rate-limit (xray-core reality.LimitFallback): throttles the
// fallback stream after `afterBytes`, then caps it at `bytesPerSec` with an
// optional `burstBytesPerSec`. Optional so existing inbounds round-trip
// unchanged — the object is only emitted once a user sets a non-zero value.
export const RealityLimitFallbackSchema = z.object({
  afterBytes: z.number().int().min(0).default(0),
  bytesPerSec: z.number().int().min(0).default(0),
  burstBytesPerSec: z.number().int().min(0).default(0),
});
export type RealityLimitFallback = z.infer<typeof RealityLimitFallbackSchema>;

// Reads `dest`, a bare port and `maxTimeDiff` as the core does, so a config from another tool keeps
// its target and clock check; "unsafe" and "hellogolang" become chrome, as REALITY needs uTLS.
export function canonicalRealityValues(value: unknown): unknown {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return value;
  const { dest, maxTimeDiff, ...reality } = value as Record<string, unknown>;
  if (reality.target === undefined || reality.target === '') reality.target = dest;
  if (typeof reality.target === 'number') reality.target = String(reality.target);
  if (reality.target === undefined) delete reality.target;
  if (maxTimeDiff !== undefined) reality.maxTimediff ??= maxTimeDiff;
  const client = reality.settings as Record<string, unknown> | undefined;
  if (typeof client?.fingerprint === 'string') {
    const given = client.fingerprint.toLowerCase();
    const fingerprint = ['', 'unsafe', 'hellogolang'].includes(given) ? 'chrome' : given;
    reality.settings = { ...client, fingerprint };
  }
  return reality;
}

// Reality stream payload. `serverNames` and `shortIds` are stored as
// comma-joined strings in the panel class but ship as string[] on the wire
// — fixtures round-trip through the array form. `target` is the dest host
// Reality piggybacks on; the panel auto-generates random target+SNI when
// blank.
export const RealityStreamSettingsSchema = z.preprocess(
  canonicalRealityValues,
  z.object({
    show: z.boolean().default(false),
    xver: z.number().int().min(0).max(2).default(0),
    target: z.string().default(''),
    // Not in the form: the core works out the network of `target` when this is absent.
    type: z.string().optional(),
    serverNames: z.array(z.string()).default([]),
    privateKey: z.string().default(''),
    minClientVer: z.string().default(''),
    maxClientVer: z.string().default(''),
    maxTimediff: z.number().int().min(0).default(0),
    shortIds: z.array(z.string()).default([]),
    mldsa65Seed: z.string().default(''),
    // Server-side TLS master-key log path (xray-core reality.Config). Optional
    // so existing inbounds round-trip unchanged.
    masterKeyLog: z.string().optional(),
    limitFallbackUpload: RealityLimitFallbackSchema.optional(),
    limitFallbackDownload: RealityLimitFallbackSchema.optional(),
    settings: RealityClientSettingsSchema.default({
      publicKey: '',
      fingerprint: 'chrome',
      serverName: '',
      spiderX: '/',
      mldsa65Verify: '',
    }),
  }),
);
export type RealityStreamSettings = z.infer<typeof RealityStreamSettingsSchema>;
