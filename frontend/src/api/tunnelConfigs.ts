import { z } from 'zod';

import { ClientTunnelConfigSchema, type ClientTunnelConfig } from '@/generated/zod';
import { HttpUtil } from '@/utils';

const TUNNEL_CONFIGS_PATH = '/panel/api/clients/tunnelConfigs/';

const ClientTunnelConfigsSchema = z.array(ClientTunnelConfigSchema);

// Not silent, like the modals' link requests: a refusal shows the server's message.
export async function fetchClientTunnelConfigs(email: string): Promise<ClientTunnelConfig[]> {
  const path = TUNNEL_CONFIGS_PATH + encodeURIComponent(email);
  const msg = await HttpUtil.get(path);
  if (!msg.success) throw new Error(msg.msg);
  const configs = ClientTunnelConfigsSchema.safeParse(msg.obj);
  if (!configs.success) {
    console.warn(`[zod] ${TUNNEL_CONFIGS_PATH} response failed validation`, configs.error.issues);
    throw new Error('');
  }
  return configs.data;
}
