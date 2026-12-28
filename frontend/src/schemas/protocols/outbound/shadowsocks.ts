import { z } from 'zod';

import { PortSchema } from '@/schemas/primitives';
import { SSMethodSchema } from '@/schemas/protocols/shared/shadowsocks';

export const ShadowsocksOutboundSettingsSchema = z.object({
  address: z.string().min(1),
  port: PortSchema,
  password: z.string().min(1),
  method: SSMethodSchema,
  uot: z.boolean().optional(),
  UoTVersion: z.number().int().min(1).max(2).optional(),
});
export type ShadowsocksOutboundSettings = z.infer<typeof ShadowsocksOutboundSettingsSchema>;
