import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useQuery } from '@tanstack/react-query';
import {
  Alert,
  Button,
  Col,
  ConfigProvider,
  Input,
  Layout,
  Modal,
  Radio,
  Result,
  Row,
  Space,
  Spin,
  Typography,
  message,
} from 'antd';
import { useTheme } from '@/hooks/useTheme';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { useNodeOverviewQuery } from '@/api/queries/useNodesQuery';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { useNodeMutations } from '@/api/queries/useNodeMutations';
import type { NodeUpdateChannelChoice } from '@/api/queries/useNodeMutations';
import AppSidebar from '@/layouts/AppSidebar';
import NodeList from './NodeList';
import NodeSummary from './NodeSummary';
import NodeFormModal from './NodeFormModal';
import SharedRoutingModal from './SharedRoutingModal';
import { setMessageInstance } from '@/utils/messageBus';
import { HttpUtil } from '@/utils';
import { detectPanelChannel, supportsExplicitUpdateChannel } from '@/lib/panel-version';
import type { PanelUpdateInfo } from '../index/PanelUpdateModal';

// Confirm-dialog body that preserves each node's installed channel by default
// while keeping explicit channel switching as a separate operator choice.
function UpdateChannelChoice({
  onChange,
}: {
  onChange: (choice: NodeUpdateChannelChoice) => void;
}) {
  const { t } = useTranslation();
  const [choice, setChoice] = useState<NodeUpdateChannelChoice>('preserve');
  return (
    <div>
      <p>{t('pages.nodes.updateConfirmContent')}</p>
      <Radio.Group
        value={choice}
        onChange={(e) => {
          const next = e.target.value as NodeUpdateChannelChoice;
          setChoice(next);
          onChange(next);
        }}
      >
        <Space orientation="vertical">
          <Radio value="preserve">{t('pages.nodes.updateChannelKeep')}</Radio>
          <Radio value="stable">{t('pages.nodes.updateChannelStable')}</Radio>
          <Radio value="dev">{t('pages.nodes.updateDevChannel')}</Radio>
        </Space>
      </Radio.Group>
      {choice === 'stable' && (
        <Alert
          type="warning"
          showIcon
          style={{ marginTop: 8 }}
          title={t('pages.nodes.updateStableChannelWarning')}
        />
      )}
      {choice === 'dev' && (
        <Alert
          type="info"
          showIcon
          style={{ marginTop: 8 }}
          title={t('pages.index.devChannelWarning')}
        />
      )}
    </div>
  );
}

