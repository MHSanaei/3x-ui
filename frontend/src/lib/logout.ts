import { endPanelSession } from '@/api/inboundInvalidation';
import { HttpUtil } from '@/utils';

export async function logoutPanel(): Promise<void> {
  endPanelSession();
  await HttpUtil.post('/logout');
  window.location.href = window.X_UI_BASE_PATH || '/';
}
