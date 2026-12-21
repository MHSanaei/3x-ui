import { isCIDR, MAX_RANDOM_CIDR_COUNT, randomIPsFromCIDR } from '@/lib/hosts/host-cidr';
import type { ExternalProxyEntry } from '@/schemas/protocols/stream/external-proxy';
import type { HostFormValues, HostRecord } from '@/schemas/api/host';
import type { Inbound } from '@/schemas/api/inbound';
import { resolveAddr } from '@/lib/xray/inbound-link';

// The subset of a host that affects its share link. Mirrors the fields the
// backend's hostToExternalProxyMap reads.
export type HostLinkInput = Pick<
  HostFormValues,
  | 'security'
  | 'address'
  | 'port'
  | 'remark'
  | 'sni'
  | 'alpn'
  | 'fingerprint'
  | 'pinnedPeerCertSha256'
  | 'verifyPeerCertByName'
  | 'echConfigList'
  | 'cipherSuites'
  | 'overrideSniFromAddress'
  | 'keepSniBlank'
  | 'vlessRoute'
  | 'allowInsecure'
>;

// hostToExternalProxyEntry projects a host onto the ExternalProxyEntry shape the
// share-link preview generators already understand — the frontend mirror of the
// backend's hostToExternalProxyMap. security "reality"/"same" keep the inbound's
// base TLS (forceTls "same"); the preview falls back to port 443 when the host
// inherits the inbound port (port 0).
export function hostToExternalProxyEntry(host: HostLinkInput): ExternalProxyEntry {
  const forceTls = host.security === 'tls' || host.security === 'none' ? host.security : 'same';

  let sni: string | undefined;
  if (host.keepSniBlank) {
    sni = undefined;
  } else if (host.overrideSniFromAddress) {
    sni = host.address || undefined;
  } else {
    sni = host.sni || undefined;
  }

  return {
    forceTls,
    dest: host.address || '',
    port: host.port && host.port > 0 ? host.port : 443,
    remark: host.remark || '',
    sni,
    fingerprint: host.fingerprint,
    alpn: host.alpn && host.alpn.length > 0 ? host.alpn : undefined,
    pinnedPeerCertSha256:
      host.pinnedPeerCertSha256 && host.pinnedPeerCertSha256.length > 0
        ? host.pinnedPeerCertSha256
        : undefined,
    verifyPeerCertByName: host.verifyPeerCertByName || undefined,
    echConfigList: host.echConfigList || undefined,
    cipherSuites: host.cipherSuites || undefined,
    vlessRoute: host.vlessRoute || undefined,
    allowInsecure: host.allowInsecure || undefined,
  };
}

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

function randomSni(snis: string[]): string {
  return snis[Math.floor(Math.random() * snis.length)] ?? '';
}

// The SNI one endpoint advertises before the address and blank overrides: the group's shared
// pick, a fresh random entry of a multi-SNI pool, or the single SNI.
function poolSni(record: HostRecord, shared: string | undefined): string | undefined {
  if (shared) return shared;
  const snis = (record.snis ?? []).filter((s) => s.trim() !== '');
  return snis.length > 1 ? randomSni(snis) : record.sni || undefined;
}

export interface HostEndpoint {
  dest: string;
  port: number;
  remark: string;
  sni?: string;
  alpn?: string[];
  allowInsecure?: boolean;
}

// hostEndpointsFor mirrors the backend hostEndpoints + hostToExternalProxyMap:
// enabled Hosts of that sub type only; a blank address or port inherits the inbound's.
export function hostEndpointsFor(
  records: HostRecord[],
  inboundId: number,
  inboundPort: number,
  defaultDest: string,
  subType: 'raw' | 'clash' = 'raw',
): HostEndpoint[] {
  const endpoints: HostEndpoint[] = [];
  for (const record of records) {
    if (
      record.isDisabled ||
      !record.inboundIds.includes(inboundId) ||
      record.excludeFromSubTypes?.includes(subType)
    ) {
      continue;
    }
    const snis = (record.snis ?? []).filter((s) => s.trim() !== '');
    const shared = record.sniSharedRandom && snis.length > 1 ? randomSni(snis) : undefined;

    for (const value of record.hosts) {
      const [address, port] = splitAdvertisedHost(value, inboundPort);
      const dest = address || defaultDest;
      if (isCIDR(dest)) {
        const count = Math.min(Math.max(record.randomCount ?? 1, 1), MAX_RANDOM_CIDR_COUNT);
        const ips = randomIPsFromCIDR(dest, count);
        if (ips.length > 0) {
          for (let i = 0; i < ips.length; i++) {
            const ip = ips[i]!;
            let remark = record.remark ?? '';
            if (ips.length > 1) {
              remark = record.remark ? `${record.remark} - ${i + 1}` : `${i + 1}`;
            }
            const endpoint: HostEndpoint = { dest: ip, port, remark };
            const sni = record.overrideSniFromAddress ? ip : poolSni(record, shared);
            if (!record.keepSniBlank && sni) endpoint.sni = sni;
            if (record.alpn && record.alpn.length > 0) endpoint.alpn = record.alpn;
            if (record.allowInsecure) endpoint.allowInsecure = true;
            endpoints.push(endpoint);
          }
          continue;
        }
      }
      const endpoint: HostEndpoint = { dest, port, remark: record.remark || '' };
      const sni = record.overrideSniFromAddress ? dest : poolSni(record, shared);
      if (!record.keepSniBlank && sni) endpoint.sni = sni;
      if (record.alpn && record.alpn.length > 0) endpoint.alpn = record.alpn;
      if (record.allowInsecure) endpoint.allowInsecure = true;
      endpoints.push(endpoint);
    }
  }
  return endpoints;
}

// allHostsExcluded mirrors the backend's closed case: the inbound has enabled Hosts and every one
// is excluded from subType, so it renders nothing there instead of its own address.
export function allHostsExcluded(
  records: HostRecord[],
  inboundId: number,
  subType: 'raw' | 'clash' = 'raw',
): boolean {
  const enabled = records.filter((r) => !r.isDisabled && r.inboundIds.includes(inboundId));
  return enabled.length > 0 && enabled.every((r) => r.excludeFromSubTypes?.includes(subType));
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

export interface WithHostEndpointsResult {
  inbound: Inbound;
  /** True when externalProxy holds the managed Host endpoints built here (their
   * remarks are per-client templates); false means legacy labels stay literal. */
  managedHostEndpoints: boolean;
}

// Render-only provenance for the tunnel fanout: the flag travels with the
// in-memory inbound and is never persisted into stored stream settings.
export function withHostEndpoints(
  inbound: Inbound,
  inboundId: number,
  records: HostRecord[],
  hostOverride: string,
  fallbackHostname: string,
): WithHostEndpointsResult {
  if (!HOST_LINK_PROTOCOLS.has(inbound.protocol)) return { inbound, managedHostEndpoints: false };
  const defaultDest = resolveAddr(inbound, hostOverride, fallbackHostname);
  const endpoints = hostEndpointsFor(records, inboundId, inbound.port, defaultDest);
  if (endpoints.length === 0) return { inbound, managedHostEndpoints: false };
  const externalProxy: ExternalProxyEntry[] = endpoints.map(({ dest, port, remark }) => ({
    forceTls: 'same',
    dest,
    port,
    remark,
  }));
  return {
    inbound: {
      ...inbound,
      streamSettings: { ...inbound.streamSettings, externalProxy },
    } as Inbound,
    managedHostEndpoints: true,
  };
}
