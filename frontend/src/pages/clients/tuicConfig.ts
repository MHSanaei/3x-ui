import type { TunnelEndpoint, TunnelEndpoints, TunnelPeers } from '@/schemas/client';
import { formatInboundLabel } from '@/lib/inbounds/label';
import { preferPublicHost, resolveShareHost } from '@/lib/xray/inbound-link';
import { normalizeTuicCongestionController } from '@/lib/tuic';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import { clientOnTunnel, tunnelConfigEndpoints, tunnelEndpointLabel } from './tunnelEndpoints';

export function isTuicClient(client: ClientRecord | null | undefined): boolean {
  if (!client) return false;
  return !!(client.uuid && client.password);
}

export function buildTuicConfigs(
  client: ClientRecord | null | undefined,
  inboundsById: Record<number, InboundOption>,
  endpoints: TunnelEndpoints | undefined,
  publicHost = '',
  peers?: TunnelPeers,
): { inbound: InboundOption; endpoint: string; text: string }[] {
  if (!client || !isTuicClient(client)) return [];
  return (client.inboundIds ?? [])
    .map((id) => inboundsById[id])
    .filter((ib): ib is InboundOption => ib?.protocol === 'tuic')
    .flatMap((inbound) =>
      tunnelConfigEndpoints(inbound, endpoints).map((ep) => ({
        inbound,
        endpoint: tunnelEndpointLabel(ep),
        text: buildTuicClientConfig(
          clientOnTunnel(client, inbound, peers),
          inbound,
          window.location.hostname,
          publicHost,
          ep,
        ),
      })),
    );
}

export function buildTuicClientConfig(
  client: ClientRecord,
  inbound: InboundOption | undefined,
  host = window.location.hostname,
  publicHost = '',
  hostEndpoint?: TunnelEndpoint,
): string {
  // mihomo takes an IPv6 server without the brackets a link needs.
  const endpointHost = (
    hostEndpoint?.dest ||
    resolveShareHost(inbound ?? {}, inbound?.nodeAddress ?? '', preferPublicHost(host, publicHost))
  ).replace(/^\[|\]$/g, '');
  const inboundName = inbound ? formatInboundLabel(inbound.tag, inbound.remark) : '';
  const remark =
    [inboundName, hostEndpoint?.remark, client.email].filter(Boolean).join(' - ') || 'tuic-client';

  // A Host's SNI/ALPN/insecure override the inbound's, as the backend buildTuicProxy does.
  const tuicServer = inbound?.tuicServer;
  const alpn = hostEndpoint?.alpn?.length
    ? hostEndpoint.alpn
    : Array.isArray(tuicServer?.alpn) && tuicServer.alpn.length > 0
      ? tuicServer.alpn
      : ['h3', 'spdy/3.1'];
  const sni = hostEndpoint?.sni || tuicServer?.sni || endpointHost;
  const cc = normalizeTuicCongestionController(tuicServer?.congestion_control);
  const udpRelay = tuicServer?.udp_relay_mode || 'native';
  const reduceRtt = tuicServer?.zero_rtt_handshake ?? true;

  // A JSON string is a YAML string too, whatever the value holds.
  const yamlQuote = (v: string) => JSON.stringify(v);

  const lines = [
    `# TUIC v5 Client Configuration (Clash / Mihomo / Clash Verge)`,
    `# ${remark.replace(/\s+/g, ' ')}`,
    `proxies:`,
    `  - name: ${yamlQuote(remark)}`,
    `    type: tuic`,
    `    server: ${yamlQuote(endpointHost)}`,
    `    port: ${hostEndpoint?.port || inbound?.port || 8443}`,
    `    uuid: ${yamlQuote(client.uuid || '')}`,
    `    password: ${yamlQuote(client.password || '')}`,
    `    alpn:`,
    ...alpn.map((a: string) => `      - ${yamlQuote(a)}`),
    ...(hostEndpoint?.keepSniBlank ? [] : [`    sni: ${yamlQuote(sni)}`]),
    `    congestion-controller: ${cc}`,
    `    udp-relay-mode: ${udpRelay}`,
    `    reduce-rtt: ${reduceRtt}`,
  ];
  if (hostEndpoint?.allowInsecure) lines.push('    skip-cert-verify: true');

  return lines.join('\n');
}
