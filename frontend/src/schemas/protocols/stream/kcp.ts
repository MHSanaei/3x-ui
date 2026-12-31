import { z } from 'zod';

// The core sets no upper MTU, but writes each segment into an 8192-byte buffer and panics past it.
export const KCP_MTU_MAX = 8192;

// The defaults are what the core uses for a missing key, because a save writes them into the row.
export const KcpStreamSettingsSchema = z.object({
  mtu: z.number().int().min(21).max(KCP_MTU_MAX).default(1350),
  tti: z.number().int().min(10).max(1000).default(50),
  uplinkCapacity: z.number().int().min(0).default(5),
  downlinkCapacity: z.number().int().min(0).default(20),
  cwndMultiplier: z.number().int().min(1).default(1),
  maxSendingWindow: z.number().int().min(0).default(2097152),
});
export type KcpStreamSettings = z.infer<typeof KcpStreamSettingsSchema>;
