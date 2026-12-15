import { z } from 'zod';

import { HttpUtil, type HttpOptions } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';

// Go sends a nil slice as null when nothing renders.
const ShareLinksSchema = z.array(z.string()).nullable();

async function fetchShareLinks(path: string, inboundId: number, options: HttpOptions) {
  const msg = await HttpUtil.get(path, { inboundId }, options);
  const result = parseMsg(msg, ShareLinksSchema, path, { strict: true });
  if (!result.success) throw new Error(result.msg);
  return result.obj ?? [];
}

export function fetchClientInboundLinks(email: string, inboundId: number, signal?: AbortSignal) {
  return fetchShareLinks(`/panel/api/clients/links/${encodeURIComponent(email)}`, inboundId, {
    signal,
  });
}

export function fetchInboundLinks(inboundId: number) {
  return fetchShareLinks('/panel/api/inbounds/allLinks', inboundId, {});
}
