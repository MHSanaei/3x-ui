export interface ClientUrgencyInput {
  enable?: boolean | null;
  expiryTime?: number | null;
  totalGB?: number | null;
  traffic?: { up?: number | null; down?: number | null } | null;
}

export interface ClientUrgencyOptions {
  now: number;
  expireDiffMs: number;
  trafficDiffBytes: number;
}

export type ClientUrgency = 'depleted' | 'expiring' | null;

export const DEFAULT_EXPIRY_WARNING_MS = 3 * 86_400_000;
export const DEFAULT_TRAFFIC_WARNING_RATIO = 0.15;

export function clientUrgency(
  client: ClientUrgencyInput,
  { now, expireDiffMs, trafficDiffBytes }: ClientUrgencyOptions,
): ClientUrgency {
  const total = client.totalGB || 0;
  const used = (client.traffic?.up || 0) + (client.traffic?.down || 0);
  const expiry = client.expiryTime || 0;
  if ((expiry > 0 && expiry <= now) || (total > 0 && used >= total)) return 'depleted';
  if (client.enable === false) return null;

  const expiryThreshold = Math.max(expireDiffMs, DEFAULT_EXPIRY_WARNING_MS);
  const trafficThreshold = Math.max(trafficDiffBytes, total * DEFAULT_TRAFFIC_WARNING_RATIO);
  const nearExpiry = expiry > 0 && expiry - now < expiryThreshold;
  const nearLimit = total > 0 && total - used < trafficThreshold;
  return nearExpiry || nearLimit ? 'expiring' : null;
}
