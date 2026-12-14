import { queryOptions } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';
import { keys } from '@/api/queryKeys';
import { DefaultsPayloadSchema } from '@/schemas/defaults';

async function fetchDefaultSettings(): Promise<Record<string, unknown>> {
  const msg = await HttpUtil.post('/panel/api/setting/defaultSettings', undefined, {
    silent: true,
  });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch defaults');
  const validated = parseMsg(msg, DefaultsPayloadSchema, 'setting/defaultSettings');
  return validated.obj || {};
}

export const defaultSettingsQuery = queryOptions({
  queryKey: keys.settings.defaults(),
  queryFn: fetchDefaultSettings,
  staleTime: Infinity,
});

// The host subscription links fall back to: subDomain, else webDomain (setting_sub_render.go).
export function publicHostOf(defaults: Record<string, unknown>): string {
  return (defaults.subDomain as string) || (defaults.webDomain as string) || '';
}
