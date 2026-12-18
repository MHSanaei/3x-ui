import { allHostsExcluded, hostEndpointsFor } from '@/lib/hosts/host-link';
import {
  formatUrlHost,
  preferPublicHost,
  resolveShareHost,
  type ShareHostFields,
} from '@/lib/xray/inbound-link';
import type { HostRecord } from '@/schemas/api/host';
import type { MixedAccount } from '@/schemas/protocols/inbound/mixed';

type Endpoint = { dest: string; port: number };

export function mixedEndpoints(
  inbound: ShareHostFields & { id: number; port: number },
  hosts: HostRecord[],
  nodeAddress: string,
  browserHost: string,
  publicHost: string,
): Endpoint[] {
  if (allHostsExcluded(hosts, inbound.id)) return [];
  const dest = resolveShareHost(inbound, nodeAddress, preferPublicHost(browserHost, publicHost));
  const endpoints = hostEndpointsFor(hosts, inbound.id, inbound.port, dest);
  return endpoints.length ? endpoints : [{ dest, port: inbound.port }];
}

export function endpointLabel({ dest, port }: Endpoint): string {
  return `${formatUrlHost(dest)}:${port}`;
}

export function mixedLinks(endpoint: Endpoint, account?: MixedAccount) {
  const host = endpoint.dest.replace(/^\[|\]$/g, '');
  const user = encodeURIComponent(account?.user ?? '');
  const pass = encodeURIComponent(account?.pass ?? '');
  const authority = (account ? `${user}:${pass}@` : '') + endpointLabel(endpoint);
  const telegram = `https://t.me/socks?server=${encodeURIComponent(host)}&port=${endpoint.port}`;
  return {
    socks5: `socks5://${authority}`,
    socks5h: `socks5h://${authority}`,
    http: `http://${authority}`,
    telegram: account ? `${telegram}&user=${user}&pass=${pass}` : telegram,
    plain:
      account && ![host, account.user, account.pass].some((value) => value.includes(':'))
        ? `${host}:${endpoint.port}:${account.user}:${account.pass}`
        : undefined,
  };
}
