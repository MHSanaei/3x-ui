import { useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useQueryClient } from '@tanstack/react-query';
import {
  Alert,
  Button,
  Card,
  Input,
  InputNumber,
  Popconfirm,
  Space,
  Switch,
  Tag,
  Typography,
  message,
} from 'antd';
import { KeyOutlined, ReloadOutlined, DeleteOutlined } from '@ant-design/icons';
import {
  RiftRegenerateAuthSecretResultSchema,
  RiftRegenerateKeyResultSchema,
} from '@/generated/zod';
import { keys } from '@/api/queryKeys';
import type { AllSetting } from '@/models/setting';
import { SettingListItem } from '@/components/ui';
import { HttpUtil } from '@/utils';
import { onNumber } from '@/utils/onNumber';
import { RIFT_EMOJI_TRIGGERS } from './riftPresets';
import {
  RIFT_LIMITS,
  isValidRskMirrors,
  parseRiftConfigJson,
  serializeRiftConfig,
  utf8ByteLength,
} from './riftTypes';

interface RiftSecuritySubTabProps {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
}

export function parseRiftTriggers(raw: string): string[] {
  const s = (raw || '').trim();
  if (!s) return [];
  try {
    const parsed = JSON.parse(s);
    if (Array.isArray(parsed)) return parsed.map((v) => String(v).replace(/\uFE0F/g, ''));
  } catch {
    // Fall through to comma-separated tokens.
  }
  return s
    .split(',')
    .map((x) => x.trim().replace(/\uFE0F/g, ''))
    .filter(Boolean);
}

