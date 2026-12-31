import { z } from 'zod';

// Each list has an add button, so a row can be left empty. The core stops on an empty entry.
const FilledRowsSchema = z
  .array(z.string())
  .transform((rows) => rows.map((row) => row.trim()).filter(Boolean));

export const TunInboundSettingsSchema = z.object({
  // Blank lets the core pick a free interface name.
  name: z.string().default(''),
  // Windows: the tunnel type a new Wintun adapter is created with (core default Wintun).
  desc: z.string().optional(),
  // Windows, xray-core 26.12.22 (#7460): the GUID of a new Wintun adapter (derived from the name when unset).
  guid: z.string().optional(),
  mtu: z.number().int().min(0).default(1500),
  gateway: FilledRowsSchema.default([]),
  dns: FilledRowsSchema.default([]),
  userLevel: z.number().int().min(0).default(0),
  autoSystemRoutingTable: FilledRowsSchema.default([]),
  autoOutboundsInterface: z.string().optional(),
  // xray-core 26.9.30: the first acts on Linux, the second (named values or "tcp/<port>") on Windows.
  autoSystemDnsToGateway: z.boolean().optional(),
  autoSystemWfpBlockLeak: z.array(z.string()).optional(),
});
export type TunInboundSettings = z.infer<typeof TunInboundSettingsSchema>;
