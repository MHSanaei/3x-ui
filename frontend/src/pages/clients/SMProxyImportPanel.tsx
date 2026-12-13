import { useEffect, useState } from 'react';
import { Alert, Button, Segmented, Spin } from 'antd';
import { useTranslation } from 'react-i18next';
import { HttpUtil } from '@/utils';
import { QrPanel } from '@/pages/inbounds/qr';
import { SMProxyLinkResultSchema } from '@/generated/zod';
import { validSMProxyLink } from '@/lib/smproxy/links';

export default function SMProxyImportPanel({
  open,
  clientId,
  source,
  enabled,
}: {
  open: boolean;
  clientId: number;
  source: string;
  enabled: boolean;
}) {
  const { t } = useTranslation();
  const [mode, setMode] = useState<'plain' | 'crypt2'>('plain');
  const [link, setLink] = useState('');
  const [error, setError] = useState(false);
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    if (!open || mode !== 'crypt2' || !enabled) return;
    let retired = false;
    void (async () => {
      try {
        const result = await HttpUtil.post(
          `/panel/api/clients/smproxyLink/${clientId}`,
          undefined,
          { silent: true },
        );
        if (retired) return;
        const parsed = SMProxyLinkResultSchema.safeParse(result?.obj);
        if (result?.success && parsed.success && validSMProxyLink(parsed.data.encryptedLink))
          setLink(parsed.data.encryptedLink);
        else setError(true);
      } catch {
        if (!retired) setError(true);
      }
    })();
    return () => {
      retired = true;
    };
  }, [open, clientId, source, enabled, mode, attempt]);
  const value = mode === 'plain' ? `smproxy://add?url=${encodeURIComponent(source)}` : link;
  return (
    <div>
      <Segmented
        block
        value={mode}
        options={[
          { value: 'plain', label: t('pages.clients.smproxyPlain') },
          { value: 'crypt2', label: 'crypt2', disabled: !enabled },
        ]}
        onChange={(v) => {
          setLink('');
          setError(false);
          setMode(v as 'plain' | 'crypt2');
        }}
      />
      <Spin aria-live="off" spinning={mode === 'crypt2' && !link && !error && enabled}>
        {error ? (
          <Alert type="error" title={t('pages.clients.smproxyError')} />
        ) : value ? (
          <QrPanel value={value} remark="SMProxy" />
        ) : null}
      </Spin>
      {value ? (
        <Button
          onClick={() => {
            window.location.href = value;
          }}
        >
          {t('pages.clients.smproxyOpen')}
        </Button>
      ) : null}
      {mode === 'crypt2' && error ? (
        <Button
          onClick={() => {
            setLink('');
            setError(false);
            setAttempt((v) => v + 1);
          }}
        >
          {t('regenerate')}
        </Button>
      ) : null}
      {!enabled ? (
        <Alert style={{ marginTop: 12 }} type="info" title={t('pages.clients.smproxyDisabled')} />
      ) : null}
    </div>
  );
}
