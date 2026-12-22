import { z } from 'zod';

import { PortSchema } from '@/schemas/primitives';

export const TrojanOutboundSettingsSchema = z.object({
  address: z.string().min(1),
  port: PortSchema,
  password: z.string().min(1),
});
export type TrojanOutboundSettings = z.infer<typeof TrojanOutboundSettingsSchema>;
