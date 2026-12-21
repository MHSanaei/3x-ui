import { z } from 'zod';

import { AmneziawgInboundSettingsSchema } from './amneziawg';
import { HttpInboundSettingsSchema } from './http';
import { HysteriaInboundSettingsSchema } from './hysteria';
import { MasqueInboundSettingsSchema } from './masque';
import { MixedInboundSettingsSchema } from './mixed';
import { MtprotoInboundSettingsSchema } from './mtproto';
import { ShadowsocksInboundSettingsSchema } from './shadowsocks';
import { TrojanInboundSettingsSchema } from './trojan';
import { TuicInboundSettingsSchema } from './tuic';
import { TunInboundSettingsSchema } from './tun';
import { TunnelInboundSettingsSchema } from './tunnel';
import { VlessInboundSettingsSchema } from './vless';
import { VmessInboundSettingsSchema } from './vmess';
import { WireguardInboundSettingsSchema } from './wireguard';
import {
  AnyconnectInboundSettingsSchema,
  Ikev2InboundSettingsSchema,
  L2tpInboundSettingsSchema,
  OpenvpnInboundSettingsSchema,
  PptpInboundSettingsSchema,
} from './virtualtunnel';

export * from './amneziawg';
export * from './http';
export * from './hysteria';
export * from './masque';
export * from './mixed';
export * from './mtproto';
export * from './shadowsocks';
export * from './trojan';
export * from './tuic';
export * from './tun';
export * from './tunnel';
export * from './vless';
export * from './vmess';
export * from './wireguard';
export * from './virtualtunnel';

// Tagged-wrapper discriminated union. The discriminator (`protocol`) lives on
// the wrapper, not inside `settings`, mirroring the wire format Xray emits:
//   { protocol: 'vless', settings: { clients: [...], ... }, ... }
// Consumers narrow on `.protocol` and TypeScript narrows `.settings` to the
// matching leaf type.
export const InboundSettingsSchema = z.discriminatedUnion('protocol', [
  z.object({ protocol: z.literal('vmess'), settings: VmessInboundSettingsSchema }),
  z.object({ protocol: z.literal('vless'), settings: VlessInboundSettingsSchema }),
  z.object({ protocol: z.literal('trojan'), settings: TrojanInboundSettingsSchema }),
  z.object({ protocol: z.literal('shadowsocks'), settings: ShadowsocksInboundSettingsSchema }),
  z.object({ protocol: z.literal('wireguard'), settings: WireguardInboundSettingsSchema }),
  z.object({ protocol: z.literal('hysteria'), settings: HysteriaInboundSettingsSchema }),
  z.object({ protocol: z.literal('http'), settings: HttpInboundSettingsSchema }),
  z.object({ protocol: z.literal('mixed'), settings: MixedInboundSettingsSchema }),
  z.object({ protocol: z.literal('tunnel'), settings: TunnelInboundSettingsSchema }),
  z.object({ protocol: z.literal('tun'), settings: TunInboundSettingsSchema }),
  z.object({ protocol: z.literal('mtproto'), settings: MtprotoInboundSettingsSchema }),
  z.object({ protocol: z.literal('amneziawg'), settings: AmneziawgInboundSettingsSchema }),
  z.object({ protocol: z.literal('tuic'), settings: TuicInboundSettingsSchema }),
  z.object({ protocol: z.literal('masque'), settings: MasqueInboundSettingsSchema }),
  z.object({ protocol: z.literal('openvpn'), settings: OpenvpnInboundSettingsSchema }),
  z.object({ protocol: z.literal('l2tp'), settings: L2tpInboundSettingsSchema }),
  z.object({ protocol: z.literal('pptp'), settings: PptpInboundSettingsSchema }),
  z.object({ protocol: z.literal('ikev2'), settings: Ikev2InboundSettingsSchema }),
  z.object({ protocol: z.literal('anyconnect'), settings: AnyconnectInboundSettingsSchema }),
]);
export type InboundSettings = z.infer<typeof InboundSettingsSchema>;
