import { z } from 'zod';

import { SockoptStreamSettingsSchema } from '@/schemas/protocols/stream/sockopt';

export const TlsVersionSchema = z.enum(['1.0', '1.1', '1.2', '1.3']);
export type TlsVersion = z.infer<typeof TlsVersionSchema>;

// Xray's uTLS fingerprints — used both for TLS and Reality. Kept here (not
// in primitives/) because the only consumer is security/tls.ts and
// security/reality.ts via re-import.
export const UtlsFingerprintSchema = z.enum([
  'chrome',
  'firefox',
  'safari',
  'ios',
  'android',
  'edge',
  '360',
  'qq',
  'random',
  'randomized',
  'randomizednoalpn',
  'unsafe',
  'hellofirefox_148',
  'hellochrome_131',
  'hellochrome_133',
  'hellochrome_155',
  'hellosafari_26_3',
]);
export type UtlsFingerprint = z.infer<typeof UtlsFingerprintSchema>;

// The core takes any letter case and knows more versioned names (hellochrome_120, …) than the
// form lists.
export const StoredFingerprintSchema = z.preprocess(
  (value) => (typeof value === 'string' ? value.toLowerCase() : value),
  z.union([UtlsFingerprintSchema, z.string().regex(/^hello[a-z0-9_]+$/)]),
);

export const TlsFingerprintSchema = z.union([StoredFingerprintSchema, z.literal('')]);
export type TlsFingerprint = z.infer<typeof TlsFingerprintSchema>;

export const AlpnSchema = z.enum(['h3', 'h2', 'http/1.1']);
export type Alpn = z.infer<typeof AlpnSchema>;

export const TlsCertUsageSchema = z.enum(['encipherment', 'verify', 'issue']);
export type TlsCertUsage = z.infer<typeof TlsCertUsageSchema>;

// TLS certs on the wire come in two shapes — file-backed or inline. The
// panel class collapses them into one with a `useFile` boolean; we model
// the wire shape as a DU so saves round-trip without the boolean leaking.
export const TlsCertFileSchema = z.object({
  certificateFile: z.string().min(1),
  keyFile: z.string().min(1),
  ocspStapling: z.number().default(0),
  oneTimeLoading: z.boolean().default(false),
  usage: TlsCertUsageSchema.default('encipherment'),
  buildChain: z.boolean().default(false),
});
export const TlsCertInlineSchema = z.object({
  certificate: z.array(z.string()),
  key: z.array(z.string()),
  ocspStapling: z.number().default(0),
  oneTimeLoading: z.boolean().default(false),
  usage: TlsCertUsageSchema.default('encipherment'),
  buildChain: z.boolean().default(false),
});
export const TlsCertSchema = z.union([
  TlsCertFileSchema,
  TlsCertInlineSchema,
  // Verification CAs contain only public certificates. Their omitted private
  // keys must survive reading a saved inbound for details and share links.
  TlsCertFileSchema.extend({ usage: z.literal('verify'), keyFile: z.string().optional() }),
  TlsCertInlineSchema.extend({ usage: z.literal('verify'), key: z.array(z.string()).optional() }),
]);
export type TlsCert = z.infer<typeof TlsCertSchema>;

// A stored certificate predates the panel's `useFile` toggle when the boolean is
// absent; infer the editor mode from whichever half of the credential is filled.
export function tlsCertUsesFiles(cert: {
  useFile?: unknown;
  certificateFile?: unknown;
  keyFile?: unknown;
  certificate?: unknown;
  key?: unknown;
}): boolean {
  if (typeof cert.useFile === 'boolean') return cert.useFile;
  const hasInline =
    (Array.isArray(cert.certificate) && cert.certificate.length > 0) ||
    (Array.isArray(cert.key) && cert.key.length > 0);
  return !!cert.certificateFile || !!cert.keyFile || !hasInline;
}

// xray-core hex-decodes each comma-separated pin (OpenSSL colons allowed) into a 32-byte
// SHA-256 and refuses the whole config otherwise (infra/conf/transport_security.go).
export function isCertPinList(value: string): boolean {
  return value
    .split(',')
    .map((pin) => pin.trim().replaceAll(':', ''))
    .every((pin) => pin === '' || /^[0-9a-f]{64}$/i.test(pin));
}

export const CertPinListSchema = z
  .string()
  .default('')
  .refine(isCertPinList, 'pages.xray.outboundForm.pinnedSha256Invalid');

export const TlsClientSettingsSchema = z.object({
  // '' = None. Hysteria rejects uTLS fingerprints, and a chrome default
  // silently flipped the form's None back to chrome on every save.
  fingerprint: TlsFingerprintSchema.default(''),
  echConfigList: z.string().default(''),
  pinnedPeerCertSha256: z.array(z.string()).default([]),
  // Panel-only client directive (v2rayN `vcn`): verify the server certificate
  // against this name instead of the SNI. Comma-separated names. Shipped in
  // share links / subscriptions; the modern replacement for `allowInsecure`,
  // which xray-core removed after 2026-06-01.
  verifyPeerCertByName: z.string().default(''),
});
export type TlsClientSettings = z.infer<typeof TlsClientSettingsSchema>;

// `serverName` is the SNI; the class field is `sni` internally but on the
// wire stays `serverName` to match Xray's config schema.
export const TlsStreamSettingsSchema = z.object({
  serverName: z.string().default(''),
  minVersion: TlsVersionSchema.default('1.2'),
  maxVersion: TlsVersionSchema.default('1.3'),
  cipherSuites: z.string().default(''),
  rejectUnknownSni: z.boolean().default(false),
  disableSystemRoot: z.boolean().default(false),
  enableSessionResumption: z.boolean().default(false),
  certificates: z.array(TlsCertSchema).default([]),
  // Empty leaves the choice to the core, which offers h3 for Hysteria and MASQUE and h2 elsewhere.
  alpn: z.array(AlpnSchema).default([]),
  echServerKeys: z.string().default(''),
  // Server-side TLS fields (xray-core TLSConfig top-level): survive the
  // panel-only `settings` strip and reach the runtime config. Optional so
  // existing inbounds round-trip unchanged.
  curvePreferences: z.array(z.string()).optional(),
  masterKeyLog: z.string().optional(),
  useSystemCA: z.boolean().optional(),
  echSockopt: SockoptStreamSettingsSchema.optional(),
  settings: TlsClientSettingsSchema.default({
    fingerprint: '',
    echConfigList: '',
    pinnedPeerCertSha256: [],
    verifyPeerCertByName: '',
  }),
});
export type TlsStreamSettings = z.infer<typeof TlsStreamSettingsSchema>;
