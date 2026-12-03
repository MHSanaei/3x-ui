import { z } from 'zod';

import { withBasePath } from '@/api/http-init';
import { InboundDetailSchema } from '@/schemas/inbound';
import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';

export const INBOUND_PEER_PAGE_SIZE = 50;
export const InboundInfoPageSchema = z.object({
  inbound: InboundDetailSchema,
  totalPeers: z.number().int().nonnegative(),
  peerOffset: z.number().int().nonnegative(),
});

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