export default function NodesPage() {
  const { t } = useTranslation();
  const { isDark, isUltra, antdThemeConfig } = useTheme();
  const { isMobile } = useMediaQuery();
  const [modal, modalContextHolder] = Modal.useModal();
  const [messageApi, messageContextHolder] = message.useMessage();
  useEffect(() => {
    setMessageInstance(messageApi);
  }, [messageApi]);

  const { nodes, fleet, nodesUpdatedAt, loading, fetched, fetchError, refreshError, refetch } =
    useNodeOverviewQuery();
  const {
    create,
    update,
    remove,
    setEnable,
    testConnection,
    fetchFingerprint,
    fetchInbounds,
    probe,
    updatePanels,
    restart,
  } = useNodeMutations();

  const { needStable, needDev } = useMemo(() => {
    let stable = false;
    let dev = false;
    for (const n of nodes) {
      if (
        n.transitive ||
        n.id <= 0 ||
        !n.enable ||
        n.status !== 'online' ||
        !supportsExplicitUpdateChannel(n.panelVersion)
      ) {
        continue;
      }
      const ch = detectPanelChannel(n.panelVersion);
      if (ch === 'stable') stable = true;
      else if (ch === 'dev') dev = true;
    }
    return { needStable: stable, needDev: dev };
  }, [nodes]);

  const { data: latestStableVersion = '' } = useQuery({
    queryKey: ['nodes', 'panelUpdateInfo', 'stable'],
    enabled: needStable,
    queryFn: async () => {
      const msg = await HttpUtil.get<PanelUpdateInfo>(
        '/panel/api/server/getPanelUpdateInfo?channel=stable',
      );
      if (!msg?.success || msg.obj?.channel !== 'stable') return '';
      return msg.obj.latestVersion || '';
    },
    staleTime: 5 * 60 * 1000,
  });

  const { data: latestDevVersion = '' } = useQuery({
    queryKey: ['nodes', 'panelUpdateInfo', 'dev'],
    enabled: needDev,
    queryFn: async () => {
      const msg = await HttpUtil.get<PanelUpdateInfo>(
        '/panel/api/server/getPanelUpdateInfo?channel=dev',
      );
      if (!msg?.success || msg.obj?.channel !== 'dev') return '';
      return msg.obj.latestVersion || '';
    },
    staleTime: 5 * 60 * 1000,
  });

  const latestVersions = useMemo(
    () => ({ stable: latestStableVersion, dev: latestDevVersion }),
    [latestStableVersion, latestDevVersion],
  );

  const [formOpen, setFormOpen] = useState(false);
  const [formMode, setFormMode] = useState<'add' | 'edit'>('add');
  const [formNode, setFormNode] = useState<NodeRecord | null>(null);
  const [selectedIds, setSelectedIds] = useState<number[]>([]);
  const [restartingIds, setRestartingIds] = useState<ReadonlySet<number>>(new Set());
  const restartLocks = useRef(new Set<number>());
  const [mtlsOpen, setMtlsOpen] = useState(false);
  const [routingOpen, setRoutingOpen] = useState(false);
  const [trustCa, setTrustCa] = useState('');
  const [copyingCa, setCopyingCa] = useState(false);
  const [savingTrustCa, setSavingTrustCa] = useState(false);

  const onCopyNodeCa = useCallback(async () => {
    setCopyingCa(true);
    try {
      const msg = await HttpUtil.post<{ caCert: string }>('/panel/api/nodes/mtls/ca');
      const ca = msg?.obj?.caCert;
      if (msg?.success && ca) {
        await navigator.clipboard.writeText(ca);
        messageApi.success(t('pages.nodes.mtls.caCopied'));
      } else {
        messageApi.error(msg?.msg || t('pages.nodes.mtls.caFailed'));
      }
    } catch {
      messageApi.error(t('pages.nodes.mtls.caFailed'));
    } finally {
      setCopyingCa(false);
    }
  }, [messageApi, t]);

  const onSaveTrustCa = useCallback(async () => {
    setSavingTrustCa(true);
    try {
      const msg = await HttpUtil.post('/panel/api/nodes/mtls/trustCA', { caCert: trustCa });
      if (msg?.success) {
        messageApi.success(t('pages.nodes.mtls.saved'));
        setMtlsOpen(false);
      } else {
        messageApi.error(msg?.msg || t('somethingWentWrong'));
      }
    } catch {
      messageApi.error(t('somethingWentWrong'));
    } finally {
      setSavingTrustCa(false);
    }
  }, [trustCa, messageApi, t]);

  const onAdd = useCallback(() => {
    setFormMode('add');
    setFormNode(null);
    setFormOpen(true);
  }, []);

  const onEdit = useCallback((node: NodeRecord) => {
    setFormMode('edit');
    setFormNode({ ...node });
    setFormOpen(true);
  }, []);

  const onSave = useCallback(
    async (payload: Partial<NodeRecord>) => {
      if (formMode === 'edit' && formNode?.id) {
        return update(formNode.id, payload);
      }
      return create(payload);
    },
    [formMode, formNode, update, create],
  );

  const onDelete = useCallback(
    (node: NodeRecord) => {
      modal.confirm({
        title: t('pages.nodes.deleteConfirmTitle', { name: node.name }),
        content: t('pages.nodes.deleteConfirmContent'),
        okText: t('delete'),
        okType: 'danger',
        cancelText: t('cancel'),
        onOk: async () => {
          const msg = await remove(node.id);
          if (msg?.success) messageApi.success(t('pages.nodes.toasts.deleted'));
        },
      });
    },
    [modal, t, remove, messageApi],
  );

  const onProbe = useCallback(
    async (node: NodeRecord) => {
      const msg = await probe(node.id);
      if (msg?.success && msg.obj) {
        if (msg.obj.status === 'online') {
          // Even if xray is in error/stop on the node we still reached its panel API.
          messageApi.success(t('pages.nodes.connectionOk', { ms: msg.obj.latencyMs }));
        } else {
          messageApi.error(msg.obj.error || t('pages.nodes.toasts.probeFailed'));
        }
      }
      // Refresh the list so the new xrayState / xrayError (if any) appears immediately in the row.
      refetch();
    },
    [probe, t, messageApi, refetch],
  );

  const onRestart = useCallback(
    (node: NodeRecord, target: 'xray' | 'panel') => {
      if (!node.enable || node.transitive || node.id <= 0 || restartLocks.current.has(node.id))
        return;
      restartLocks.current.add(node.id);
      const action = target === 'xray' ? 'restartXray' : 'restartPanel';
      let started = false;
      modal.confirm({
        title: t('pages.nodes.restartConfirmTitle', { name: node.name || String(node.id) }),
        content: t(`pages.nodes.${action}Content`),
        okText: t(`pages.nodes.${action}`),
        cancelText: t('cancel'),
        onCancel: () => {
          restartLocks.current.delete(node.id);
        },
        onOk: async () => {
          if (started) return;
          started = true;
          setRestartingIds((ids) => new Set(ids).add(node.id));
          try {
            const msg = await restart(node.id, target);
            if (msg?.success) {
              messageApi.success(
                t(
                  `pages.nodes.toasts.${target === 'xray' ? 'xrayRestarted' : 'panelRestartAccepted'}`,
                ),
              );
            } else {
              messageApi.error(msg?.msg || t('somethingWentWrong'));
            }
          } catch (error) {
            messageApi.error(error instanceof Error ? error.message : t('somethingWentWrong'));
          } finally {
            restartLocks.current.delete(node.id);
            setRestartingIds((ids) => {
              const next = new Set(ids);
              next.delete(node.id);
              return next;
            });
          }
        },
      });
    },
    [modal, t, restart, messageApi],
  );

  const onToggleEnable = useCallback(
    async (node: NodeRecord, next: boolean) => {
      await setEnable(node.id, next);
    },
    [setEnable],
  );

  const channelChoiceRef = useRef<NodeUpdateChannelChoice>('preserve');

  const runUpdate = useCallback(
    async (ids: number[], channel: NodeUpdateChannelChoice) => {
      const msg = await updatePanels(ids, channel);
      if (!msg?.success) {
        messageApi.error(msg?.msg || t('somethingWentWrong'));
        return;
      }
      const results = msg.obj ?? [];
      const ok = results.filter((r) => r.ok).length;
      const failed = results.length - ok;
      if (failed === 0) {
        messageApi.success(t('pages.nodes.toasts.updateStarted'));
      } else {
        const firstError = results.find((r) => !r.ok)?.error ?? '';
        const base = t('pages.nodes.toasts.updateResult', { ok, failed });
        messageApi.warning(firstError ? `${base} — ${firstError}` : base);
      }
      setSelectedIds([]);
    },
    [updatePanels, messageApi, t],
  );

  const onUpdateNode = useCallback(
    (node: NodeRecord) => {
      channelChoiceRef.current = 'preserve';
      modal.confirm({
        title: t('pages.nodes.updateConfirmTitle', { count: 1 }),
        content: (
          <UpdateChannelChoice
            onChange={(v) => {
              channelChoiceRef.current = v;
            }}
          />
        ),
        okText: t('update'),
        cancelText: t('cancel'),
        onOk: () => runUpdate([node.id], channelChoiceRef.current),
      });
    },
    [modal, t, runUpdate],
  );

  const onUpdateSelected = useCallback(() => {
    const eligible = nodes
      .filter(
        (n) =>
          selectedIds.includes(n.id) &&
          !n.transitive &&
          n.id > 0 &&
          n.enable &&
          n.status === 'online' &&
          supportsExplicitUpdateChannel(n.panelVersion),
      )
      .map((n) => n.id);
    if (eligible.length === 0) {
      messageApi.warning(t('pages.nodes.toasts.updateNoneEligible'));
      return;
    }
    channelChoiceRef.current = 'preserve';
    modal.confirm({
      title: t('pages.nodes.updateConfirmTitle', { count: eligible.length }),
      content: (
        <UpdateChannelChoice
          onChange={(v) => {
            channelChoiceRef.current = v;
          }}
        />
      ),
      okText: t('update'),
      cancelText: t('cancel'),
      onOk: () => runUpdate(eligible, channelChoiceRef.current),
    });
  }, [modal, t, nodes, selectedIds, runUpdate, messageApi]);

  const pageClass = useMemo(() => {
    const classes = ['nodes-page'];
    if (isDark) classes.push('is-dark');
    if (isUltra) classes.push('is-ultra');
    return classes.join(' ');
  }, [isDark, isUltra]);

  return (
    <ConfigProvider theme={antdThemeConfig}>
      {messageContextHolder}
      {modalContextHolder}
      <Layout className={pageClass}>
        <AppSidebar />

        <Layout className="content-shell">
          <Layout.Content id="content-layout" className="content-area">
            <Spin
              aria-live="off"
              spinning={!fetched}
              delay={200}
              description={t('loading')}
              size="large"
            >
              {!fetched ? (
                <div className="loading-spacer" />
              ) : fetchError ? (
                <Result
                  status="error"
                  title={t('somethingWentWrong')}
                  subTitle={fetchError}
                  extra={
                    <Button type="primary" loading={loading} onClick={() => refetch()}>
                      {t('refresh')}
                    </Button>
                  }
                />
              ) : (
                <>
                  {refreshError && <Alert type="warning" showIcon title={refreshError} />}
                  <Row gutter={[isMobile ? 8 : 16, isMobile ? 8 : 12]}>
                    <Col span={24}>
                      <NodeSummary nodes={nodes} fleet={fleet} nodesUpdatedAt={nodesUpdatedAt} />
                    </Col>
                    <Col span={24}>
                      <NodeList
                        nodes={nodes}
                        nodesUpdatedAt={nodesUpdatedAt}
                        loading={loading}
                        latestVersions={latestVersions}
                        selectedIds={selectedIds}
                        onSelectionChange={setSelectedIds}
                        onAdd={onAdd}
                        onMtls={() => setMtlsOpen(true)}
                        onRouting={() => setRoutingOpen(true)}
                        onEdit={onEdit}
                        onDelete={onDelete}
                        onProbe={onProbe}
                        onToggleEnable={onToggleEnable}
                        onUpdateNode={onUpdateNode}
                        onUpdateSelected={onUpdateSelected}
                        onRestart={onRestart}
                        restartingIds={restartingIds}
                      />
                    </Col>
                  </Row>
                </>
              )}
            </Spin>
          </Layout.Content>
        </Layout>

        {routingOpen && <SharedRoutingModal nodes={nodes} onClose={() => setRoutingOpen(false)} />}

        <NodeFormModal
          open={formOpen}
          mode={formMode}
          node={formNode}
          testConnection={testConnection}
          fetchFingerprint={fetchFingerprint}
          fetchInbounds={fetchInbounds}
          save={onSave}
          onOpenChange={setFormOpen}
        />

        <Modal
          open={mtlsOpen}
          title={t('pages.nodes.mtls.title')}
          footer={null}
          onCancel={() => setMtlsOpen(false)}
          destroyOnHidden
        >
          <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
            {t('pages.nodes.mtls.intro')}
          </Typography.Paragraph>
          <Button onClick={onCopyNodeCa} loading={copyingCa} style={{ marginBottom: 4 }}>
            {t('pages.nodes.mtls.copyCa')}
          </Button>
          <Typography.Paragraph type="secondary">
            {t('pages.nodes.mtls.copyCaHint')}
          </Typography.Paragraph>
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
          <Button type="primary" onClick={onSaveTrustCa} loading={savingTrustCa} block>
            {t('pages.nodes.mtls.save')}
          </Button>
        </Modal>
      </Layout>
    </ConfigProvider>
  );
}
