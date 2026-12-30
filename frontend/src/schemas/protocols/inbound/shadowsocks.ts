import { z } from 'zod';

import { SSInboundMethodSchema } from '../shared/shadowsocks';

export const SSNetworkSchema = z.enum(['tcp', 'udp', 'tcp,udp']);
export type SSNetwork = z.infer<typeof SSNetworkSchema>;

// On a single-user shadowsocks inbound the client carries no method/password
// of its own — the inbound-level method+password are authoritative. On a
// 2022-blake3 multi-user setup each client provides its own password (and
// optionally a per-client method).
export const ShadowsocksClientSchema = z.object({
  method: z.string().default(''),
  password: z.string().default(''),
  email: z.string().min(1),
  limitIp: z.number().int().min(0).default(0),
  totalGB: z.number().int().min(0).default(0),
  expiryTime: z.number().int().default(0),
  enable: z.boolean().default(true),
  tgId: z
    .union([z.number(), z.string()])
    .transform((v) => Number(v) || 0)
    .default(0),
  subId: z.string().default(''),
  comment: z.string().default(''),
  reset: z.number().int().min(0).default(0),
  created_at: z.number().int().optional(),
  updated_at: z.number().int().optional(),
});
export type ShadowsocksClient = z.infer<typeof ShadowsocksClientSchema>;

export const ShadowsocksInboundSettingsSchema = z.object({
  method: SSInboundMethodSchema.default('2022-blake3-aes-256-gcm'),
  password: z.string().default(''),
  network: SSNetworkSchema.default('tcp,udp'),
  // Not in the form: the policy level and the statistics name of a server without clients.
  level: z.number().int().min(0).optional(),
  email: z.string().optional(),
  clients: z.array(ShadowsocksClientSchema).default([]),
});
export type ShadowsocksInboundSettings = z.infer<typeof ShadowsocksInboundSettingsSchema>;
