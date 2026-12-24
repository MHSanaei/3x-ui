import { z } from 'zod';

// FinalMask is xray-core's late-layer obfuscation wrapper applied AFTER
// the network/security layers. It models per-type masks on TCP and UDP
// plus optional QUIC tuning. The `settings` sub-object is polymorphic on
// `type`; we model the wire-faithful shape with a permissive
// record-of-unknown for `settings` and leave per-type tightening to
// Step 6 — there are 8 UDP mask types plus 4 TCP mask types, each with
// distinct setting fields, and modeling them all as discriminated unions
// here would dwarf the rest of the stream module without buying anything
// the safety net doesn't already cover.

// The share-link generators drop an inbound's own 'filter' (xray-core 26.10.21) and
// 'proxy-protocol' (26.12.22, #7281): they face whatever connects to the listener.
export const TcpMaskTypeSchema = z.enum([
  'fragment',
  'sudoku',
  'header-custom',
  'xmc',
  'filter',
  'proxy-protocol',
]);
export type TcpMaskType = z.infer<typeof TcpMaskTypeSchema>;

export const TcpMaskSchema = z.object({
  type: TcpMaskTypeSchema,
  settings: z.record(z.string(), z.unknown()).optional(),
});
export type TcpMask = z.infer<typeof TcpMaskSchema>;

// 'udphop' and 'turn' (26.12.22, #7532) are client-only in xray-core (they refuse to wrap
// a server socket), so only the client-side mask editors offer them.
export const UdpMaskTypeSchema = z.enum([
  'salamander',
  'mkcp-legacy',
  'header-custom',
  'xdns',
  'xicmp',
  'noise',
  'sudoku',
  'realm',
  'udphop',
  'filter',
  'turn',
]);
export type UdpMaskType = z.infer<typeof UdpMaskTypeSchema>;

export const UdpMaskSchema = z.object({
  type: UdpMaskTypeSchema,
  settings: z.record(z.string(), z.unknown()).optional(),
});
export type UdpMask = z.infer<typeof UdpMaskSchema>;

export const QuicCongestionSchema = z.enum(['reno', 'bbr', 'brutal', 'force-brutal']);
export type QuicCongestion = z.infer<typeof QuicCongestionSchema>;

export const BbrProfileSchema = z.enum(['conservative', 'standard', 'aggressive']);
export type BbrProfile = z.infer<typeof BbrProfileSchema>;

// udpHop declares the hop range advertised to clients as `mport`. xray-core
// 26.9.9 moved actual hopping to the 'udphop' UDP mask and ignores this key,
// which was always inert server-side. preprocess coerces legacy DB rows
// where interval was stored as a number (UI bug — see B19 in commit history).
const StringRangeSchema = z.preprocess((v) => (typeof v === 'number' ? String(v) : v), z.string());

export const QuicUdpHopSchema = z.object({
  ports: StringRangeSchema.default('20000-50000'),
  interval: StringRangeSchema.default('5-10'),
});
export type QuicUdpHop = z.infer<typeof QuicUdpHopSchema>;

// The core reads 0 as "use the default" where a value otherwise has a range.
const zeroOr = (range: z.ZodNumber) => z.union([z.literal(0), range]).optional();

export const QuicParamsSchema = z.object({
  // Absent or empty lets the carrier pick: Hysteria negotiates a rate, the others run BBR.
  congestion: z.union([QuicCongestionSchema, z.literal('')]).optional(),
  bbrProfile: z.union([BbrProfileSchema, z.literal('')]).optional(),
  debug: z.boolean().optional(),
  brutalUp: z.string().optional(),
  brutalDown: z.string().optional(),
  brutalDisableLossCompensation: z.boolean().optional(),
  udpHop: QuicUdpHopSchema.optional(),
  initStreamReceiveWindow: z.number().int().min(0).optional(),
  maxStreamReceiveWindow: z.number().int().min(0).optional(),
  initConnectionReceiveWindow: z.number().int().min(0).optional(),
  maxConnectionReceiveWindow: z.number().int().min(0).optional(),
  maxIdleTimeout: zeroOr(z.number().int().min(4).max(120)),
  keepAlivePeriod: zeroOr(z.number().int().min(2).max(60)),
  disablePathMTUDiscovery: z.boolean().optional(),
  disableChromeParrot: z.boolean().optional(),
  disableGSO: z.boolean().optional(),
  maxIncomingStreams: zeroOr(z.number().int().min(8)),
  disableStatelessReset: z.boolean().optional(),
});
export type QuicParams = z.infer<typeof QuicParamsSchema>;

// `tcp` and `udp` are omitted from the wire entirely when their arrays
// are empty (legacy toJson() drops them). Our default([]) here mirrors
// the parsed-in shape; the shadow harness already treats empty arrays as
// equivalent to absence so both pipelines converge.
export const FinalMaskStreamSettingsSchema = z.object({
  tcp: z.array(TcpMaskSchema).default([]),
  udp: z.array(UdpMaskSchema).default([]),
  quicParams: QuicParamsSchema.optional(),
});
export type FinalMaskStreamSettings = z.infer<typeof FinalMaskStreamSettingsSchema>;
