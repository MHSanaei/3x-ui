import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useQuery } from '@tanstack/react-query';
import { Alert, Button, Input, Modal, Spin, Typography } from 'antd';

import { keys } from '@/api/queryKeys';
import { ClipboardManager, HttpUtil } from '@/utils';
import { getMessage } from '@/utils/messageBus';

interface NodeMtlsModalProps {
  onClose: () => void;
}

async function fetchTrustCa(): Promise<string> {
  const msg = await HttpUtil.get<{ caCert?: string }>('/panel/api/nodes/mtls/trustCA', undefined, {
    silent: true,
  });
  if (!msg.success || typeof msg.obj?.caCert !== 'string') {
    throw new Error(msg.msg || 'Failed to load the trusted CA');
  }
  return msg.obj.caCert;
}

// Mounted only while open, so every opening starts from what the panel has stored.
export default function NodeMtlsModal({ onClose }: NodeMtlsModalProps) {
  const { t } = useTranslation();
  const [copyingCa, setCopyingCa] = useState(false);
  const { data, error } = useQuery({
    queryKey: keys.nodes.trustCa(),
    queryFn: fetchTrustCa,
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });

  async function copyNodeCa() {
    setCopyingCa(true);
    try {
      const msg = await HttpUtil.post<{ caCert: string }>('/panel/api/nodes/mtls/ca', undefined, {
        silent: true,
      });
      const ca = msg.obj?.caCert;
      if (!msg.success || !ca) {
        getMessage().error(msg.msg || t('pages.nodes.mtls.caFailed'));
      } else if (await ClipboardManager.copyText(ca)) {
        getMessage().success(t('pages.nodes.mtls.caCopied'));
      } else {
        getMessage().error(t('copyFail'));
      }
    } finally {
      setCopyingCa(false);
    }
  }

  return (
    <Modal open title={t('pages.nodes.mtls.title')} footer={null} onCancel={onClose}>
      <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
        {t('pages.nodes.mtls.intro')}
      </Typography.Paragraph>
      <Button onClick={copyNodeCa} loading={copyingCa} style={{ marginBottom: 4 }}>
        {t('pages.nodes.mtls.copyCa')}
      </Button>
      <Typography.Paragraph type="secondary">
        {t('pages.nodes.mtls.copyCaHint')}
      </Typography.Paragraph>
      {data !== undefined ? (
        <TrustCaEditor stored={data} onSaved={onClose} />
      ) : error ? (
        <Alert type="error" showIcon title={error.message} />
      ) : (
        <Spin />
      )}
    </Modal>
  );
}

function TrustCaEditor({ stored, onSaved }: { stored: string; onSaved: () => void }) {
  const { t } = useTranslation();
  const [trustCa, setTrustCa] = useState(stored);
  const [saving, setSaving] = useState(false);

  async function save() {
    setSaving(true);
    try {
      const msg = await HttpUtil.post(
        '/panel/api/nodes/mtls/trustCA',
        { caCert: trustCa },
        { silent: true },
      );
      if (!msg.success) {
        getMessage().error(msg.msg || t('somethingWentWrong'));
        return;
      }
      getMessage().success(t('pages.nodes.mtls.saved'));
      onSaved();
    } finally {
      setSaving(false);
    }
  }

  return (
    <>
      <Typography.Text strong>{t('pages.nodes.mtls.trustLabel')}</Typography.Text>
      <Input.TextArea
        aria-label={t('pages.nodes.mtls.trustLabel')}
        rows={5}
        value={trustCa}
        onChange={(e) => setTrustCa(e.target.value)}
        placeholder={t('pages.nodes.mtls.trustPlaceholder')}
        style={{ marginTop: 4, fontFamily: 'monospace' }}
      />
      <Typography.Paragraph type="secondary" style={{ marginTop: 4 }}>
        {t('pages.nodes.mtls.trustHint')}
      </Typography.Paragraph>
      <Button type="primary" onClick={save} loading={saving} block>
        {t('pages.nodes.mtls.save')}
      </Button>
    </>
  );
}
