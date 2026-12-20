import type { Network, Security } from './outbounds';
import type { SubClient } from './subscription';

export type ClientProtocol = SubClient['protocol'];

export interface ClientRow {
  protocol: ClientProtocol;
  remark: string;
  address: string;
  port: string;
  credential: string;
  method: string;
  network: Network;
  security: Security;
  sni: string;
  publicKey: string;
  shortId: string;
  fingerprint: string;
}

export function usesRealityFields(row: ClientRow): boolean {
  return row.security === 'reality' && row.protocol !== 'ss';
}

export function subscriptionClientsFromRows(rows: ClientRow[]): SubClient[] {
  return rows.flatMap((r) => {
    const reality = usesRealityFields(r);
    const publicKey = r.publicKey.trim();
    if (!r.address.trim() || (reality && !publicKey)) return [];
    const isUuid = r.protocol === 'vless' || r.protocol === 'vmess';
    return [
      {
        protocol: r.protocol,
        remark: r.remark,
        address: r.address,
        port: Number(r.port),
        id: isUuid ? r.credential : undefined,
        password: isUuid ? undefined : r.credential,
        method: r.protocol === 'ss' ? r.method : undefined,
        network: r.network,
        security: r.security,
        sni: r.sni.trim() || undefined,
        ...(reality && {
          publicKey,
          shortId: r.shortId.trim(),
          fingerprint: r.fingerprint.trim() || 'chrome',
        }),
      },
    ];
  });
}
