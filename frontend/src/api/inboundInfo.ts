import { z } from 'zod';

import { withBasePath } from '@/api/http-init';
import { TunnelEndpointSchema } from '@/schemas/client';
import { InboundDetailSchema } from '@/schemas/inbound';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, type HttpOptions } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';

export const INBOUND_PEER_PAGE_SIZE = 50;
export const InboundInfoPageSchema = z.object({
  inbound: InboundDetailSchema,
  totalPeers: z.number().int().nonnegative(),
  peerOffset: z.number().int().nonnegative(),
  peerEndpoints: z.record(z.string(), z.array(TunnelEndpointSchema)).optional(),
});

export async function fetchInboundDetail(id: number, options: HttpOptions) {
  const msg = await HttpUtil.get('/panel/api/inbounds/get/' + id, undefined, options);
  if (!msg?.success || !msg.obj) throw new Error(msg?.msg);
  return new DBInbound(InboundDetailSchema.parse(msg.obj));
}

export async function fetchInboundInfo(id: number, page: number, signal: AbortSignal) {
  const response = await HttpUtil.get(
    `/panel/api/inbounds/${id}/info`,
    { page },
    { signal, silent: true },
  );
  const result = parseMsg(response, InboundInfoPageSchema, 'inbounds/info');
  if (!result.success || !result.obj) throw new Error(result.msg);
  return result.obj;
}

export function inboundPeerExportPath(id: number) {
  return withBasePath(`/panel/api/inbounds/${id}/peerExport`);
}
