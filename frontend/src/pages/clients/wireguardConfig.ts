import { tunnelConfigEndpoints, tunnelEndpointLabel } from './tunnelEndpoints';
import type { HostEndpoint } from '@/lib/hosts/host-link';
import { formatInboundLabel } from '@/lib/inbounds/label';
import { joinConfLines, peerAllowedIPsLine } from '@/lib/xray/conf-lines';
import { formatUrlHost, preferPublicHost, resolveShareHost } from '@/lib/xray/inbound-link';
import { expandHostRemarkDisplay } from '@/lib/remark/remarkVariables';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';

export function isWireguardClient(client: ClientRecord | null | undefined): boolean {
  if (!client) return false;
  return !!(
    client.privateKey ||
    client.publicKey ||
    client.allowedIPs ||
    client.preSharedKey ||
    typeof client.keepAlive === 'number'
  );
}

export function findWireguardInbounds(
  client: ClientRecord | null | undefined,
  inboundsById: Record<number, InboundOption>,
): InboundOption[] {
  return (client?.inboundIds || [])
    .map((id) => inboundsById?.[id])
    .filter((ib): ib is InboundOption => ib?.protocol === 'wireguard');
}

export function buildWireguardClientConfig(
  client: ClientRecord,
  inbound: InboundOption | undefined,
  host = window.location.hostname,
  publicHost = '',
  addressOverride = '',
  hostEndpoint?: HostEndpoint,
): string {
  const endpointHost =
    hostEndpoint?.dest ||
    resolveShareHost(inbound ?? {}, inbound?.nodeAddress ?? '', preferPublicHost(host, publicHost));
  const address = addressOverride || client.allowedIPs || '10.0.0.2/32';
  const endpoint = `${formatUrlHost(endpointHost)}:${hostEndpoint?.port || inbound?.port || ''}`;
  const inboundName = inbound ? formatInboundLabel(inbound.tag, inbound.remark) : '';
  const hostRemark = hostEndpoint?.remark
    ? expandHostRemarkDisplay(
        hostEndpoint.remark,
        {
          email: client.email,
          subId: client.subId,
          uuid: client.uuid,
          comment: client.comment,
          tgId: client.tgId,
          reset: client.reset,
          resetDay: client.resetDay,
          createdAt: client.createdAt,
        },
        inbound?.remark ?? '',
      )
    : '';
  const remark = [inboundName, hostRemark, client.email, client.comment]
    .filter(Boolean)
    .join(' - ');
  const lines = [
    '[Interface]',
    `PrivateKey = ${client.privateKey || client.password || ''}`,
    `Address = ${address}`,
    `DNS = ${inbound?.wgDns || '1.1.1.1, 1.0.0.1'}`,
  ];
  if (inbound?.wgMtu && inbound.wgMtu > 0) lines.push(`MTU = ${inbound.wgMtu}`);
  lines.push('');
  if (remark) lines.push(`# ${remark}`);
  lines.push('[Peer]', `PublicKey = ${inbound?.wgPublicKey || ''}`);
  if (client.preSharedKey) lines.push(`PresharedKey = ${client.preSharedKey}`);
  lines.push(peerAllowedIPsLine(inbound?.wgClientAllowedIPs), `Endpoint = ${endpoint}`);
  if (typeof client.keepAlive === 'number' && client.keepAlive > 0)
    lines.push(`PersistentKeepalive = ${client.keepAlive}`);
  return joinConfLines(lines);
}

export function buildWireguardDeviceConfigs(
  client: ClientRecord,
  inbounds: InboundOption[],
  devices: import('@/schemas/client').WireguardDevices | undefined,
  addresses: Record<number, string> | undefined,
  hosts: import('@/schemas/api/host').HostRecord[],
  host: string,
  publicHost: string,
  includeDisabled = false,
) {
  return inbounds.flatMap((inbound) => {
    const entries = devices?.inbounds.find((entry) => entry.inboundId === inbound.id)?.devices;
    const identities = entries
      ? entries
          .filter((device) => includeDisabled || device.enable)
          .map((device) => ({
            id: device.id,
            name: device.name,
            enabled: device.enable,
            client: {
              ...client,
              privateKey: device.privateKey,
              publicKey: device.publicKey,
              preSharedKey: device.preSharedKey,
              allowedIPs: device.allowedIPs.join(', '),
            },
            address: device.allowedIPs.join(', '),
          }))
      : [
          {
            id: 'primary',
            name: '',
            enabled: client.enable !== false,
            client,
            address: addresses?.[inbound.id] ?? '',
          },
        ];
    return identities.flatMap((device) =>
      tunnelConfigEndpoints(inbound, hosts, host, publicHost).map((endpoint) => ({
        inbound,
        deviceId: device.id,
        deviceName: device.name,
        enabled: device.enabled,
        endpoint: [device.name, tunnelEndpointLabel(endpoint)].filter(Boolean).join(' - '),
        text: buildWireguardClientConfig(
          device.client,
          inbound,
          host,
          publicHost,
          device.address,
          endpoint,
        ),
      })),
    );
  });
}
