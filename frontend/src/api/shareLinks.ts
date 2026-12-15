import { z } from 'zod';

import { HttpUtil } from '@/utils';

// Go sends a nil slice as null when nothing renders.
const ShareLinksSchema = z.array(z.string()).nullable();

// Silent: each caller reports a failure once, a rejected response shape included. Only a
// refusal carries the server's reason; an unreadable reply leaves callers their own message.
async function fetchShareLinks(path: string, inboundId: number, signal?: AbortSignal) {
  const msg = await HttpUtil.get(path, { inboundId }, { signal, silent: true });
  if (!msg.success) throw new Error(msg.msg);
  const links = ShareLinksSchema.safeParse(msg.obj);
  if (!links.success) {
    console.warn(`[zod] ${path} response failed validation`, links.error.issues);
    throw new Error('');
  }
  return links.data ?? [];
}

export function fetchClientInboundLinks(email: string, inboundId: number, signal?: AbortSignal) {
  return fetchShareLinks(
    `/panel/api/clients/links/${encodeURIComponent(email)}`,
    inboundId,
    signal,
  );
}

export function fetchInboundLinks(inboundId: number) {
  return fetchShareLinks('/panel/api/inbounds/allLinks', inboundId);
}
