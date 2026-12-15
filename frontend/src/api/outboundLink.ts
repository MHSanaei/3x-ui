import { z } from 'zod';

import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';

const ParsedOutboundSchema = z.record(z.string(), z.unknown());

// The server parses the link; a refused one surfaces its reason as an error toast.
export async function parseOutboundLink(link: string): Promise<Record<string, unknown> | null> {
  const msg = await HttpUtil.post('/panel/api/xray/parseOutboundLink', { link });
  const result = parseMsg(msg, ParsedOutboundSchema, 'xray/parseOutboundLink', { strict: true });
  return result.success ? (result.obj ?? null) : null;
}
