import type { DNSOutboundSettings } from '@/schemas/protocols/outbound/dns';

export function createDefaultDNSOutboundSettings(): DNSOutboundSettings {
  return {
    rewriteNetwork: '',
    rewriteAddress: '',
    rewritePort: 53,
    userLevel: 0,
    rules: [],
  };
}
