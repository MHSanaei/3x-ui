import { z } from 'zod';

import { coreEnum } from '@/schemas/primitives/core-enum';

export const SockoptDomainStrategySchema = coreEnum(
  [
    'AsIs',
    'UseIP',
    'UseIPv6v4',
    'UseIPv6',
    'UseIPv4v6',
    'UseIPv4',
    'ForceIP',
    'ForceIPv6v4',
    'ForceIPv6',
    'ForceIPv4v6',
    'ForceIPv4',
  ],
  'AsIs',
);
export type SockoptDomainStrategy = z.infer<typeof SockoptDomainStrategySchema>;

export const TproxyModeSchema = coreEnum(['off', 'redirect', 'tproxy'], 'off');
export type TproxyMode = z.infer<typeof TproxyModeSchema>;

export const AddressPortStrategySchema = coreEnum(
  [
    'none',
    'SrvPortOnly',
    'SrvAddressOnly',
    'SrvPortAndAddress',
    'TxtPortOnly',
    'TxtAddressOnly',
    'TxtPortAndAddress',
  ],
  'none',
);
export type AddressPortStrategy = z.infer<typeof AddressPortStrategySchema>;

export const HappyEyeballsSchema = z.object({
  tryDelayMs: z.number().int().min(0).default(0),
  prioritizeIPv6: z.boolean().default(false),
  interleave: z.number().int().min(0).default(1),
  maxConcurrentTry: z.number().int().min(0).default(4),
});
export type HappyEyeballs = z.infer<typeof HappyEyeballsSchema>;

// The core leaves Happy Eyeballs off at a delay of 0, so switching it on has to bring one.
export function newHappyEyeballs(): HappyEyeballs {
  return HappyEyeballsSchema.parse({ tryDelayMs: 250 });
}

export const CustomSockoptSchema = z.object({
  system: z.enum(['linux', 'windows', 'darwin']).optional(),
  // Prefix of tcp4/tcp6/udp4/udp6; the core tries an option without one on every socket.
  network: z.string().optional(),
  type: z.enum(['int', 'str']),
  level: z.string().default('6'),
  opt: z.string(),
  value: z.preprocess((v) => (typeof v === 'number' ? String(v) : v), z.string()),
});
export type CustomSockopt = z.infer<typeof CustomSockoptSchema>;

// The core matches keys case-insensitively, so a config in these spellings runs as written.
export function canonicalSockoptKeys(value: unknown): unknown {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return value;
  const { v6only, tcpCongestion, ...sockopt } = value as Record<string, unknown>;
  if (v6only !== undefined) sockopt.V6Only ??= Boolean(v6only);
  if (tcpCongestion !== undefined) sockopt.tcpcongestion ??= tcpCongestion;
  return sockopt;
}

const SockoptObjectSchema = z.object({
  acceptProxyProtocol: z.boolean().default(false),
  tcpFastOpen: z.union([z.boolean(), z.number().int()]).default(false),
  mark: z.number().int().default(0),
  tproxy: TproxyModeSchema.default('off'),
  tcpMptcp: z.boolean().default(false),
  penetrate: z.boolean().default(false),
  domainStrategy: SockoptDomainStrategySchema.default('AsIs'),
  // 0 = omit on the wire; the old defaults were the xray docs example and
  // throttled long-haul links.
  tcpMaxSeg: z.number().int().min(0).default(0),
  dialerProxy: z.string().default(''),
  // Signed as xray-core accepts: Linux/macOS, a positive idle or interval wins
  // over a negative counterpart; Windows branches on idle. Keep both values.
  tcpKeepAliveInterval: z.int32().default(0),
  tcpKeepAliveIdle: z.int32().default(0),
  tcpUserTimeout: z.number().int().min(0).default(0),
  // Any algorithm the kernel has; absent leaves the system default.
  tcpcongestion: z.string().optional(),
  V6Only: z.boolean().default(false),
  tcpWindowClamp: z.number().int().min(0).default(0),
  interface: z.string().default(''),
  trustedXForwardedFor: z.array(z.string()).default([]),
  addressPortStrategy: AddressPortStrategySchema.default('none'),
  happyEyeballs: HappyEyeballsSchema.optional(),
  customSockopt: z.array(CustomSockoptSchema).default([]),
});
export const SockoptStreamSettingsSchema = z.preprocess(canonicalSockoptKeys, SockoptObjectSchema);
export type SockoptStreamSettings = z.infer<typeof SockoptStreamSettingsSchema>;

// What a form writes when the block is switched on; a stored block never gains a value from here.
export function newSockoptSettings(): SockoptStreamSettings {
  return SockoptStreamSettingsSchema.parse({ tcpcongestion: 'bbr' });
}
