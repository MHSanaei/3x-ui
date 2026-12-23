import type { OpenVPNStatus } from '@/schemas/xray';

export interface OutboundRow {
  key: number;
  testKey: string;
  tag?: string;
  enabled?: boolean;
  /** Set while the outbound is out of the running config: '' when disabled, else the tag it dials through. */
  lostVia?: string;
  protocol?: string;
  streamSettings?: { network?: string; security?: string };
  settings?: Record<string, unknown>;
  openvpnStatus?: OpenVPNStatus | { state: 'disabled' | 'notApplied'; error?: undefined };
}
