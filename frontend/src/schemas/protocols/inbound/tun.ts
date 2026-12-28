import { z } from 'zod';

export const TunInboundSettingsSchema = z.object({
  name: z.string().default('xray0'),
  // Windows: the tunnel type a new Wintun adapter is created with (core default Wintun).
  desc: z.string().optional(),
  // Windows, xray-core 26.12.22 (#7460): the GUID of a new Wintun adapter (derived from the name when unset).
  guid: z.string().optional(),
  mtu: z.number().int().min(0).default(1500),
  gateway: z.array(z.string()).default([]),
  dns: z.array(z.string()).default([]),
  userLevel: z.number().int().min(0).default(0),
  autoSystemRoutingTable: z.array(z.string()).default([]),
  autoOutboundsInterface: z.string().default('auto'),
  // xray-core 26.9.30: the first acts on Linux, the second (named values or "tcp/<port>") on Windows.
  autoSystemDnsToGateway: z.boolean().optional(),
  autoSystemWfpBlockLeak: z.array(z.string()).optional(),
});
export type TunInboundSettings = z.infer<typeof TunInboundSettingsSchema>;
