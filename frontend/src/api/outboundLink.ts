import { z } from 'zod';

import { HttpUtil } from '@/utils';

const ParsedOutboundSchema = z.record(z.string(), z.unknown());

export type OutboundLinkParse =
  | { ok: true; outbound: Record<string, unknown> }
  | { ok: false; error: string };

// Silent and abortable: the caller shows a refusal only while its form still wants the answer.
export async function parseOutboundLink(
  link: string,
  signal?: AbortSignal,
): Promise<OutboundLinkParse> {
  const msg = await HttpUtil.post(
    '/panel/api/xray/parseOutboundLink',
    { link },
    { signal, silent: true },
  );
  if (!msg.success) return { ok: false, error: msg.msg };
  const parsed = ParsedOutboundSchema.safeParse(msg.obj);
  return parsed.success
    ? { ok: true, outbound: parsed.data }
    : { ok: false, error: 'xray/parseOutboundLink response failed validation' };
}
