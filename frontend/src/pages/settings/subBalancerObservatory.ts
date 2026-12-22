import { PingConfigSchema, type PingConfigObject } from '@/schemas/observatory';
import { DEFAULT_BURST_OBSERVATORY } from '@/pages/xray/balancers/balancer-helpers';

// Single source for the burst-observatory ping defaults: the Zod schema and
// DEFAULT_BURST_OBSERVATORY are kept in sync, so the settings just parse through it.
export const DEFAULT_PING_CONFIG = PingConfigSchema.parse({
  ...DEFAULT_BURST_OBSERVATORY.pingConfig,
});

// The probe values every balancer without an override gets from the panel.
export function parsePingConfig(raw: string): PingConfigObject {
  try {
    return PingConfigSchema.parse(raw ? JSON.parse(raw) : {});
  } catch {
    return DEFAULT_PING_CONFIG;
  }
}
