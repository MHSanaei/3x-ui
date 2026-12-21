import { useQuery } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';
import { AdminListSchema, type AdminView } from '@/schemas/api/admin';
import { keys } from '@/api/queryKeys';

async function fetchAdmins(): Promise<AdminView[]> {
  const msg = await HttpUtil.get('/panel/api/admins', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch admins');
  const validated = parseMsg(msg, AdminListSchema, 'admins');
  return Array.isArray(validated.obj) ? validated.obj : [];
}

export function useAdminsQuery(enabled = true) {
  const query = useQuery({
    queryKey: keys.admins.list(),
    queryFn: fetchAdmins,
    enabled,
  });
  return {
    admins: query.data ?? [],
    loading: query.isFetching,
    fetched: query.data !== undefined || query.isError,
    fetchError: query.error ? (query.error as Error).message : '',
    refetch: query.refetch,
  };
}
