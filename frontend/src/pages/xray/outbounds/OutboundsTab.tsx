import { useCallback, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Col,
  Dropdown,
  Modal,
  Pagination,
  Popconfirm,
  Radio,
  Row,
  Space,
  Table,
  Tag,
  Tooltip,
  message,
} from 'antd';
import {
  PlusOutlined,
  CloudOutlined,
  ApiOutlined,
  MoreOutlined,
  RetweetOutlined,
  PlayCircleOutlined,
  DeleteOutlined,
  ExportOutlined,
  ImportOutlined,
} from '@ant-design/icons';

import { isOutboundProtocol } from '@/schemas/primitives';
import { usePanelPagination } from '@/hooks/usePanelPagination';
import { HttpUtil } from '@/utils';
import PromptModal from '@/components/feedback/PromptModal';
import TextModal from '@/components/feedback/TextModal';

import OutboundFormModal from './OutboundFormModal';
import type { OpenVPNStatus } from '@/schemas/xray';
import { propagateOutboundTagRename } from '../basics/helpers';
import {
  planOutboundDeletion,
  applyOutboundDeletion,
  emptyImpact,
  planOutboundsDeletion,
  applyOutboundsDeletion,
} from '../reference-cleanup';
import type { DeletionImpact } from '../reference-cleanup';
import DeletionImpactList from '../DeletionImpactList';
import { useMasterRules } from '@/api/queries/useMasterRouting';
import OutboundDisableImpactList from './OutboundDisableImpactList';
import {
  keepOutboundSwitch,
  outboundLostVia,
  planOutboundDisable,
  resolveOutboundAvailability,
  runningOutbounds,
  switchOutboundOn,
  type ExternalOutbounds,
} from '@/lib/xray/outbound-availability';
import { isBalancerLoopbackTag } from '../balancers/balancer-loopback';
import { outboundTestKey, probeStartsWireguard, testAllQueues } from '@/hooks/useXraySetting';
import type {
  XraySettingsValue,
  SetTemplate,
  OutboundTestMode,
  OutboundTestState,
  OutboundTrafficRow,
} from '@/hooks/useXraySetting';
import './OutboundsTab.css';

import type { OutboundRow } from './outbounds-tab-types';
import {
  originalOutboundIndex,
  outboundsToImport,
  sharedOutboundTag,
} from './outbounds-tab-helpers';
import { useOutboundColumns } from './useOutboundColumns';
import OutboundCardList from './OutboundCardList';
import SubscriptionOutbounds from './SubscriptionOutbounds';
import OutboundSubscriptionsModal from './OutboundSubscriptionsModal';

const EMPTY_TAGS: ReadonlySet<string> = new Set();

function outboundTagValue(outbound: unknown): string | null {
  if (!outbound || typeof outbound !== 'object') return null;
  const tag = (outbound as { tag?: unknown }).tag;
  return typeof tag === 'string' && tag.trim() !== '' ? tag : null;
}

function outboundTagCounts(outbounds: unknown): Map<string, number> {
  const counts = new Map<string, number>();
  if (!Array.isArray(outbounds)) return counts;
  for (const outbound of outbounds) {
    const tag = outboundTagValue(outbound);
    if (tag !== null) counts.set(tag, (counts.get(tag) ?? 0) + 1);
  }
  return counts;
}

function isEligibleTag(tag: unknown, counts: ReadonlyMap<string, number>): boolean {
  return (
    typeof tag === 'string' &&
    tag.trim() !== '' &&
    !isBalancerLoopbackTag(tag) &&
    counts.get(tag) === 1
  );
}

function resolveTagTargets(settings: XraySettingsValue, tags: readonly string[]): number[] | null {
  const outbounds = settings.outbounds;
  if (!Array.isArray(outbounds)) return null;
  const counts = new Map<string, number>();
  const firstIndex = new Map<string, number>();
  outbounds.forEach((outbound, index) => {
    const tag = outboundTagValue(outbound);
    if (tag === null) return;
    counts.set(tag, (counts.get(tag) ?? 0) + 1);
    if (!firstIndex.has(tag)) firstIndex.set(tag, index);
  });
  const seen = new Set<string>();
  const targets: number[] = [];
  for (const tag of tags) {
    if (seen.has(tag) || !isEligibleTag(tag, counts)) return null;
    seen.add(tag);
    const index = firstIndex.get(tag);
    if (index === undefined) return null;
    targets.push(index);
  }
  return targets;
}