export default function RiftSecuritySubTab({ allSetting, updateSetting }: RiftSecuritySubTabProps) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const [messageApi, contextHolder] = message.useMessage();
  const [regenKeyLoading, setRegenKeyLoading] = useState(false);
  const [regenSecretLoading, setRegenSecretLoading] = useState(false);

  const enabledTriggers = useMemo(
    () => new Set(parseRiftTriggers(allSetting.subRiftEmojiTriggers)),
    [allSetting.subRiftEmojiTriggers],
  );

  const toggleTrigger = (emoji: string, checked: boolean) => {
    const next = new Set(enabledTriggers);
    if (checked) next.add(emoji);
    else next.delete(emoji);
    const arr = Array.from(next);
    updateSetting({ subRiftEmojiTriggers: arr.length > 0 ? JSON.stringify(arr) : '' });
  };

  const handleRegenerateKey = async () => {
    setRegenKeyLoading(true);
    try {
      const res = await HttpUtil.post('/panel/api/setting/rift/regenerateKey', undefined, {
        silent: true,
      });
      const parsed = res?.success ? RiftRegenerateKeyResultSchema.safeParse(res.obj) : null;
      if (parsed?.success && parsed.data.publicKey) {
        updateSetting({
          subRiftEd25519PublicKey: parsed.data.publicKey,
          hasSubRiftEd25519PrivateKey: true,
        });
        await queryClient.invalidateQueries({ queryKey: keys.settings.all() });
        messageApi.success(t('pages.settings.subRiftKeyRegenerated'));
      } else {
        messageApi.error(res?.msg || t('pages.settings.subRiftActionFailed'));
      }
    } catch {
      messageApi.error(t('pages.settings.subRiftActionFailed'));
    } finally {
      setRegenKeyLoading(false);
    }
  };

  const handleRegenerateAuthSecret = async () => {
    setRegenSecretLoading(true);
    try {
      const res = await HttpUtil.post('/panel/api/setting/rift/regenerateAuthSecret', undefined, {
        silent: true,
      });
      const parsed = res?.success ? RiftRegenerateAuthSecretResultSchema.safeParse(res.obj) : null;
      if (parsed?.success && parsed.data.hasAuthSecret) {
        updateSetting({
          hasSubRiftAuthSecret: true,
          clearSubRiftAuthSecret: false,
        });
        await queryClient.invalidateQueries({ queryKey: keys.settings.all() });
        messageApi.success(t('pages.settings.subRiftAuthSecretGenerated'));
      } else {
        messageApi.error(res?.msg || t('pages.settings.subRiftActionFailed'));
      }
    } catch {
      messageApi.error(t('pages.settings.subRiftActionFailed'));
    } finally {
      setRegenSecretLoading(false);
    }
  };

  const { config, error: parseError } = useMemo(
    () => parseRiftConfigJson(allSetting.subRiftConfigJson),
    [allSetting.subRiftConfigJson],
  );

  const updateConfigFlag = (patch: { disableQr?: boolean; disableUrlEdit?: boolean }) => {
    if (parseError) return;
    updateSetting({
      subRiftConfigJson: serializeRiftConfig({ ...config, ...patch }),
    });
  };

  const hintBytes = utf8ByteLength((allSetting.subRiftRskHint || '').trim());
  const mirrorsInvalid = !isValidRskMirrors(allSetting.subRiftRskMirrors || '');

  return (
    <>
      {contextHolder}
      <Card
        size="small"
        title={t('pages.settings.subRiftEmojiTriggersTitle')}
        style={{ marginBottom: 14 }}
      >
        <Typography.Paragraph type="secondary" style={{ marginBottom: 10 }}>
          {t('pages.settings.subRiftEmojiTriggersDesc')}
        </Typography.Paragraph>
        <Space wrap size={[12, 10]}>
          {RIFT_EMOJI_TRIGGERS.map(({ emoji, labelKey }) => {
            const active = enabledTriggers.has(emoji);
            return (
              <Tag
                key={emoji}
                color={active ? 'blue' : undefined}
                style={{
                  padding: '4px 10px',
                  display: 'inline-flex',
                  alignItems: 'center',
                  gap: 8,
                }}
              >
                <span style={{ fontSize: 15 }}>{emoji}</span>
                <span>{t(labelKey)}</span>
                <Switch
                  size="small"
                  aria-label={t(labelKey)}
                  checked={active}
                  onChange={(v) => toggleTrigger(emoji, v)}
                />
              </Tag>
            );
          })}
        </Space>
      </Card>

      <Card
        size="small"
        title={t('pages.settings.subRiftSealedTitle')}
        style={{ marginBottom: 14 }}
      >
        <SettingListItem
          paddings="small"
          title={t('pages.settings.subRiftDisableQr')}
          description={t('pages.settings.subRiftDisableQrDesc')}
        >
          <Switch
            disabled={!!parseError}
            checked={config.disableQr === true}
            onChange={(v) => updateConfigFlag({ disableQr: v || undefined })}
          />
        </SettingListItem>

        <SettingListItem
          paddings="small"
          title={t('pages.settings.subRiftDisableUrlEdit')}
          description={t('pages.settings.subRiftDisableUrlEditDesc')}
        >
          <Switch
            disabled={!!parseError}
            checked={config.disableUrlEdit === true}
            onChange={(v) => updateConfigFlag({ disableUrlEdit: v || undefined })}
          />
        </SettingListItem>

        <SettingListItem
          paddings="small"
          title={t('pages.settings.subRiftSealedEnable')}
          description={t('pages.settings.subRiftSealedEnableDesc')}
        >
          <Switch
            checked={allSetting.subRiftSealedEnable}
            onChange={(v) =>
              updateSetting(
                v
                  ? { subRiftSealedEnable: true }
                  : { subRiftSealedEnable: false, subRiftSealedRequire: false },
              )
            }
          />
        </SettingListItem>

        <SettingListItem
          paddings="small"
          title={t('pages.settings.subRiftSealedRequire')}
          description={t('pages.settings.subRiftSealedRequireDesc')}
        >
          <Switch
            checked={allSetting.subRiftSealedRequire}
            disabled={!allSetting.subRiftSealedEnable}
            onChange={(v) => updateSetting({ subRiftSealedRequire: v })}
          />
        </SettingListItem>

        <SettingListItem
          paddings="small"
          title={t('pages.settings.subRiftSealedTTL')}
          description={t('pages.settings.subRiftSealedTTLDesc')}
        >
          <InputNumber
            value={allSetting.subRiftSealedTTL || 3600}
            min={60}
            max={86400}
            disabled={!allSetting.subRiftSealedEnable}
            style={{ width: 140 }}
            onChange={onNumber((v) => updateSetting({ subRiftSealedTTL: v }))}
          />
        </SettingListItem>

        <SettingListItem
          paddings="small"
          title={t('pages.settings.subRiftEd25519PubKey')}
          description={t('pages.settings.subRiftEd25519PubKeyDesc')}
        >
          <Space direction="vertical" style={{ width: '100%' }} size={6}>
            <Space wrap>
              {allSetting.subRiftEd25519PublicKey ? (
                <Typography.Text code copyable style={{ wordBreak: 'break-all' }}>
                  {allSetting.subRiftEd25519PublicKey}
                </Typography.Text>
              ) : (
                <Typography.Text type="secondary">
                  {t('pages.settings.subRiftKeyNotGenerated')}
                </Typography.Text>
              )}
            </Space>
            <Popconfirm
              title={t('pages.settings.subRiftRegenerateKey')}
              description={t('pages.settings.subRiftRegenerateKeyConfirm')}
              okButtonProps={{ danger: true }}
              onConfirm={handleRegenerateKey}
            >
              <Button size="small" icon={<ReloadOutlined aria-hidden />} loading={regenKeyLoading}>
                {t('pages.settings.subRiftRegenerateKey')}
              </Button>
            </Popconfirm>
          </Space>
        </SettingListItem>

        <SettingListItem
          paddings="small"
          title={t('pages.settings.subRiftAuthSecret')}
          description={t('pages.settings.subRiftAuthSecretDesc')}
        >
          <Space direction="vertical" size={4} style={{ width: '100%' }}>
            <Space wrap>
              <Tag
                color={
                  allSetting.hasSubRiftAuthSecret && !allSetting.clearSubRiftAuthSecret
                    ? 'green'
                    : 'default'
                }
              >
                {allSetting.hasSubRiftAuthSecret && !allSetting.clearSubRiftAuthSecret
                  ? t('pages.settings.subRiftSecretConfigured')
                  : t('pages.settings.subRiftSecretNotSet')}
              </Tag>
              <Popconfirm
                title={t('pages.settings.subRiftGenerateSecret')}
                description={t('pages.settings.subRiftGenerateSecretConfirm')}
                okButtonProps={{ danger: true }}
                onConfirm={handleRegenerateAuthSecret}
              >
                <Button
                  size="small"
                  icon={<KeyOutlined aria-hidden />}
                  loading={regenSecretLoading}
                >
                  {t('pages.settings.subRiftGenerateSecret')}
                </Button>
              </Popconfirm>
              {allSetting.hasSubRiftAuthSecret && !allSetting.clearSubRiftAuthSecret && (
                <Popconfirm
                  title={t('pages.settings.subRiftClearSecret')}
                  description={t('pages.settings.subRiftClearSecretConfirm')}
                  okButtonProps={{ danger: true }}
                  onConfirm={() => updateSetting({ clearSubRiftAuthSecret: true })}
                >
                  <Button size="small" danger icon={<DeleteOutlined aria-hidden />}>
                    {t('pages.settings.subRiftClearSecret')}
                  </Button>
                </Popconfirm>
              )}
            </Space>
            {allSetting.clearSubRiftAuthSecret && (
              <Typography.Text type="warning" style={{ fontSize: 12 }}>
                {t('pages.settings.subRiftClearSecretPending')}
              </Typography.Text>
            )}
          </Space>
        </SettingListItem>
      </Card>

      <Card size="small" title={t('pages.settings.subRiftRskTitle')}>
        <SettingListItem
          paddings="small"
          title={t('pages.settings.subRiftRskEnable')}
          description={t('pages.settings.subRiftRskEnableDesc')}
        >
          <Switch
            checked={allSetting.subRiftRskEnable}
            onChange={(v) => updateSetting({ subRiftRskEnable: v })}
          />
        </SettingListItem>

        {allSetting.subRiftRskEnable && (
          <>
            <SettingListItem
              paddings="small"
              title={t('pages.settings.subRiftRskMirrors')}
              description={t('pages.settings.subRiftRskMirrorsDesc')}
            >
              <Input.TextArea
                value={allSetting.subRiftRskMirrors}
                rows={2}
                status={mirrorsInvalid ? 'error' : undefined}
                placeholder={'https://mirror1.example.com/sub/\nhttps://mirror2.example.com/sub/'}
                onChange={(e) => updateSetting({ subRiftRskMirrors: e.target.value })}
              />
            </SettingListItem>

            <SettingListItem
              paddings="small"
              title={t('pages.settings.subRiftRskHideOrigin')}
              description={t('pages.settings.subRiftRskHideOriginDesc')}
            >
              <Switch
                checked={allSetting.subRiftRskHideOrigin}
                onChange={(v) => updateSetting({ subRiftRskHideOrigin: v })}
              />
            </SettingListItem>

            <SettingListItem
              paddings="small"
              title={t('pages.settings.subRiftRskPinPubKey')}
              description={t('pages.settings.subRiftRskPinPubKeyDesc')}
            >
              <Switch
                checked={allSetting.subRiftRskPinPubKey}
                onChange={(v) => updateSetting({ subRiftRskPinPubKey: v })}
              />
            </SettingListItem>

            <SettingListItem
              paddings="small"
              title={t('pages.settings.subRiftRskHint')}
              description={t('pages.settings.subRiftRskHintDesc')}
            >
              <Space style={{ width: '100%' }}>
                <Input
                  aria-label={t('pages.settings.subRiftRskHint')}
                  value={allSetting.subRiftRskHint}
                  placeholder="My VPN"
                  status={hintBytes > RIFT_LIMITS.maxRskHintBytes ? 'error' : undefined}
                  onChange={(e) => updateSetting({ subRiftRskHint: e.target.value })}
                />
                <Tag color={hintBytes > RIFT_LIMITS.maxRskHintBytes ? 'red' : 'blue'}>
                  {hintBytes} / {RIFT_LIMITS.maxRskHintBytes} B
                </Tag>
              </Space>
            </SettingListItem>

            {hintBytes > RIFT_LIMITS.maxRskHintBytes && (
              <Alert
                type="error"
                showIcon
                style={{ marginTop: 8 }}
                message={t('pages.settings.subRiftRskHintTooLong')}
              />
            )}
          </>
        )}
      </Card>
    </>
  );
}
