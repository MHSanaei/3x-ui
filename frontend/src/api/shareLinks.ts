import { z } from 'zod';

import { HttpUtil } from '@/utils';

const INBOUND_LINKS_PATH = '/panel/api/inbounds/allLinks';

// Go sends a nil slice as null when nothing renders.
const ShareLinksSchema = z.array(z.string()).nullable();

// Silent: the caller reports a failure once, a rejected response shape included. Only a
// refusal carries the server's reason; an unreadable reply leaves the caller its own message.
export async function fetchInboundLinks(inboundId: number): Promise<string[]> {
  const msg = await HttpUtil.get(INBOUND_LINKS_PATH, { inboundId }, { silent: true });
  if (!msg.success) throw new Error(msg.msg);
  const links = ShareLinksSchema.safeParse(msg.obj);
  if (!links.success) {
    console.warn(`[zod] ${INBOUND_LINKS_PATH} response failed validation`, links.error.issues);
    throw new Error('');
  }
  return links.data ?? [];
}
