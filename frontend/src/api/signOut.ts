import { HttpUtil } from '@/utils';

import { endPanelSession } from './inboundInvalidation';

// False when the panel could not end the session: it still runs, and leaving the page would
// hide the error and look like a logout that worked.
export async function signOut(): Promise<boolean> {
  const msg = await HttpUtil.post('/logout');
  if (!msg?.success) return false;
  endPanelSession();
  return true;
}
