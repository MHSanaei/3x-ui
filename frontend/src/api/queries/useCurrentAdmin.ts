import { useCallback } from 'react';
import { useQuery } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';
import { AdminViewSchema, type AdminView } from '@/schemas/api/admin';
import { keys } from '@/api/queryKeys';

async function fetchCurrentAdmin(): Promise<AdminView> {
  const msg = await HttpUtil.get('/panel/api/admins/me', undefined, { silent: true });
  if (!msg?.success || !msg.obj) throw new Error(msg?.msg || 'Failed to load current admin');
  const validated = parseMsg(msg, AdminViewSchema, 'admins/me');
  if (!validated.obj) throw new Error('Invalid current admin payload');
  return validated.obj;
}

// Fails open while loading so a slow request never hides the whole menu.
export function useCurrentAdmin() {
  const query = useQuery({
    queryKey: keys.admins.me(),
    queryFn: fetchCurrentAdmin,
    staleTime: 5 * 60 * 1000,
    retry: false,
  });
  const admin = query.data;
  const can = useCallback(
    (key: string) =>
      admin === undefined || admin.role === 'full_access' || admin.permissions.includes(key),
    [admin],
  );
  const isFullAccess = admin === undefined || admin.role === 'full_access';
  return { admin, can, isFullAccess, loading: query.isLoading };
}
