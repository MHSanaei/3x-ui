import { useTranslation } from 'react-i18next';
import type { MessageInstance } from 'antd/es/message/interface';
import type { HookAPI as ModalHookAPI } from 'antd/es/modal/useModal';

import { HttpUtil } from '@/utils';

export interface RemoteCertTarget {
  server: string;
  sni?: string;
}

interface UseRemoteCertPinArgs {
  messageApi: MessageInstance;
  modal: ModalHookAPI;
  setLoading: (loading: boolean) => void;
}

export function mergeCertPins(current: string[], hashes: string[]): string[] {
  return Array.from(new Set([...current, ...hashes]));
}

// Reads the live leaf-certificate hash a TLS endpoint serves, for pinnedPeerCertSha256.
export function useRemoteCertPin({ messageApi, modal, setLoading }: UseRemoteCertPinArgs) {
  const { t } = useTranslation();

  const fetchRemoteCertPins = async (
    target: RemoteCertTarget,
    apply: (hashes: string[]) => void,
    allowPrivate = false,
  ): Promise<void> => {
    setLoading(true);
    try {
      const msg = await HttpUtil.post(
        '/panel/api/server/getRemoteCertHash',
        { server: target.server, ...(target.sni ? { sni: target.sni } : {}), allowPrivate },
        { silent: true },
      );
      // The SSRF guard refuses a LAN/loopback endpoint until the operator confirms it.
      const blocked = (msg?.obj as { privateTarget?: boolean } | null | undefined)?.privateTarget;
      if (!msg?.success && blocked && !allowPrivate) {
        modal.confirm({
          title: t('pages.inbounds.form.scanPrivateConfirmTitle'),
          content: t('pages.inbounds.form.scanPrivateConfirmContent', { target: target.server }),
          okText: t('confirm'),
          cancelText: t('cancel'),
          onOk: () => fetchRemoteCertPins(target, apply, true),
        });
        return;
      }
      if (!msg?.success) {
        messageApi.warning(msg?.msg || t('pages.inbounds.form.pinFromRemoteFailed'));
        return;
      }
      const hashes = (msg.obj as string[] | undefined) ?? [];
      if (hashes.length > 0) apply(hashes);
    } finally {
      setLoading(false);
    }
  };

  return fetchRemoteCertPins;
}
