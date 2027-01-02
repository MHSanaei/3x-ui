import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Card,
  Descriptions,
  Input,
  InputNumber,
  Modal,
  Select,
  Space,
  Switch,
  Tag,
  Typography,
} from 'antd';
import { EyeOutlined } from '@ant-design/icons';
import type { RiftPreviewResult } from '@/generated/types';
import { RiftPreviewResultSchema } from '@/generated/zod';
import type { AllSetting } from '@/models/setting';
import { SettingListItem } from '@/components/ui';
import { HttpUtil } from '@/utils';
import { onNumber } from '@/utils/onNumber';
import {
  RIFT_LIMITS,
  isValidExternalLinkUrl,
  isValidPublicHttpsUrl,
  isValidUpdateInterval,
  isValidUserAgentRegex,
} from './riftTypes';

interface RiftGeneralSubTabProps {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
}

export default function RiftGeneralSubTab({ allSetting, updateSetting }: RiftGeneralSubTabProps) {
  const { t } = useTranslation();
  const [previewOpen, setPreviewOpen] = useState(false);
  const [previewLoading, setPreviewLoading] = useState(false);
  const [preview, setPreview] = useState<RiftPreviewResult | null>(null);

  const handlePreview = async () => {
    setPreviewOpen(true);
    setPreviewLoading(true);
    try {
      const res = await HttpUtil.post('/panel/api/setting/rift/preview', allSetting, {
        silent: true,
      });
      const parsed = res?.success ? RiftPreviewResultSchema.safeParse(res.obj) : null;
      if (parsed?.success) {
        setPreview(parsed.data);
      } else {
        setPreview({
          valid: false,
          error: res?.msg || t('pages.settings.subRiftPreviewFailed'),
          headers: {},
          configBytes: 0,
          configBase64Len: 0,
          deliveryResolved: 'error',
        });
      }
    } catch {
      setPreview({
        valid: false,
        error: t('pages.settings.subRiftPreviewReqFailed'),
        headers: {},
        configBytes: 0,
        configBase64Len: 0,
        deliveryResolved: 'error',
      });
    } finally {
      setPreviewLoading(false);
    }
  };

  const uaRegexInvalid = !isValidUserAgentRegex(allSetting.subRiftUserAgentRegex || '');
  const externalUrlInvalid =
    allSetting.subRiftConfigDelivery === 'external' &&
    !isValidPublicHttpsUrl(allSetting.subRiftConfigExternalUrl || '');
  const updateIntervalInvalid = !isValidUpdateInterval(allSetting.subRiftUpdateInterval || '');
  const announceUrlInvalid = !isValidExternalLinkUrl(allSetting.subRiftAnnounceUrl || '');
  const supportUrlInvalid = !isValidExternalLinkUrl(allSetting.subRiftSupportUrl || '');
  const webPageUrlInvalid = !isValidExternalLinkUrl(allSetting.subRiftWebPageUrl || '');

  return (
    <>
      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftUserAgentRegex')}
        description={t('pages.settings.subRiftUserAgentRegexDesc')}
      >
        <Space direction="vertical" style={{ width: '100%' }} size={4}>
          <Input
            aria-label={t('pages.settings.subRiftUserAgentRegex')}
            value={allSetting.subRiftUserAgentRegex}
            maxLength={2048}
            placeholder="(?i)^rift(/|\s|$)"
            status={uaRegexInvalid ? 'error' : undefined}
            onChange={(e) => updateSetting({ subRiftUserAgentRegex: e.target.value })}
          />
          {uaRegexInvalid && (
            <Typography.Text type="danger" style={{ fontSize: 12 }}>
              {t('pages.settings.subRiftUserAgentRegexInvalid')}
            </Typography.Text>
          )}
        </Space>
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftResponseFormat')}
        description={t('pages.settings.subRiftResponseFormatDesc')}
      >
        <Select
          value={allSetting.subRiftResponseFormat || 'auto'}
          style={{ width: '100%' }}
          onChange={(v) => updateSetting({ subRiftResponseFormat: v })}
          options={[
            { value: 'auto', label: t('pages.settings.subRiftFormatAuto') },
            { value: 'base64', label: 'Base64 / URI' },
            { value: 'clash_yaml', label: 'Clash YAML' },
            { value: 'xray_json', label: 'Xray JSON' },
          ]}
        />
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftConfigDelivery')}
        description={t('pages.settings.subRiftConfigDeliveryDesc')}
      >
        <Select
          value={allSetting.subRiftConfigDelivery || 'auto'}
          style={{ width: '100%' }}
          onChange={(v) => updateSetting({ subRiftConfigDelivery: v })}
          options={[
            { value: 'auto', label: t('pages.settings.subRiftDeliveryAuto') },
            { value: 'inline', label: t('pages.settings.subRiftDeliveryInline') },
            { value: 'url', label: t('pages.settings.subRiftDeliveryUrl') },
            { value: 'external', label: t('pages.settings.subRiftDeliveryExternal') },
          ]}
        />
      </SettingListItem>

      {allSetting.subRiftConfigDelivery === 'external' && (
        <SettingListItem
          paddings="small"
          title={t('pages.settings.subRiftConfigExternalUrl')}
          description={t('pages.settings.subRiftConfigExternalUrlDesc')}
        >
          <Input
            value={allSetting.subRiftConfigExternalUrl}
            maxLength={512}
            status={externalUrlInvalid ? 'error' : undefined}
            placeholder="https://cdn.example.com/rift-config.json"
            onChange={(e) => updateSetting({ subRiftConfigExternalUrl: e.target.value })}
          />
        </SettingListItem>
      )}

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftHideConfig')}
        description={t('pages.settings.subRiftHideConfigDesc')}
      >
        <Switch
          checked={allSetting.subRiftHideConfig}
          onChange={(v) => updateSetting({ subRiftHideConfig: v })}
        />
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftDefaultMode')}
        description={t('pages.settings.subRiftDefaultModeDesc')}
      >
        <Select
          value={allSetting.subRiftDefaultMode || ''}
          style={{ width: '100%' }}
          onChange={(v) => updateSetting({ subRiftDefaultMode: v })}
          options={[
            { value: '', label: t('pages.settings.subIncyNotSet') },
            { value: 'rule', label: t('pages.settings.subRiftModeRule') },
            { value: 'global', label: t('pages.settings.subRiftModeGlobal') },
            { value: 'direct', label: t('pages.settings.subRiftModeDirect') },
          ]}
        />
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftRoutingEnable')}
        description={t('pages.settings.subRiftRoutingEnableDesc')}
      >
        <Select
          value={allSetting.subRiftRoutingEnable || ''}
          style={{ width: '100%' }}
          onChange={(v) => updateSetting({ subRiftRoutingEnable: v })}
          options={[
            { value: '', label: t('pages.settings.subIncyNotSet') },
            { value: 'true', label: t('pages.settings.subIncyOn') },
            { value: 'false', label: t('pages.settings.subIncyOff') },
          ]}
        />
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftPingConcurrency')}
        description={t('pages.settings.subRiftPingConcurrencyDesc')}
      >
        <Space style={{ width: '100%' }} wrap>
          <InputNumber
            aria-label={t('pages.settings.subRiftPingConcurrency')}
            value={allSetting.subRiftPingConcurrency}
            min={0}
            max={10}
            style={{ width: 110 }}
            onChange={onNumber((v) => updateSetting({ subRiftPingConcurrency: v }))}
          />
          <Select
            aria-label={t('pages.settings.subRiftPingScopeLabel')}
            value={allSetting.subRiftPingConcurrencyScope || 'always'}
            style={{ minWidth: 210 }}
            popupMatchSelectWidth={false}
            disabled={!allSetting.subRiftPingConcurrency}
            onChange={(v) => updateSetting({ subRiftPingConcurrencyScope: v })}
            options={[
              { value: 'always', label: t('pages.settings.subRiftPingScopeAlways') },
              { value: 'mobile_only', label: t('pages.settings.subRiftPingScopeMobile') },
            ]}
          />
        </Space>
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftUpdateInterval')}
        description={t('pages.settings.subRiftUpdateIntervalDesc')}
      >
        <Input
          value={allSetting.subRiftUpdateInterval}
          status={updateIntervalInvalid ? 'error' : undefined}
          placeholder="1..168"
          onChange={(e) => updateSetting({ subRiftUpdateInterval: e.target.value })}
        />
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftAnnounce')}
        description={t('pages.settings.subRiftAnnounceDesc')}
      >
        <Input.TextArea
          value={allSetting.subRiftAnnounce}
          autoSize={{ minRows: 2, maxRows: 4 }}
          maxLength={1000}
          onChange={(e) => updateSetting({ subRiftAnnounce: e.target.value })}
        />
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftAnnounceUrl')}
        description={t('pages.settings.subRiftAnnounceUrlDesc')}
      >
        <Input
          value={allSetting.subRiftAnnounceUrl}
          maxLength={512}
          status={announceUrlInvalid ? 'error' : undefined}
          placeholder="https://t.me/your_channel"
          onChange={(e) => updateSetting({ subRiftAnnounceUrl: e.target.value })}
        />
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftSupportUrl')}
        description={t('pages.settings.subRiftSupportUrlDesc')}
      >
        <Input
          value={allSetting.subRiftSupportUrl}
          maxLength={512}
          status={supportUrlInvalid ? 'error' : undefined}
          placeholder="https://t.me/your_support"
          onChange={(e) => updateSetting({ subRiftSupportUrl: e.target.value })}
        />
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftWebPageUrl')}
        description={t('pages.settings.subRiftWebPageUrlDesc')}
      >
        <Input
          value={allSetting.subRiftWebPageUrl}
          maxLength={512}
          status={webPageUrlInvalid ? 'error' : undefined}
          placeholder="https://panel.example.com"
          onChange={(e) => updateSetting({ subRiftWebPageUrl: e.target.value })}
        />
      </SettingListItem>

      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftPreviewResponse')}
        description={t('pages.settings.subRiftPreviewResponseDesc')}
      >
        <Button icon={<EyeOutlined aria-hidden />} onClick={handlePreview}>
          {t('pages.settings.subRiftPreviewResponse')}
        </Button>
      </SettingListItem>

      <Modal
        open={previewOpen}
        title={t('pages.settings.subRiftPreviewResponse')}
        footer={<Button onClick={() => setPreviewOpen(false)}>{t('close')}</Button>}
        onCancel={() => setPreviewOpen(false)}
        width={720}
      >
        {previewLoading ? (
          <Card loading bordered={false} />
        ) : preview ? (
          <Space direction="vertical" style={{ width: '100%' }} size="middle">
            {!preview.valid ? (
              <Alert
                type="error"
                showIcon
                message={preview.error || t('pages.settings.subRiftValidationFailed')}
              />
            ) : (
              <Alert
                type="success"
                showIcon
                message={
                  <Space wrap>
                    <span>{t('pages.settings.subRiftPreviewValid')}</span>
                    <Tag color="blue">
                      {t('pages.settings.subRiftConfigDelivery')}: {preview.deliveryResolved}
                    </Tag>
                    <Tag>
                      {t('pages.settings.subRiftPreviewJsonLabel')}: {preview.configBytes} B
                    </Tag>
                    <Tag
                      color={
                        preview.configBase64Len > RIFT_LIMITS.inlineAutoBytes ? 'orange' : 'green'
                      }
                    >
                      {t('pages.settings.subRiftPreviewHeaderLabel')}: {preview.configBase64Len} B
                    </Tag>
                  </Space>
                }
              />
            )}
            <Descriptions bordered size="small" column={1}>
              {Object.keys(preview.headers || {}).length === 0 ? (
                <Descriptions.Item label={t('pages.settings.subRiftHeadersLabel')}>
                  <Typography.Text type="secondary">
                    {t('pages.settings.subRiftPreviewNoHeaders')}
                  </Typography.Text>
                </Descriptions.Item>
              ) : (
                Object.entries(preview.headers).map(([k, v]) => (
                  <Descriptions.Item key={k} label={k}>
                    <Typography.Text code copyable style={{ wordBreak: 'break-all', fontSize: 12 }}>
                      {v.length > 260 ? `${v.slice(0, 260)}… (${v.length})` : v}
                    </Typography.Text>
                  </Descriptions.Item>
                ))
              )}
            </Descriptions>
          </Space>
        ) : null}
      </Modal>
    </>
  );
}
