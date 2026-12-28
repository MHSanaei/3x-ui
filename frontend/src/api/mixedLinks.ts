import { MixedProxyLinksSchema, type MixedProxyLinks } from '@/generated/zod';
import { HttpUtil } from '@/utils';

const mixedLinksPath = (inboundId: number) => `/panel/api/inbounds/${inboundId}/mixedLinks`;

// Not silent, like the tunnel configs: a refusal shows the server's message.
export async function fetchMixedProxyLinks(inboundId: number): Promise<MixedProxyLinks> {
  const path = mixedLinksPath(inboundId);
  const msg = await HttpUtil.get(path);
  if (!msg.success) throw new Error(msg.msg);
  const links = MixedProxyLinksSchema.safeParse(msg.obj);
  if (!links.success) {
    console.warn(`[zod] ${path} response failed validation`, links.error.issues);
    throw new Error('');
  }
  return links.data;
}
