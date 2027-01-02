import { useCallback, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Divider,
  Input,
  Modal,
  Popconfirm,
  Space,
  Switch,
  Tabs,
  Tag,
  Typography,
  message,
} from 'antd';
import {
  AppstoreOutlined,
  BgColorsOutlined,
  BranchesOutlined,
  CloudSyncOutlined,
  CodeOutlined,
  SafetyCertificateOutlined,
} from '@ant-design/icons';
import type { AllSetting } from '@/models/setting';
import { SettingListItem } from '@/components/ui';
import { catTabLabel } from '../catTabLabel';
import {
  RIFT_LIMITS,
  parseRiftConfigJson,
  utf8ByteLength,
  validateRiftConfigShape,
} from './riftTypes';
import RiftGeneralSubTab from './RiftGeneralSubTab';
import RiftStandardDnsSubTab from './RiftStandardDnsSubTab';
import RiftGroupsSubTab from './RiftGroupsSubTab';
import RiftAppearanceSubTab from './RiftAppearanceSubTab';
import RiftSecuritySubTab from './RiftSecuritySubTab';

interface RiftSettingsContentProps {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
  isMobile: boolean;
}

export default function RiftSettingsContent({
  allSetting,
  updateSetting,
  isMobile,
}: RiftSettingsContentProps) {
  const { t } = useTranslation();
  const [messageApi, contextHolder] = message.useMessage();
  const [rawOpen, setRawOpen] = useState(false);
  const [rawDraft, setRawDraft] = useState('');
  const [rawError, setRawError] = useState<string | null>(null);

  const translate = useCallback(
    (key: string, opts?: Record<string, unknown>) => (opts ? t(key, opts) : t(key)),
    [t],
  );

  const { config, error: parseError } = useMemo(
    () => parseRiftConfigJson(allSetting.subRiftConfigJson, translate),
    [allSetting.subRiftConfigJson, translate],
  );

  const openRawModal = useCallback(() => {
    setRawDraft(allSetting.subRiftConfigJson || JSON.stringify(config, null, 2));
    setRawError(null);
    setRawOpen(true);
  }, [allSetting.subRiftConfigJson, config]);

  const applyRawModal = () => {
    const trimmed = rawDraft.trim();
    if (!trimmed) {
      updateSetting({ subRiftConfigJson: '' });
      setRawOpen(false);
      return;
    }
    try {
      const parsed = JSON.parse(trimmed);
      const shapeErr = validateRiftConfigShape(parsed, translate);
      if (shapeErr) {
        setRawError(shapeErr);
        return;
      }
      const formatted = JSON.stringify(parsed, null, 2);
      const formattedBytes = utf8ByteLength(formatted);
      if (formattedBytes > RIFT_LIMITS.maxRemoteBytes) {
        setRawError(
          t('pages.settings.subRiftPayloadTooLarge', {
            max: RIFT_LIMITS.maxRemoteBytes,
            actual: formattedBytes,
          }),
        );
        return;
      }
      updateSetting({ subRiftConfigJson: formatted });
      setRawOpen(false);
      messageApi.success(t('pages.settings.subRiftRawJsonApplied'));
    } catch {
      setRawError(t('pages.settings.subRiftInvalidJson'));
    }
  };

  return (
    <>
      {contextHolder}
      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftAutoDetect')}
        description={t('pages.settings.subRiftAutoDetectDesc')}
      >
        <Switch
          checked={allSetting.subRiftAutoDetect}
          onChange={(v) => updateSetting({ subRiftAutoDetect: v })}
        />
      </SettingListItem>

      {parseError && (
        <Alert
          type="error"
          showIcon
          style={{ marginBottom: 12 }}
          message={t('pages.settings.subRiftConfigCorruptTitle')}
          description={
            <Space direction="vertical" size={6} style={{ width: '100%' }}>
              <Typography.Text>{parseError}</Typography.Text>
              <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                {t('pages.settings.subRiftConfigCorruptHint')}
              </Typography.Text>
              <Space wrap>
                <Button size="small" icon={<CodeOutlined aria-hidden />} onClick={openRawModal}>
                  {t('pages.settings.subRiftRawJson')}
                </Button>
                <Popconfirm
                  title={t('pages.settings.subRiftResetConfig')}
                  description={t('pages.settings.subRiftResetConfigConfirm')}
                  okButtonProps={{ danger: true }}
                  onConfirm={() => updateSetting({ subRiftConfigJson: '' })}
                >
                  <Button size="small" danger>
                    {t('pages.settings.subRiftResetConfig')}
                  </Button>
                </Popconfirm>
              </Space>
            </Space>
          }
        />
      )}

      <Tabs
        type="card"
        size="small"
        items={[
          {
            key: 'general',
            label: catTabLabel(
              <CloudSyncOutlined aria-hidden />,
              t('pages.settings.subRiftTabGeneral'),
              isMobile,
            ),
            children: <RiftGeneralSubTab allSetting={allSetting} updateSetting={updateSetting} />,
          },
          {
            key: 'standard',
            label: catTabLabel(
              <BranchesOutlined aria-hidden />,
              t('pages.settings.subRiftTabStandardDns'),
              isMobile,
            ),
            children: (
              <RiftStandardDnsSubTab
                allSetting={allSetting}
                updateSetting={updateSetting}
                isMobile={isMobile}
                onOpenRawJson={openRawModal}
              />
            ),
          },
          {
            key: 'groups',
            label: catTabLabel(
              <AppstoreOutlined aria-hidden />,
              t('pages.settings.subRiftTabGroups'),
              isMobile,
            ),
            children: (
              <RiftGroupsSubTab
                allSetting={allSetting}
                updateSetting={updateSetting}
                isMobile={isMobile}
              />
            ),
          },
          {
            key: 'appearance',
            label: catTabLabel(
              <BgColorsOutlined aria-hidden />,
              t('pages.settings.subRiftTabAppearance'),
              isMobile,
            ),
            children: (
              <RiftAppearanceSubTab allSetting={allSetting} updateSetting={updateSetting} />
            ),
          },
          {
            key: 'security',
            label: catTabLabel(
              <SafetyCertificateOutlined aria-hidden />,
              t('pages.settings.subRiftTabSecurity'),
              isMobile,
            ),
            children: <RiftSecuritySubTab allSetting={allSetting} updateSetting={updateSetting} />,
          },
        ]}
      />

      <Modal
        open={rawOpen}
        title={t('pages.settings.subRiftRawJson')}
        onCancel={() => setRawOpen(false)}
        onOk={applyRawModal}
        width={isMobile ? '96vw' : 760}
      >
        <Space direction="vertical" style={{ width: '100%' }} size="small">
          <Space wrap>
            <Tag
              color={utf8ByteLength(rawDraft) > RIFT_LIMITS.inlineAutoBytes ? 'orange' : 'green'}
            >
              {utf8ByteLength(rawDraft)} B / {RIFT_LIMITS.maxRemoteBytes} B
            </Tag>
            <Typography.Text type="secondary">
              {utf8ByteLength(rawDraft) > RIFT_LIMITS.inlineAutoBytes
                ? t('pages.settings.subRiftAutoUrlHint')
                : t('pages.settings.subRiftAutoInlineHint')}
            </Typography.Text>
          </Space>
          {rawError && <Alert type="error" showIcon message={rawError} />}
          <Divider style={{ margin: '6px 0' }} />
          <Input.TextArea
            aria-label={t('pages.settings.subRiftRawJson')}
            value={rawDraft}
            rows={16}
            style={{ fontFamily: 'monospace', fontSize: 12 }}
            onChange={(e) => {
              setRawDraft(e.target.value);
              setRawError(null);
            }}
          />
        </Space>
      </Modal>
    </>
  );
}
