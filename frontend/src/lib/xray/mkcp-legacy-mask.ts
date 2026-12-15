import type { FinalMaskStreamSettings } from '@/schemas/protocols/stream/finalmask';

// Share-link mKCP headerType values and the mkcp-legacy mask header each one stands for.
export const KCP_HEADER_TYPE_TO_MASK: Record<string, string> = {
  dns: 'dns',
  dtls: 'dtls',
  srtp: 'srtp',
  utp: 'utp',
  'wechat-video': 'wechat',
  wireguard: 'wireguard',
};

const MASK_TO_KCP_HEADER_TYPE: Record<string, string> = Object.fromEntries(
  Object.entries(KCP_HEADER_TYPE_TO_MASK).map(([headerType, mask]) => [mask, headerType]),
);

export interface KcpLegacyShareFields {
  headerType: string;
  seed: string;
}

// Mirrors extractKcpShareFields in internal/sub: an empty-header mask carries the seed, a
// known header the headerType, and a later mask of the same kind wins.
export function kcpLegacyShareFields(
  finalmask: FinalMaskStreamSettings | undefined,
): KcpLegacyShareFields {
  const fields: KcpLegacyShareFields = { headerType: '', seed: '' };
  const udp: unknown[] = Array.isArray(finalmask?.udp) ? finalmask.udp : [];
  for (const raw of udp) {
    const mask = raw as { type?: unknown; settings?: Record<string, unknown> } | null;
    if (mask?.type !== 'mkcp-legacy') continue;
    const header = typeof mask.settings?.header === 'string' ? mask.settings.header : '';
    const value = typeof mask.settings?.value === 'string' ? mask.settings.value : '';
    if (header === '') fields.seed = value;
    else if (Object.hasOwn(MASK_TO_KCP_HEADER_TYPE, header)) {
      fields.headerType = MASK_TO_KCP_HEADER_TYPE[header];
    }
  }
  return fields;
}
