import { isCIDR, MAX_RANDOM_CIDR_COUNT, randomIPsFromCIDR } from '@/lib/hosts/host-cidr';
import type { ExternalProxyEntry } from '@/schemas/protocols/stream/external-proxy';
import type { HostRecord } from '@/schemas/api/host';
import type { Inbound } from '@/schemas/api/inbound';
import { resolveAddr } from '@/lib/xray/inbound-link';

function splitAdvertisedHost(value: string, inboundPort: number): [string, number] {
  const host = value.trim();
  if (host.split(':').length > 2 && !host.includes('[')) {
    return [host, inboundPort];
  }
  let addr = host;
  let port = 0;
  const lastColon = host.lastIndexOf(':');
  if (lastColon !== -1 && lastColon < host.length - 1) {
    const portStr = host.slice(lastColon + 1);
    if (/^\d+$/.test(portStr)) {
      const parsed = Number(portStr);
      if (parsed >= 0 && parsed <= 65535) {
        addr = host.slice(0, lastColon);
        port = parsed;
      }
    }
  }
  if (addr.startsWith('[') && addr.endsWith(']')) {
    addr = addr.slice(1, -1);
  }
  return [addr, port === 0 ? inboundPort : port];
}

interface HostEndpoint {
  dest: string;
  port: number;
  remark: string;
  finalMask?: string;
}

// hostEndpointsFor mirrors the backend hostEndpoints for the tunnel links of the inbounds page:
// enabled Hosts of raw subscriptions only; a blank address or port inherits the inbound's.
function hostEndpointsFor(
  records: HostRecord[],
  inboundId: number,
  inboundPort: number,
  defaultDest: string,
): HostEndpoint[] {
  const endpoints: HostEndpoint[] = [];
  for (const record of records) {
    if (
      record.isDisabled ||
      !record.inboundIds.includes(inboundId) ||
      record.excludeFromSubTypes?.includes('raw')
    ) {
      continue;
    }
    const finalMask = record.finalMask ? { finalMask: record.finalMask } : {};

    for (const value of record.hosts) {
      const [address, port] = splitAdvertisedHost(value, inboundPort);
      const dest = address || defaultDest;
      if (isCIDR(dest)) {
        const count = Math.min(Math.max(record.randomCount ?? 1, 1), MAX_RANDOM_CIDR_COUNT);
        const ips = randomIPsFromCIDR(dest, count);
        if (ips.length > 0) {
          for (let i = 0; i < ips.length; i++) {
            let remark = record.remark ?? '';
            if (ips.length > 1) {
              remark = record.remark ? `${record.remark} - ${i + 1}` : `${i + 1}`;
            }
            endpoints.push({ dest: ips[i]!, port, remark, ...finalMask });
          }
          continue;
        }
      }
      endpoints.push({ dest, port, remark: record.remark || '', ...finalMask });
    }
  }
  return endpoints;
}

// allHostsExcluded mirrors the backend's closed case: the inbound has enabled Hosts and every one
// is excluded from raw subscriptions, so it renders nothing instead of its own address.
export function allHostsExcluded(records: HostRecord[], inboundId: number): boolean {
  const enabled = records.filter((r) => !r.isDisabled && r.inboundIds.includes(inboundId));
  return enabled.length > 0 && enabled.every((r) => r.excludeFromSubTypes?.includes('raw'));
}

// The tunnel peer links the panel still builds itself; every other link arrives from
// the backend with Hosts already applied.
const HOST_LINK_PROTOCOLS: ReadonlySet<string> = new Set(['wireguard', 'amneziawg']);

export function hostLinksClosed(
  inbound: Inbound,
  inboundId: number,
  records: HostRecord[],
): boolean {
  return HOST_LINK_PROTOCOLS.has(inbound.protocol) && allHostsExcluded(records, inboundId);
}

export function withHostEndpoints(
  inbound: Inbound,
  inboundId: number,
  records: HostRecord[],
  hostOverride: string,
  fallbackHostname: string,
): Inbound {
  if (!HOST_LINK_PROTOCOLS.has(inbound.protocol)) return inbound;
  const defaultDest = resolveAddr(inbound, hostOverride, fallbackHostname);
  const endpoints = hostEndpointsFor(records, inboundId, inbound.port, defaultDest);
  if (endpoints.length === 0) return inbound;
  const externalProxy: ExternalProxyEntry[] = endpoints.map(
    ({ dest, port, remark, finalMask }) => ({
      forceTls: 'same',
      dest,
      port,
      remark,
      ...(finalMask ? { finalMask } : {}),
    }),
  );
  return {
    ...inbound,
    streamSettings: { ...inbound.streamSettings, externalProxy },
  } as Inbound;
}
