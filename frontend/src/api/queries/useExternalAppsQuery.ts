import { useQuery } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';
import {
  ExternalAppLogSchema,
  ExternalAppsResponseSchema,
  type ExternalApp,
  type ExternalAppStatus,
} from '@/schemas/api/externalApp';
import { keys } from '@/api/queryKeys';

export interface ExternalAppsData {
  apps: ExternalApp[];
  statuses: ExternalAppStatus[];
}

async function fetchExternalApps(): Promise<ExternalAppsData> {
  const msg = await HttpUtil.get('/panel/api/externalApps', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch external apps');
  const validated = parseMsg(msg, ExternalAppsResponseSchema, 'externalApps');
  return validated.obj ?? { apps: [], statuses: [] };
}

export function useExternalAppsQuery() {
  const query = useQuery({
    queryKey: keys.externalApps.list(),
    queryFn: fetchExternalApps,
    refetchInterval: 3000,
  });
  return {
    apps: query.data?.apps ?? [],
    statuses: query.data?.statuses ?? [],
    loading: query.isFetching,
    fetched: query.data !== undefined || query.isError,
    fetchError: query.error ? (query.error as Error).message : '',
    refetch: query.refetch,
  };
}

async function fetchLogs(id: number): Promise<string> {
  const msg = await HttpUtil.get(`/panel/api/externalApps/logs/${id}`, undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch logs');
  const validated = parseMsg(msg, ExternalAppLogSchema, 'externalApps/logs');
  return validated.obj?.log ?? '';
}

export function useExternalAppLogs(id: number | null) {
  const query = useQuery({
    queryKey: keys.externalApps.logs(id ?? 0),
    queryFn: () => fetchLogs(id as number),
    enabled: id !== null,
    refetchInterval: 3000,
  });
  return { log: query.data ?? '', loading: query.isFetching };
}
