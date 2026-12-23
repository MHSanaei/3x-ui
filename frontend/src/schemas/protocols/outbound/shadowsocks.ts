import { z } from 'zod';

import { PortSchema } from '@/schemas/primitives';
import { SSMethodSchema } from '@/schemas/protocols/shared/shadowsocks';

export const ShadowsocksOutboundSettingsSchema = z.object({
  address: z.string().min(1),
  port: PortSchema,
  password: z.string().min(1),
  method: SSMethodSchema,
});
export type ShadowsocksOutboundSettings = z.infer<typeof ShadowsocksOutboundSettingsSchema>;
