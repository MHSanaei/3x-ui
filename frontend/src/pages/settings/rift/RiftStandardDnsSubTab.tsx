import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Card,
  Col,
  Input,
  Popconfirm,
  Row,
  Select,
  Space,
  Switch,
  Tag,
  Typography,
  message,
} from 'antd';
import { CodeOutlined, ImportOutlined } from '@ant-design/icons';
import type { ImportResult } from '@/generated/types';
import type { AllSetting } from '@/models/setting';
import { SettingListItem } from '@/components/ui';
import { HttpUtil } from '@/utils';
import {
  RIFT_LIMITS,
  arrayToLines,
  isValidDnsServer,
  linesToArray,
  normalizeV1RoutingToStandard,
  parseRiftConfigJson,
  serializeRiftConfig,
  utf8ByteLength,
  validateRiftConfigShape,
  type RiftDNSConfig,
  type RiftRoutingConfig,
  type RiftStandardRouting,
} from './riftTypes';
import { RIFT_ROUTING_PRESETS } from './riftPresets';

interface LinesTextAreaProps {
  ariaLabel: string;
  rows: number;
  placeholder: string;
  disabled?: boolean;
  values?: string[];
  onChangeValues: (next: string[]) => void;
}

function LinesTextArea({
  ariaLabel,
  rows,
  placeholder,
  disabled,
  values,
  onChangeValues,
}: LinesTextAreaProps) {
  const serialized = arrayToLines(values);
  const [draft, setDraft] = useState<string | null>(null);
  const displayValue =
    draft !== null && arrayToLines(linesToArray(draft)) === serialized ? draft : serialized;

  return (
    <Input.TextArea
      aria-label={ariaLabel}
      disabled={disabled}
      rows={rows}
      style={{ marginTop: 4, fontFamily: 'monospace', fontSize: 12 }}
      placeholder={placeholder}
      value={displayValue}
      onChange={(e) => {
        const raw = e.target.value;
        setDraft(raw);
        onChangeValues(linesToArray(raw));
      }}
      onBlur={() => setDraft(null)}
    />
  );
}

interface RiftStandardDnsSubTabProps {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
  isMobile: boolean;
  onOpenRawJson: () => void;
}

