import { useQuery } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { keys } from '@/api/queryKeys';

async function fetchLatestPanelVersion(channel: 'stable' | 'dev') {
  const msg = await HttpUtil.get<{ channel?: string; latestVersion?: string }>(
    `/panel/api/server/getPanelUpdateInfo?channel=${channel}`,
    undefined,
    { silent: true },
  );
  if (!msg.success || msg.obj?.channel !== channel) {
    throw new Error(msg.msg || `Failed to look up the latest ${channel} panel`);
  }
  return msg.obj.latestVersion || '';
}

export function useLatestPanelVersion(channel: 'stable' | 'dev', enabled: boolean) {
  const { data = '' } = useQuery({
    queryKey: keys.server.panelUpdateInfo(channel),
    enabled,
    queryFn: () => fetchLatestPanelVersion(channel),
    staleTime: 5 * 60 * 1000,
  });
  return data;
}
