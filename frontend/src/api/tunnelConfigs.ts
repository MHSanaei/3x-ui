import { z } from 'zod';

import { clientManagementPath } from '@/api/client-management';
import { ClientTunnelConfigSchema, type ClientTunnelConfig } from '@/generated/zod';
import { HttpUtil } from '@/utils';

const ClientTunnelConfigsSchema = z.array(ClientTunnelConfigSchema);

// Silent: the window shows a failure in place, next to its Refresh.
export async function fetchClientTunnelConfigs(email: string): Promise<ClientTunnelConfig[]> {
  const path = clientManagementPath('tunnelConfigs', email);
  const msg = await HttpUtil.get(path, undefined, { silent: true });
  if (!msg.success) throw new Error(msg.msg);
  const configs = ClientTunnelConfigsSchema.safeParse(msg.obj);
  if (!configs.success) {
    console.warn('[zod] clients/tunnelConfigs response failed validation', configs.error.issues);
    throw new Error('');
  }
  return configs.data;
}
