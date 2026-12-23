import { z } from 'zod';

// Credentials belong to panel clients, not to the inbound: Rebecca's virtual
// tunnel inbounds only carry server settings here.
const commonFields = {
  dnsServers: z.string().default('1.1.1.1'),
};

export const OpenvpnInboundSettingsSchema = z.object({
  ...commonFields,
  ipv4PoolCidr: z.string().trim().min(1).default('10.66.0.0/16'),
  transport: z.enum(['udp', 'tcp']).default('udp'),
});

export type OpenvpnInboundSettings = z.infer<typeof OpenvpnInboundSettingsSchema>;
