import {
  canonicalSniffingDests,
  DEFAULT_SNIFFING,
  SniffingDestSchema,
  type Sniffing,
  type SniffingDest,
} from '@/schemas/primitives/sniffing';
import { asStringList } from '@/lib/xray/csv';

const isSniffingDest = (dest: string): dest is SniffingDest =>
  SniffingDestSchema.safeParse(dest).success;

// One reader for every xray SniffingConfig the panel edits: an inbound, a VLESS reverse, a loopback.
export function sniffingFromWire(raw: unknown): Sniffing {
  const r = (raw && typeof raw === 'object' ? raw : {}) as Record<string, unknown>;
  const enabled = r.enabled === true;
  // Enabled without a list means "override nothing"; only a block that is off gets the preset.
  const preset = !enabled && r.destOverride === undefined;
  return {
    enabled,
    destOverride: preset
      ? [...DEFAULT_SNIFFING.destOverride]
      : asStringList(canonicalSniffingDests(r.destOverride)).filter(isSniffingDest),
    metadataOnly: r.metadataOnly === true,
    routeOnly: r.routeOnly === true,
    ipsExcluded: asStringList(r.ipsExcluded),
    domainsExcluded: asStringList(r.domainsExcluded),
  };
}
