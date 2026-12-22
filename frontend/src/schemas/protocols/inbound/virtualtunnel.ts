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

export const L2tpInboundSettingsSchema = z.object({
  ...commonFields,
  ipv4PoolCidr: z.string().trim().min(1).default('10.67.0.0/16'),
  ipsecPsk: z.string().default(''),
});

export const PptpInboundSettingsSchema = z.object({
  ...commonFields,
  ipv4PoolCidr: z.string().trim().min(1).default('10.68.0.0/24'),
});

export const Ikev2InboundSettingsSchema = z.object({
  ...commonFields,
  ipv4PoolCidr: z.string().trim().min(1).default('10.70.0.0/16'),
  serverIdentity: z.string().default(''),
  ikeProposals: z.string().default(''),
  espProposals: z.string().default(''),
  routes: z.string().default(''),
});

export const AnyconnectInboundSettingsSchema = z.object({
  ...commonFields,
  ipv4PoolCidr: z.string().trim().min(1).default('10.71.0.0/16'),
});

export type OpenvpnInboundSettings = z.infer<typeof OpenvpnInboundSettingsSchema>;
export type L2tpInboundSettings = z.infer<typeof L2tpInboundSettingsSchema>;
export type PptpInboundSettings = z.infer<typeof PptpInboundSettingsSchema>;
export type Ikev2InboundSettings = z.infer<typeof Ikev2InboundSettingsSchema>;
export type AnyconnectInboundSettings = z.infer<typeof AnyconnectInboundSettingsSchema>;
