import { z } from 'zod';

import { PortSchema } from '@/schemas/primitives';

import { ExternalProxyEntrySchema } from './external-proxy';
import { FinalMaskStreamSettingsSchema } from './finalmask';
import { GrpcStreamSettingsSchema } from './grpc';
import { HttpUpgradeStreamSettingsSchema } from './httpupgrade';
import { HysteriaStreamSettingsSchema } from './hysteria';
import { KcpStreamSettingsSchema } from './kcp';
import { MasqueStreamSettingsSchema } from './masque';
import { canonicalizeStreamNames } from './names';
import { SockoptStreamSettingsSchema } from './sockopt';
import { TcpStreamSettingsSchema } from './tcp';
import { WsStreamSettingsSchema } from './ws';
import { XDriveStreamSettingsSchema } from './xdrive';
import { XHttpStreamSettingsSchema } from './xhttp';

export * from './external-proxy';
export * from './finalmask';
export * from './grpc';
export * from './httpupgrade';
export * from './hysteria';
export * from './kcp';
export * from './masque';
export * from './names';
export * from './sockopt';
export * from './tcp';
export * from './ws';
export * from './xdrive';
export * from './xhttp';

export const NetworkSchema = z.enum([
  'tcp',
  'kcp',
  'ws',
  'grpc',
  'httpupgrade',
  'xhttp',
  'hysteria',
  'xdrive',
  'masque',
]);
export type Network = z.infer<typeof NetworkSchema>;

// Tagged-wrapper DU on `network`. The wire shape uses an asymmetric per-
// network key (`tcpSettings`, `wsSettings`, ...) rather than a single
// `settings` object — same pattern Xray ships and the panel's StreamSettings
// class flattens via toJson. Each branch carries only the matching key so
// fixtures round-trip byte-identical.
//
// The panel offers `hysteria` only to the hysteria protocol. xray-core enforces that pairing
// from the protocol's side alone: VLESS and others also run on it, given hysteriaSettings.auth.
const TransportNetworkSettingsSchema = z.discriminatedUnion('network', [
  z.object({ network: z.literal('tcp'), tcpSettings: TcpStreamSettingsSchema }),
  z.object({ network: z.literal('kcp'), kcpSettings: KcpStreamSettingsSchema }),
  z.object({ network: z.literal('ws'), wsSettings: WsStreamSettingsSchema }),
  z.object({ network: z.literal('grpc'), grpcSettings: GrpcStreamSettingsSchema }),
  z.object({
    network: z.literal('httpupgrade'),
    httpupgradeSettings: HttpUpgradeStreamSettingsSchema,
  }),
  z.object({ network: z.literal('xhttp'), xhttpSettings: XHttpStreamSettingsSchema }),
  z.object({ network: z.literal('hysteria'), hysteriaSettings: HysteriaStreamSettingsSchema }),
  // `masque` pairs only with the masque protocol, in both directions.
  z.object({ network: z.literal('masque'), masqueSettings: MasqueStreamSettingsSchema }),
  // The stream-level address/port is the domain front XDRIVE dials for its storage API.
  z.object({
    network: z.literal('xdrive'),
    xdriveSettings: XDriveStreamSettingsSchema,
    address: z.string().optional(),
    port: PortSchema.optional(),
  }),
]);

// Wireguard (always a UDP listener) and Tunnel (dokodemo-door) expose no
// user-selectable transport: their streamSettings carries no `network` key —
// only security/sockopt, and Tunnel relies on `sockopt.tproxy` for its TProxy
// mode. The transportless branch accepts that shape (network absent), while a
// present-but-invalid network still fails both branches so a typo can't slip
// through. `network: never().optional()` reads as "this key must be absent".
//
// The preprocess folds the core's other names (`method`, `raw`, `rawSettings`, …)
// back into the panel's, so an imported/pasted config keyed on them doesn't
// silently match the transportless branch and lose its transport.
export const NetworkSettingsSchema = z.preprocess(
  (val) => {
    if (!val || typeof val !== 'object' || Array.isArray(val)) return val;
    const stream = { ...(val as Record<string, unknown>) };
    canonicalizeStreamNames(stream);
    return stream;
  },
  z.union([TransportNetworkSettingsSchema, z.object({ network: z.never().optional() })]),
);
export type NetworkSettings = z.infer<typeof NetworkSettingsSchema>;

// Orthogonal extras that ride alongside the network and security branches.
// All optional on the wire — legacy toJson() omits any field whose value
// is empty. The shadow harness treats absent and empty-array as the same
// canonical state.
export const StreamExtrasSchema = z.object({
  externalProxy: z.array(ExternalProxyEntrySchema).optional(),
  finalmask: FinalMaskStreamSettingsSchema.optional(),
  sockopt: SockoptStreamSettingsSchema.optional(),
});
export type StreamExtras = z.infer<typeof StreamExtrasSchema>;