interface BulkConfirmation {
  snapshot: XraySettingsValue;
  tags: string[];
  impact: DeletionImpact;
}

interface TagSelection {
  template: XraySettingsValue;
  tags: ReadonlySet<string>;
}

interface OutboundsTabProps {
  templateSettings: XraySettingsValue | null;
  setTemplateSettings: SetTemplate;
  outboundsTraffic: OutboundTrafficRow[];
  outboundTestStates: Record<string, OutboundTestState>;
  testingAll: boolean;
  inboundTags: string[];
  externalOutbounds?: ExternalOutbounds;
  subscriptionOutbounds?: unknown[];
  subscriptionOutboundTags?: string[];
  openvpnEnabled?: boolean;
  openvpnStatuses?: Record<string, OpenVPNStatus>;
  isMobile: boolean;
  onResetTraffic: (tag: string) => void;
  onTest: (outbound: unknown, mode: string) => void;
  onTestAll: (mode: string) => void;
  onShowWarp: () => void;
  onShowNord: () => void;
  onShowPia: () => void;
  onRefreshXrayData?: () => void;
}

export default function OutboundsTab({
  templateSettings,
  setTemplateSettings,
  outboundsTraffic,
  outboundTestStates,
  testingAll,
  inboundTags: _inboundTags,
  externalOutbounds,
  subscriptionOutbounds,
  subscriptionOutboundTags,
  openvpnEnabled,
  openvpnStatuses,
  isMobile,
  onResetTraffic,
  onTest,
  onTestAll,
  onShowWarp,
  onShowNord,
  onShowPia,
  onRefreshXrayData,
}: OutboundsTabProps) {
  const { t } = useTranslation();
  const [modal, modalContextHolder] = Modal.useModal();
  const [messageApi, messageContextHolder] = message.useMessage();
  const [testMode, setTestMode] = useState<OutboundTestMode>('tcp');
  const [modalOpen, setModalOpen] = useState(false);
  const [editingOutbound, setEditingOutbound] = useState<Record<string, unknown> | null>(null);
  const [initialProtocol, setInitialProtocol] = useState<'openvpn'>();
  const [editingIndex, setEditingIndex] = useState<number | null>(null);
  const [existingTags, setExistingTags] = useState<string[]>([]);

  const [subManagerOpen, setSubManagerOpen] = useState(false);

  const templateOutbounds: unknown = templateSettings?.outbounds;
  const outbounds = useMemo(
    () => (Array.isArray(templateOutbounds) ? templateOutbounds : []) as OutboundRow[],
    [templateOutbounds],
  );

  const masterRules = useMasterRules();
  const availability = useMemo(
    () => resolveOutboundAvailability(templateSettings, externalOutbounds),
    [templateSettings, externalOutbounds],
  );
  const disabledTags = useMemo(
    () => new Set(availability.outbounds.keys()),
    [availability.outbounds],
  );

  const rows = useMemo(
    () =>
      outbounds
        .map((outbound, key) => {
          const row: OutboundRow = { ...outbound, key, testKey: outboundTestKey(outbound) };
          row.lostVia = outboundLostVia(outbound, availability);
          if (row.protocol?.toLowerCase() === 'openvpn') {
            row.openvpnStatus =
              !openvpnEnabled || row.settings?.disabled === true || row.lostVia !== undefined
                ? { state: 'disabled' }
                : ((row.tag ? openvpnStatuses?.[row.tag] : undefined) ?? { state: 'notApplied' });
          }
          return row;
        })
        .filter((row) => {
          const tag = outboundTagValue(row);
          return tag === null || !isBalancerLoopbackTag(tag);
        }),
    [outbounds, availability, openvpnEnabled, openvpnStatuses],
  );
  const { pageItems: pageRows, offset: pageOffset, pagination } = usePanelPagination(rows);
  const rowsRef = useRef(rows);
  // The memoized columns keep an older toggle, which must still see rules that load after the rows.
  const masterRulesRef = useRef(masterRules);
  useLayoutEffect(() => {
    rowsRef.current = rows;
    masterRulesRef.current = masterRules;
  }, [rows, masterRules]);

  const tagCounts = useMemo(() => outboundTagCounts(templateOutbounds), [templateOutbounds]);
  const isSelectable = useCallback(
    (row: OutboundRow) => isEligibleTag(row.tag, tagCounts),
    [tagCounts],
  );

  // Selection is bound to the template object it was made on, so a replaced
  // draft cannot inherit checkboxes for rows that merely reuse a tag.
  const [selection, setSelection] = useState<TagSelection | null>(null);
  const selectedTags = selection?.template === templateSettings ? selection.tags : EMPTY_TAGS;
  const selectedRows = useMemo(
    () => rows.filter((row) => isSelectable(row) && selectedTags.has(row.tag ?? '')),
    [isSelectable, rows, selectedTags],
  );
  const [bulkConfirmation, setBulkConfirmation] = useState<BulkConfirmation | null>(null);

  // A confirmation belongs to the desktop layout that opened it.
  if (isMobile && bulkConfirmation) setBulkConfirmation(null);

  const bulkStale = bulkConfirmation !== null && templateSettings !== bulkConfirmation.snapshot;

  const dialerProxyTags = useMemo(() => {
    const tags = new Set<string>();
    outbounds.forEach((o, i) => {
      if (i === editingIndex) return;
      if (isOutboundProtocol(o, 'blackhole')) return;
      const tag = outboundTagValue(o);
      if (tag !== null) tags.add(tag);
    });
    for (const tag of subscriptionOutboundTags || []) {
      if (tag) tags.add(tag);
    }
    return [...tags];
  }, [outbounds, editingIndex, subscriptionOutboundTags]);

  const mutate = useCallback(
    (mutator: (next: XraySettingsValue) => void) => {
      setTemplateSettings((prev) => {
        if (!prev) return prev;
        const clone = JSON.parse(JSON.stringify(prev)) as XraySettingsValue;
        mutator(clone);
        return clone;
      });
    },
    [setTemplateSettings],
  );

  const mutateKeepingSelection = useCallback(
    (mutator: (next: XraySettingsValue) => void) => {
      if (!templateSettings) return;
      const clone = JSON.parse(JSON.stringify(templateSettings)) as XraySettingsValue;
      mutator(clone);
      setTemplateSettings((prev) => (prev === templateSettings ? clone : prev));
      setSelection((prev) =>
        prev && prev.template === templateSettings ? { template: clone, tags: prev.tags } : prev,
      );
    },
    [setTemplateSettings, templateSettings],
  );

  function openAdd(protocol?: 'openvpn') {
    setInitialProtocol(protocol);
    setEditingOutbound(null);
    setEditingIndex(null);
    setExistingTags(
      outbounds
        .map((outbound) => outboundTagValue(outbound))
        .filter((tag): tag is string => tag !== null),
    );
    setModalOpen(true);
  }

  function openEdit(idx: number) {
    const target = originalOutboundIndex(rowsRef.current, idx);
    setEditingOutbound(outbounds[target] as unknown as Record<string, unknown>);
    setEditingIndex(target);
    setExistingTags(
      outbounds
        .filter((_, i) => i !== target)
        .map((outbound) => outboundTagValue(outbound))
        .filter((tag): tag is string => tag !== null),
    );
    setModalOpen(true);
  }
  function onConfirm(outbound: Record<string, unknown>) {
    const newTag = typeof outbound.tag === 'string' ? outbound.tag : '';
    mutate((tt) => {
      if (!Array.isArray(tt.outbounds)) tt.outbounds = [];
      if (editingIndex == null) {
        if (!newTag) return;
        tt.outbounds.push(outbound as never);
      } else {
        const previous = tt.outbounds[editingIndex];
        const oldTag = previous?.tag;
        tt.outbounds[editingIndex] = keepOutboundSwitch(previous, outbound) as never;
        if (oldTag && newTag && oldTag !== newTag) {
          propagateOutboundTagRename(tt, oldTag, newTag, externalOutbounds);
        }
      }
    });
    setModalOpen(false);
  }

  function confirmDelete(idx: number) {
    const target = originalOutboundIndex(rowsRef.current, idx);
    const impact = templateSettings
      ? planOutboundDeletion(templateSettings, target, externalOutbounds, masterRulesRef.current)
      : emptyImpact();
    modal.confirm({
      title: `${t('delete')} ${t('pages.xray.Outbounds')} #${idx + 1}?`,
      content: <DeletionImpactList impact={impact} />,
      okText: t('delete'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: () => {
        mutate((tt) => applyOutboundDeletion(tt, target, externalOutbounds));
      },
    });
  }
  function confirmBulkDelete() {
    if (!templateSettings) return;
    const tags = selectedRows.map((row) => row.tag as string);
    if (tags.length === 0) return;
    const targets = resolveTagTargets(templateSettings, tags);
    if (!targets) {
      setSelection(null);
      return;
    }
    setBulkConfirmation({
      snapshot: templateSettings,
      tags,
      impact: planOutboundsDeletion(templateSettings, targets, externalOutbounds, masterRules),
    });
  }
  function applyBulkDelete() {
    const confirmation = bulkConfirmation;
    if (!confirmation) return;
    if (templateSettings !== confirmation.snapshot) {
      messageApi.warning(t('pages.xray.outbound.bulkDeleteStale'));
      setBulkConfirmation(null);
      return;
    }
    const targets = resolveTagTargets(confirmation.snapshot, confirmation.tags);
    if (!targets || targets.length === 0) {
      messageApi.warning(t('pages.xray.outbound.bulkDeleteStale'));
      setBulkConfirmation(null);
      setSelection(null);
      return;
    }
    setTemplateSettings((prev) => {
      if (prev !== confirmation.snapshot) return prev;
      const clone = JSON.parse(JSON.stringify(prev)) as XraySettingsValue;
      applyOutboundsDeletion(clone, targets, externalOutbounds);
      return clone;
    });
    setBulkConfirmation(null);
    setSelection(null);
  }
  function toggleOutbound(idx: number, enabled: boolean) {
    if (!templateSettings) return;
    const target = originalOutboundIndex(rowsRef.current, idx);
    const apply = () =>
      mutateKeepingSelection((tt) => {
        const outbound = tt.outbounds?.[target];
        if (!outbound) return;
        switchOutboundOn(outbound);
        if (!enabled) outbound.enabled = false;
      });
    if (enabled) {
      apply();
      return;
    }
    const impact = planOutboundDisable(
      templateSettings,
      target,
      externalOutbounds,
      masterRulesRef.current,
    );
    if (impact.last) {
      messageApi.warning(t('pages.xray.outbound.lastEnabled'));
      return;
    }
    const used =
      impact.rules.length + impact.masterRules + impact.balancers.length + impact.outbounds.length >
        0 || impact.nextDefault !== null;
    if (!used) {
      apply();
      return;
    }
    modal.confirm({
      title: t('pages.xray.outbound.disableTitle', {
        tag: outbounds[target]?.tag || outbounds[target]?.protocol,
      }),
      content: <OutboundDisableImpactList impact={impact} />,
      okText: t('pages.clients.disable'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: apply,
    });
  }
  function setFirst(idx: number) {
    const target = originalOutboundIndex(rowsRef.current, idx);
    mutateKeepingSelection((tt) => {
      if (!tt.outbounds) return;
      const [moved] = tt.outbounds.splice(target, 1);
      tt.outbounds.unshift(moved);
    });
  }
  function moveUp(idx: number) {
    if (idx <= 0) return;
    const target = originalOutboundIndex(rowsRef.current, idx);
    const prev = originalOutboundIndex(rowsRef.current, idx - 1);
    mutateKeepingSelection((tt) => {
      if (!tt.outbounds) return;
      [tt.outbounds[prev], tt.outbounds[target]] = [tt.outbounds[target], tt.outbounds[prev]];
    });
  }
  function moveDown(idx: number) {
    if (idx >= rowsRef.current.length - 1) return;
    const target = originalOutboundIndex(rowsRef.current, idx);
    const next = originalOutboundIndex(rowsRef.current, idx + 1);
    mutateKeepingSelection((tt) => {
      if (!tt.outbounds) return;
      [tt.outbounds[next], tt.outbounds[target]] = [tt.outbounds[target], tt.outbounds[next]];
    });
  }

  const [importOpen, setImportOpen] = useState(false);
  const [exportOpen, setExportOpen] = useState(false);
  const [exportContent, setExportContent] = useState('');

  function exportOutbounds() {
    setExportContent(JSON.stringify(outbounds, null, 2));
    setExportOpen(true);
  }

  function importOutbounds(value: string) {
    let parsed: unknown;
    try {
      parsed = JSON.parse(value);
    } catch {
      messageApi.error(t('pages.xray.importInvalidJson'));
      return;
    }
    const list = outboundsToImport(parsed);
    if (!list) {
      messageApi.error(t('pages.xray.importInvalidJson'));
      return;
    }
    const shared = sharedOutboundTag([...outbounds, ...list]);
    if (shared) {
      messageApi.error(`${t('pages.xray.outboundForm.tagDuplicate')}: ${shared}`);
      return;
    }
    mutate((tt) => {
      if (!Array.isArray(tt.outbounds)) tt.outbounds = [];
      tt.outbounds.push(...(list as never[]));
    });
    setImportOpen(false);
  }

  const reconnectOpenVPN = useCallback(
    (tag: string) => {
      modal.confirm({
        title: t('pages.xray.openvpnReconnect'),
        content: tag,
        onOk: async () => {
          const result = await HttpUtil.post('/panel/api/xray/reconnectOpenVPN', { tag });
          if (result?.success) onRefreshXrayData?.();
        },
      });
    },
    [modal, onRefreshXrayData, t],
  );

  function testOutbound(outbound: unknown, mode: string) {
    const surroundings = {
      template: runningOutbounds(outbounds, availability),
      subscribed: subscriptionOutbounds ?? [],
      dns: templateSettings?.dns,
    };
    if (!probeStartsWireguard(outbound, mode, surroundings)) {
      onTest(outbound, mode);
      return;
    }
    modal.confirm({
      title: t('pages.xray.outbound.testWireguardTitle', { tag: outboundTagValue(outbound) ?? '' }),
      content: t('pages.xray.outbound.testWireguardContent'),
      okText: t('check'),
      cancelText: t('cancel'),
      onOk: () => {
        onTest(outbound, mode);
      },
    });
  }
  const testOutboundAt = (index: number, mode: string) => testOutbound(outbounds[index], mode);

  function testAll() {
    const { wireguard } = testAllQueues(
      templateSettings,
      externalOutbounds ?? {},
      subscriptionOutbounds ?? [],
      testMode,
    );
    if (wireguard.length > 0) {
      messageApi.info({
        content: (
          <>
            {t('pages.xray.outbound.testAllSkipped')}
            <div dir="ltr">{wireguard.map((o) => outboundTagValue(o)).join(', ')}</div>
          </>
        ),
        duration: 8,
      });
    }
    onTestAll(testMode);
  }

  const columns = useOutboundColumns({
    testMode,
    rows,
    rowOffset: pageOffset,
    outboundsTraffic,
    outboundTestStates,
    openEdit,
    setFirst,
    moveUp,
    moveDown,
    confirmDelete,
    toggleOutbound,
    onResetTraffic,
    onTest: testOutboundAt,
    reconnectOpenVPN,
  });

  return (
    <>
      {modalContextHolder}
      {messageContextHolder}
      <Space orientation="vertical" size="middle" style={{ width: '100%' }}>
        <Row gutter={[12, 12]} align="middle" justify="space-between">
          <Col xs={24} sm={12}>
            <Space size="small" wrap>
              <Button
                type="primary"
                icon={<PlusOutlined aria-hidden />}
                aria-label={t('pages.xray.Outbounds')}
                onClick={() => openAdd()}
              >
                {!isMobile && t('pages.xray.Outbounds')}
              </Button>
              <Button icon={<CloudOutlined aria-hidden />} onClick={() => setSubManagerOpen(true)}>
                {t('pages.xray.outboundSub.manage')}
              </Button>
              {!isMobile && selectedRows.length > 0 && (
                <>
                  <Tag color="blue">
                    {t('pages.clients.selectedCount', { count: selectedRows.length })}
                  </Tag>
                  <Button danger icon={<DeleteOutlined aria-hidden />} onClick={confirmBulkDelete}>
                    {t('pages.xray.outbound.bulkDelete')}
                  </Button>
                </>
              )}
              <Dropdown
                trigger={['click']}
                menu={{
                  items: [
                    {
                      key: 'warp',
                      icon: <CloudOutlined aria-hidden />,
                      label: 'WARP',
                      onClick: onShowWarp,
                    },
                    {
                      key: 'nord',
                      icon: <ApiOutlined aria-hidden />,
                      label: 'NordVPN',
                      onClick: onShowNord,
                    },
                    {
                      key: 'openvpn',
                      icon: <ApiOutlined aria-hidden />,
                      label: t('pages.xray.openvpnImport.menu'),
                      disabled: !openvpnEnabled,
                      onClick: () => openAdd('openvpn'),
                    },
                    {
                      key: 'pia',
                      icon: <ApiOutlined aria-hidden />,
                      label: t('pages.xray.pia.menu'),
                      onClick: onShowPia,
                    },
                    { type: 'divider' },
                    {
                      key: 'import',
                      icon: <ImportOutlined aria-hidden />,
                      label: t('pages.xray.importOutbounds'),
                      onClick: () => setImportOpen(true),
                    },
                    {
                      key: 'export',
                      icon: <ExportOutlined aria-hidden />,
                      label: t('pages.xray.exportOutbounds'),
                      disabled: outbounds.length === 0,
                      onClick: exportOutbounds,
                    },
                  ],
                }}
              >
                <Button icon={<MoreOutlined aria-hidden />}>{t('more')}</Button>
              </Dropdown>
            </Space>
          </Col>
          <Col xs={24} sm={12} className="toolbar-right">
            <Space size="small" wrap>
              <Tooltip title={t('pages.xray.outbound.testModeTooltip')}>
                <Radio.Group
                  value={testMode}
                  onChange={(e) => setTestMode(e.target.value)}
                  buttonStyle="solid"
                >
                  <Radio.Button value="tcp">TCP</Radio.Button>
                  <Radio.Button value="http">HTTP</Radio.Button>
                  <Radio.Button value="real">{t('pages.xray.outbound.modeRealDelay')}</Radio.Button>
                </Radio.Group>
              </Tooltip>
              <Button
                type="primary"
                loading={testingAll}
                icon={<PlayCircleOutlined aria-hidden />}
                aria-label={t('pages.xray.outbound.testAll')}
                onClick={testAll}
              >
                {!isMobile && t('pages.xray.outbound.testAll')}
              </Button>
              <Popconfirm
                placement="topRight"
                okText={t('reset')}
                cancelText={t('cancel')}
                title={t('pages.inbounds.resetAllTrafficContent')}
                onConfirm={() => onResetTraffic('-alltags-')}
              >
                <Button
                  aria-label={t('pages.inbounds.resetTraffic')}
                  icon={<RetweetOutlined aria-hidden />}
                />
              </Popconfirm>
            </Space>
          </Col>
        </Row>

        {isMobile ? (
          <>
            <OutboundCardList
              rows={pageRows}
              rowOffset={pageOffset}
              testMode={testMode}
              outboundsTraffic={outboundsTraffic}
              outboundTestStates={outboundTestStates}
              setFirst={setFirst}
              openEdit={openEdit}
              onResetTraffic={onResetTraffic}
              confirmDelete={confirmDelete}
              toggleOutbound={toggleOutbound}
              onTest={testOutboundAt}
              reconnectOpenVPN={reconnectOpenVPN}
            />
            <Pagination {...pagination} size="small" />
          </>
        ) : (
          <Table
            columns={columns}
            dataSource={pageRows}
            rowKey={(r) => r.key}
            rowClassName={(r) => (r.lostVia !== undefined ? 'outbound-lost' : '')}
            rowSelection={{
              selectedRowKeys: selectedRows.map((r) => r.key),
              onChange: (_keys, picked) => {
                if (!templateSettings) return;
                const tags = new Set(
                  picked
                    .filter((row) => isSelectable(row) && row.tag)
                    .map((row) => row.tag as string),
                );
                setSelection(tags.size === 0 ? null : { template: templateSettings, tags });
              },
              getCheckboxProps: (r) => ({ disabled: !isSelectable(r) }),
            }}
            pagination={pagination}
            size="small"
            locale={{
              emptyText: (
                <div className="card-empty">
                  <ExportOutlined aria-hidden style={{ fontSize: 32, marginBottom: 8 }} />
                  <div>{t('noData')}</div>
                </div>
              ),
            }}
          />
        )}

        {!isMobile && (
          <Modal
            open={bulkConfirmation !== null}
            title={
              bulkConfirmation
                ? t('pages.xray.outbound.bulkDeleteTitle', { count: bulkConfirmation.tags.length })
                : ''
            }
            okText={t('delete')}
            okType="danger"
            cancelText={t('cancel')}
            okButtonProps={{ disabled: bulkStale }}
            onOk={applyBulkDelete}
            onCancel={() => setBulkConfirmation(null)}
            destroyOnHidden
          >
            {bulkStale && (
              <Alert
                type="warning"
                showIcon
                title={t('pages.xray.outbound.bulkDeleteStale')}
                style={{ marginBottom: 12 }}
              />
            )}
            {bulkConfirmation && <DeletionImpactList impact={bulkConfirmation.impact} />}
          </Modal>
        )}

        <OutboundFormModal
          open={modalOpen}
          outbound={editingOutbound}
          existingTags={existingTags}
          dialerProxyTags={dialerProxyTags}
          disabledTags={disabledTags}
          onClose={() => setModalOpen(false)}
          onConfirm={onConfirm}
          initialProtocol={initialProtocol}
          openvpnEnabled={openvpnEnabled}
        />
        <PromptModal
          open={importOpen}
          onClose={() => setImportOpen(false)}
          title={t('pages.xray.importOutbounds')}
          okText={t('pages.xray.importOutbounds')}
          type="textarea"
          json
          onConfirm={importOutbounds}
        />
        <TextModal
          open={exportOpen}
          onClose={() => setExportOpen(false)}
          title={t('pages.xray.exportOutbounds')}
          content={exportContent}
          fileName="outbounds.json"
          json
        />

        {/* Subscription outbounds (read-only, merged at runtime) */}
        {Array.isArray(subscriptionOutbounds) && subscriptionOutbounds.length > 0 && (
          <SubscriptionOutbounds
            subscriptionOutbounds={subscriptionOutbounds}
            availability={availability}
            outboundsTraffic={outboundsTraffic}
            outboundTestStates={outboundTestStates}
            testMode={testMode}
            isMobile={isMobile}
            onTest={testOutbound}
          />
        )}
      </Space>

      <OutboundSubscriptionsModal
        open={subManagerOpen}
        isMobile={isMobile}
        onClose={() => setSubManagerOpen(false)}
        onOutboundsChanged={onRefreshXrayData}
      />
    </>
  );
}
