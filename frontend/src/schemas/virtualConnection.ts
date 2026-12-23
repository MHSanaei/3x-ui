import { z } from 'zod';

export const VIRTUAL_TUNNEL_PROTOCOLS = ['openvpn'] as const;

export const VirtualConnectionSchema = z.object({
  inboundId: z.number().int(),
  protocol: z.enum(VIRTUAL_TUNNEL_PROTOCOLS),
  remark: z.string(),
  tag: z.string(),
  enable: z.boolean(),
  server: z.string(),
  port: z.number().int(),
  transport: z.string().optional(),
  username: z.string(),
  password: z.string(),
  config: z.string().optional(),
  configFilename: z.string().optional(),
});

export const VirtualConnectionsSchema = z.array(VirtualConnectionSchema);

export type VirtualConnection = z.infer<typeof VirtualConnectionSchema>;