export default function RiftStandardDnsSubTab({
  allSetting,
  updateSetting,
  isMobile,
  onOpenRawJson,
}: RiftStandardDnsSubTabProps) {
  const { t } = useTranslation();
  const [messageApi, contextHolder] = message.useMessage();
  const [selectedPreset, setSelectedPreset] = useState('global-clean');
  const [importSource, setImportSource] = useState('');
  const [importing, setImporting] = useState(false);
  const [importWarnings, setImportWarnings] = useState<string[]>([]);

  const translate = useCallback(
    (key: string, opts?: Record<string, unknown>) => (opts ? t(key, opts) : t(key)),
    [t],
  );

  // Track latest config JSON across async import calls so concurrent edits are never clobbered.
  const latestConfigJsonRef = useRef(allSetting.subRiftConfigJson);
  useEffect(() => {
    latestConfigJsonRef.current = allSetting.subRiftConfigJson;
  }, [allSetting.subRiftConfigJson]);

  const { config, error: parseError } = useMemo(
    () => parseRiftConfigJson(allSetting.subRiftConfigJson, translate),
    [allSetting.subRiftConfigJson, translate],
  );
  const locked = !!parseError;

  const routing: RiftRoutingConfig = useMemo(
    () => normalizeV1RoutingToStandard(config.routing) ?? {},
    [config.routing],
  );
  const standard: RiftStandardRouting = routing.standard ?? {};
  const dns: RiftDNSConfig = config.dns ?? {};

  const commitConfig = (
    nextRouting: RiftRoutingConfig,
    nextDns: RiftDNSConfig | undefined = config.dns,
  ) => {
    if (locked) return;
    updateSetting({
      subRiftConfigJson: serializeRiftConfig({
        ...config,
        routing: nextRouting,
        dns: nextDns,
      }),
    });
  };

  const commitStandard = (patch: Partial<RiftStandardRouting>) => {
    commitConfig({
      ...routing,
      standard: { ...standard, ...patch },
    });
  };

  const commitDns = (patch: Partial<RiftDNSConfig>) => {
    commitConfig(routing, { ...dns, ...patch });
  };

  const applyPreset = () => {
    if (locked) return;
    const preset = RIFT_ROUTING_PRESETS[selectedPreset];
    if (!preset) return;
    const nextRouting = structuredClone(preset.routing);
    if (preset.groupNameKeys && nextRouting.grouped?.groups) {
      nextRouting.grouped.groups = nextRouting.grouped.groups.map((g) => {
        const key = preset.groupNameKeys?.[g.id];
        return key ? { ...g, name: t(key) } : g;
      });
    }
    commitConfig(nextRouting, preset.dns ? structuredClone(preset.dns) : config.dns);
    messageApi.success(t('pages.settings.subRiftPresetApplied'));
  };

  const handleImport = async () => {
    const src = importSource.trim();
    if (!src || locked) return;
    setImporting(true);
    try {
      const res = await HttpUtil.post<ImportResult>(
        '/panel/api/setting/rift/importRouting',
        { source: src },
        { silent: true },
      );
      if (res?.success && res.obj && (res.obj.routing || res.obj.dns)) {
        const latest = parseRiftConfigJson(latestConfigJsonRef.current, translate);
        if (latest.error) {
          messageApi.error(latest.error);
          return;
        }
        const imported = res.obj;
        const normalizedImported = normalizeV1RoutingToStandard(imported.routing);
        const normalizedExisting = normalizeV1RoutingToStandard(latest.config.routing) ?? {};
        const mergedRouting: RiftRoutingConfig = {
          preferred_mode:
            normalizedImported?.preferred_mode || normalizedExisting.preferred_mode || 'standard',
          standard: normalizedImported?.standard ?? normalizedExisting.standard,
          grouped: normalizedImported?.grouped ?? normalizedExisting.grouped,
        };
        const mergedDns = imported.dns
          ? { ...(latest.config.dns ?? {}), ...imported.dns }
          : latest.config.dns;
        const mergedConfig = {
          ...latest.config,
          routing: mergedRouting,
          dns: mergedDns,
        };
        const shapeErr = validateRiftConfigShape(mergedConfig, translate);
        if (shapeErr) {
          messageApi.error(shapeErr);
          return;
        }
        const serialized = serializeRiftConfig(mergedConfig);
        const bytes = utf8ByteLength(serialized);
        if (bytes > RIFT_LIMITS.maxRemoteBytes) {
          messageApi.error(
            t('pages.settings.subRiftPayloadTooLarge', {
              max: RIFT_LIMITS.maxRemoteBytes,
              actual: bytes,
            }),
          );
          return;
        }
        updateSetting({ subRiftConfigJson: serialized });
        setImportSource('');
        setImportWarnings(imported.warnings ?? []);
        if (imported.warnings && imported.warnings.length > 0) {
          messageApi.warning(`${t('pages.settings.subRiftImportSuccess')}: ${imported.stats}`);
        } else {
          messageApi.success(`${t('pages.settings.subRiftImportSuccess')}: ${imported.stats}`);
        }
      } else {
        messageApi.error(res?.msg || t('pages.settings.subRiftImportFailed'));
      }
    } catch {
      messageApi.error(t('pages.settings.subRiftImportFailed'));
    } finally {
      setImporting(false);
    }
  };

  const totalBytes = utf8ByteLength(allSetting.subRiftConfigJson);
  const stdRuleCount =
    (standard.direct?.length || 0) +
    (standard.proxy?.length || 0) +
    (standard.block?.length || 0) +
    (standard.direct_ips?.length || 0) +
    (standard.proxy_ips?.length || 0) +
    (standard.block_ips?.length || 0);
  const hasExistingRouting =
    stdRuleCount > 0 ||
    (routing.grouped?.groups?.length || 0) > 0 ||
    (routing.grouped?.rules?.length || 0) > 0;
  const remoteDnsInvalid = !isValidDnsServer(dns.remote || '');
  const directDnsInvalid = !isValidDnsServer(dns.direct || '');

  return (
    <>
      {contextHolder}
      <SettingListItem
        paddings="small"
        title={t('pages.settings.subRiftRoutingPresets')}
        description={t('pages.settings.subRiftRoutingPresetsDesc')}
      >
        <Space wrap style={{ width: '100%' }}>
          <Select
            aria-label={t('pages.settings.subRiftRoutingPresets')}
            disabled={locked}
            value={selectedPreset}
            style={{ width: isMobile ? '100%' : 210 }}
            popupMatchSelectWidth={false}
            onChange={setSelectedPreset}
            options={Object.entries(RIFT_ROUTING_PRESETS).map(([value, p]) => ({
              value,
              label: t(p.labelKey),
            }))}
          />
          {hasExistingRouting && !locked ? (
            <Popconfirm
              title={t('pages.settings.subRiftApplyPreset')}
              description={t('pages.settings.subRiftApplyPresetConfirm')}
              onConfirm={applyPreset}
            >
              <Button type="primary">{t('pages.settings.subRiftApplyPreset')}</Button>
            </Popconfirm>
          ) : (
            <Button type="primary" disabled={locked} onClick={applyPreset}>
              {t('pages.settings.subRiftApplyPreset')}
            </Button>
          )}
          <Button icon={<CodeOutlined aria-hidden />} onClick={onOpenRawJson}>
            {t('pages.settings.subRiftRawJson')}
          </Button>
        </Space>
      </SettingListItem>

      <Card size="small" style={{ marginTop: 12 }} title={t('pages.settings.subRiftImportTitle')}>
        <Typography.Paragraph type="secondary" style={{ marginBottom: 8, fontSize: 12 }}>
          {t('pages.settings.subRiftImportDesc')}
        </Typography.Paragraph>
        <Space direction="vertical" style={{ width: '100%' }} size="small">
          <Input.TextArea
            aria-label={t('pages.settings.subRiftImportTitle')}
            disabled={locked}
            value={importSource}
            rows={3}
            placeholder={t('pages.settings.subRiftImportPlaceholder')}
            onChange={(e) => setImportSource(e.target.value)}
          />
          <Space wrap style={{ width: '100%' }}>
            {hasExistingRouting && !locked ? (
              <Popconfirm
                title={t('pages.settings.subRiftImportAction')}
                description={t('pages.settings.subRiftImportConfirm')}
                onConfirm={handleImport}
              >
                <Button
                  type="primary"
                  icon={<ImportOutlined aria-hidden />}
                  loading={importing}
                  disabled={!importSource.trim()}
                >
                  {t('pages.settings.subRiftImportAction')}
                </Button>
              </Popconfirm>
            ) : (
              <Button
                type="primary"
                icon={<ImportOutlined aria-hidden />}
                loading={importing}
                disabled={locked || !importSource.trim()}
                onClick={handleImport}
              >
                {t('pages.settings.subRiftImportAction')}
              </Button>
            )}
            <Tag color={totalBytes > RIFT_LIMITS.inlineAutoBytes ? 'orange' : 'blue'}>
              {t('pages.settings.subRiftPreviewJsonLabel')}: {totalBytes} B /{' '}
              {RIFT_LIMITS.maxRemoteBytes} B
            </Tag>
            <Select
              aria-label={t('pages.settings.subRiftRoutingMode')}
              disabled={locked}
              value={routing.preferred_mode || ''}
              style={{ minWidth: isMobile ? '100%' : 250 }}
              popupMatchSelectWidth={false}
              onChange={(v) =>
                commitConfig({ ...routing, preferred_mode: v as '' | 'standard' | 'grouped' })
              }
              options={[
                { value: '', label: t('pages.settings.subRiftPreferredAuto') },
                { value: 'standard', label: t('pages.settings.subRiftModeStandard') },
                { value: 'grouped', label: t('pages.settings.subRiftModeGrouped') },
              ]}
            />
          </Space>
          {importWarnings.length > 0 && (
            <Alert
              type="warning"
              showIcon
              closable
              onClose={() => setImportWarnings([])}
              message={importWarnings.join(' · ')}
            />
          )}
        </Space>
      </Card>

      <Card
        size="small"
        style={{ marginTop: 12 }}
        title={
          <Space wrap>
            <span>{t('pages.settings.subRiftStandardTitle')}</span>
            <Tag color={stdRuleCount > RIFT_LIMITS.maxRules ? 'red' : 'blue'}>
              {stdRuleCount} / {RIFT_LIMITS.maxRules}
            </Tag>
          </Space>
        }
        extra={
          <Select
            aria-label={t('pages.settings.subRiftRouteOrderLabel')}
            disabled={locked}
            size="small"
            value={standard.route_order || 'block-proxy-direct'}
            style={{ minWidth: isMobile ? 180 : 255 }}
            popupMatchSelectWidth={false}
            onChange={(v) => commitStandard({ route_order: v })}
            options={[
              {
                value: 'block-proxy-direct',
                label: t('pages.settings.subRiftRouteOrderBlockProxyDirect'),
              },
              {
                value: 'block-direct-proxy',
                label: t('pages.settings.subRiftRouteOrderBlockDirectProxy'),
              },
              {
                value: 'direct-proxy-block',
                label: t('pages.settings.subRiftRouteOrderDirectProxyBlock'),
              },
              {
                value: 'proxy-direct-block',
                label: t('pages.settings.subRiftRouteOrderProxyDirectBlock'),
              },
            ]}
          />
        }
      >
        <Row gutter={[12, 12]}>
          <Col xs={24} md={8}>
            <Typography.Text strong style={{ fontSize: 12 }}>
              {t('pages.settings.subRiftDirectDomains')}
            </Typography.Text>
            <LinesTextArea
              ariaLabel={t('pages.settings.subRiftDirectDomains')}
              disabled={locked}
              rows={4}
              placeholder={'geosite:private\ndomain:example.org'}
              values={standard.direct}
              onChangeValues={(direct) => commitStandard({ direct })}
            />
            <Typography.Text strong style={{ fontSize: 12, display: 'block', marginTop: 8 }}>
              {t('pages.settings.subRiftDirectIps')}
            </Typography.Text>
            <LinesTextArea
              ariaLabel={t('pages.settings.subRiftDirectIps')}
              disabled={locked}
              rows={2}
              placeholder={'geoip:private\n192.0.2.0/24'}
              values={standard.direct_ips}
              onChangeValues={(direct_ips) => commitStandard({ direct_ips })}
            />
          </Col>
          <Col xs={24} md={8}>
            <Typography.Text strong style={{ fontSize: 12 }}>
              {t('pages.settings.subRiftProxyDomains')}
            </Typography.Text>
            <LinesTextArea
              ariaLabel={t('pages.settings.subRiftProxyDomains')}
              disabled={locked}
              rows={4}
              placeholder={'geosite:openai\ngeosite:youtube'}
              values={standard.proxy}
              onChangeValues={(proxy) => commitStandard({ proxy })}
            />
            <Typography.Text strong style={{ fontSize: 12, display: 'block', marginTop: 8 }}>
              {t('pages.settings.subRiftProxyIps')}
            </Typography.Text>
            <LinesTextArea
              ariaLabel={t('pages.settings.subRiftProxyIps')}
              disabled={locked}
              rows={2}
              placeholder={'198.51.100.0/24'}
              values={standard.proxy_ips}
              onChangeValues={(proxy_ips) => commitStandard({ proxy_ips })}
            />
          </Col>
          <Col xs={24} md={8}>
            <Typography.Text strong style={{ fontSize: 12 }}>
              {t('pages.settings.subRiftBlockDomains')}
            </Typography.Text>
            <LinesTextArea
              ariaLabel={t('pages.settings.subRiftBlockDomains')}
              disabled={locked}
              rows={4}
              placeholder={'geosite:category-ads-all'}
              values={standard.block}
              onChangeValues={(block) => commitStandard({ block })}
            />
            <Typography.Text strong style={{ fontSize: 12, display: 'block', marginTop: 8 }}>
              {t('pages.settings.subRiftBlockIps')}
            </Typography.Text>
            <LinesTextArea
              ariaLabel={t('pages.settings.subRiftBlockIps')}
              disabled={locked}
              rows={2}
              placeholder={'203.0.113.0/24'}
              values={standard.block_ips}
              onChangeValues={(block_ips) => commitStandard({ block_ips })}
            />
          </Col>
        </Row>
      </Card>

      <Card size="small" style={{ marginTop: 12 }} title={t('pages.settings.subRiftDnsTitle')}>
        <Row gutter={[12, 12]}>
          <Col xs={24} md={10}>
            <Typography.Text style={{ fontSize: 12 }}>
              {t('pages.settings.subRiftRemoteDnsLabel')}
            </Typography.Text>
            <Input
              aria-label={t('pages.settings.subRiftRemoteDnsLabel')}
              disabled={locked}
              style={{ marginTop: 4 }}
              value={dns.remote || ''}
              status={remoteDnsInvalid ? 'error' : undefined}
              placeholder="https://1.1.1.1/dns-query"
              onChange={(e) => commitDns({ remote: e.target.value || undefined })}
            />
          </Col>
          <Col xs={24} md={10}>
            <Typography.Text style={{ fontSize: 12 }}>
              {t('pages.settings.subRiftDirectDnsLabel')}
            </Typography.Text>
            <Input
              aria-label={t('pages.settings.subRiftDirectDnsLabel')}
              disabled={locked}
              style={{ marginTop: 4 }}
              value={dns.direct || ''}
              status={directDnsInvalid ? 'error' : undefined}
              placeholder="1.1.1.1"
              onChange={(e) => commitDns({ direct: e.target.value || undefined })}
            />
          </Col>
          <Col xs={24} md={4} style={{ display: 'flex', alignItems: 'flex-end', gap: 8 }}>
            <Switch
              aria-label={t('pages.settings.subRiftFakeDnsLabel')}
              disabled={locked}
              checked={dns.fake_dns ?? false}
              onChange={(v) => commitDns({ fake_dns: v })}
            />
            <Typography.Text style={{ fontSize: 12 }}>
              {t('pages.settings.subRiftFakeDnsLabel')}
            </Typography.Text>
          </Col>
        </Row>
      </Card>
    </>
  );
}
