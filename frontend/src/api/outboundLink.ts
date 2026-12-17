import { z } from 'zod';

import { HttpUtil } from '@/utils';

const ParsedOutboundSchema = z.record(z.string(), z.unknown());

export type OutboundLinkParse =
  | { ok: true; outbound: Record<string, unknown> }
  | { ok: false; error: string };

// Silent and abortable: the caller shows a refusal only while its form still wants the answer.
// includeProxy also reads socks5://, socks5h:// and http:// URLs, which only the outbound form imports.
export async function parseOutboundLink(
  link: string,
  options: { signal?: AbortSignal; includeProxy?: boolean } = {},
): Promise<OutboundLinkParse> {
  const body: Record<string, string> = { link };
  if (options.includeProxy) body.includeProxy = 'true';
  const msg = await HttpUtil.post('/panel/api/xray/parseOutboundLink', body, {
    signal: options.signal,
    silent: true,
  });
  if (!msg.success) return { ok: false, error: msg.msg };
  const parsed = ParsedOutboundSchema.safeParse(msg.obj);
  return parsed.success
    ? { ok: true, outbound: parsed.data }
    : { ok: false, error: 'xray/parseOutboundLink response failed validation' };
}
