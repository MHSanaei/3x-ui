import { z } from 'zod';

import { PortSchema } from '@/schemas/primitives';
import { VmessSecuritySchema } from '@/schemas/protocols/shared/vmess';

export const VmessOutboundSettingsSchema = z.object({
  address: z.string().min(1),
  port: PortSchema,
  id: z.uuid(),
  security: VmessSecuritySchema.default('auto'),
});
export type VmessOutboundSettings = z.infer<typeof VmessOutboundSettingsSchema>;
