import type { OpenVPNStatus } from '@/schemas/xray';

export interface OutboundRow {
  key: number;
  testKey: string;
  tag?: string;
  protocol?: string;
  streamSettings?: { network?: string; security?: string };
  settings?: Record<string, unknown>;
  openvpnStatus?: OpenVPNStatus | { state: 'disabled' | 'notApplied'; error?: undefined };
}
