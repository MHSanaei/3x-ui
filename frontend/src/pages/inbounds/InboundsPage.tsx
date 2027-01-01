import { lazy, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Card,
  Col,
  ConfigProvider,
  Layout,
  Modal,
  Result,
  Row,
  Spin,
  Statistic,
  message,
} from 'antd';

import { subscriptionUrl } from '@/lib/clients/subscription-url';
import { setMessageInstance } from '@/utils/messageBus';
import {
  ArrowUpOutlined,
  ArrowDownOutlined,
  PieChartOutlined,
  BarsOutlined,
} from '@ant-design/icons';

import { HttpUtil, Msg, SizeFormatter, RandomUtil } from '@/utils';
import { buildClonePayload } from '@/lib/xray/inbound-clone';
import { NODE_ELIGIBLE_PROTOCOLS } from '@/lib/xray/node-protocols';
import {
  genAmneziaWGConfigs,
  genAmneziaWGLinks,
  genWireguardConfigs,
  genWireguardLinks,
  preferPublicHost,
  type GenTunnelFanoutInput,
} from '@/lib/xray/inbound-link';
import { inboundFromDb } from '@/lib/xray/inbound-from-db';
import { Protocols } from '@/schemas/primitives';
import { coerceInboundJsonField, type DBInbound } from '@/models/dbinbound';
import { useTheme } from '@/hooks/useTheme';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { useSpeedFormatter } from '@/hooks/useSpeedUnit';
import { useWebSocket } from '@/hooks/useWebSocket';
import { fetchInboundDetail } from '@/api/inboundInfo';
import { fetchInboundLinks } from '@/api/shareLinks';
import { useNodesQuery } from '@/api/queries/useNodesQuery';
import { useHostsQuery } from '@/api/queries/useHostsQuery';
import { hostLinksClosed, withHostEndpoints } from '@/lib/hosts/host-link';
import AppSidebar from '@/layouts/AppSidebar';
const TextModal = lazy(() => import('@/components/feedback/TextModal'));
import type { TextModalTab } from '@/components/feedback/TextModal';
const PromptModal = lazy(() => import('@/components/feedback/PromptModal'));

import { useInbounds } from './useInbounds';
import { summaryTableState } from './summaryQuery';
import { fetchInboundPeerEndpoints } from './info/peerPages';
import { InboundList } from './list';
import type { GeneralAction, RowAction } from './list/types';
import HeldInboundsNotice from './HeldInboundsNotice';
import { LazyMount } from '@/components/utility';
const InboundFormModal = lazy(() => import('./form/InboundFormModal'));
const CloneInboundModal = lazy(() => import('./CloneInboundModal'));
const MoveInboundModal = lazy(() => import('./MoveInboundModal'));
const InboundInfoModal = lazy(() => import('./info/PagedInboundInfoModal'));
const AttachClientsModal = lazy(() => import('./clients/AttachClientsModal'));
const AttachExistingClientsModal = lazy(() => import('./clients/AttachExistingClientsModal'));
const DetachClientsModal = lazy(() => import('./clients/DetachClientsModal'));
const AddClientsToGroupModal = lazy(() => import('./clients/AddClientsToGroupModal'));

const subscriptionExportBatchSize = 4;

export default function InboundsPage({ summaryMode = false }: { summaryMode?: boolean }) {
  const generation = useRef(0);
  const [viewGeneration, setViewGeneration] = useState(0);
  const resetView = useCallback(() => {
    setViewGeneration(++generation.current);
  }, []);
  const inbounds = useInbounds(summaryMode, resetView);
  const isCurrentView = useCallback(() => generation.current === viewGeneration, [viewGeneration]);
  useWebSocket({
    traffic: inbounds.applyTrafficEvent,
    client_stats: inbounds.applyClientStatsEvent,
  });

  // Discard selections and dialogs with the read model. Inbound IDs can be reused.
  return (
    <InboundsPageView
      key={viewGeneration}
      summaryMode={summaryMode}
      inbounds={inbounds}
      isCurrentView={isCurrentView}
    />
  );
}

function InboundsPageView({
  summaryMode,
  inbounds,
  isCurrentView,
}: {
  summaryMode: boolean;
  inbounds: ReturnType<typeof useInbounds>;
  isCurrentView: () => boolean;
}) {
  const { t } = useTranslation();
  const { isDark, isUltra, antdThemeConfig } = useTheme();
  const { isMobile } = useMediaQuery();
  const formatSpeed = useSpeedFormatter();

  const {
    fetched,
    fetchError,
    refreshError,
    retryList,
    defaultsReady,
    defaultsError,
    retryDefaults,
    dbInbounds,
    clientCount,
    clientCountsPending,
    onlineAttributionError,
    retryingOnlineAttribution,
    retryOnlineAttribution,
    lastOnlineMap,
    inboundSpeed,
    totals,
    expireDiff,
    trafficDiff,
    pageSize,
    subSettings,
    tgBotEnable,
    ipLimitEnable,
    refresh,
    hydrateInbound,
    loadLastOnline,
  } = inbounds;

  const [modal, modalContextHolder] = Modal.useModal();
  const [messageApi, messageContextHolder] = message.useMessage();
  useEffect(() => {
    setMessageInstance(messageApi);
  }, [messageApi]);

  const {
    nodes: nodesList,
    fetched: nodesFetched,
    loading: nodesLoading,
    fetchError: nodesError,
    refetch: refetchNodes,
  } = useNodesQuery();
  const [moveTarget, setMoveTarget] = useState<DBInbound | null>(null);
  const {
    hosts,
    fetched: hostsFetched,
    loading: hostsLoading,
    fetchError: hostsFetchError,
    refreshError: hostsRefreshError,
    refetch: refetchHosts,
  } = useHostsQuery();
  const hostsError = hostsFetchError || hostsRefreshError;
  const hostsReady = hostsFetched && !hostsLoading && !hostsError;
  const nodesReady = nodesFetched && !nodesLoading && !nodesError;
  const tableState = summaryTableState(fetched && !fetchError, !fetched, !!fetchError);
  const nodesById = useMemo(() => {
    const map = new Map<number, ReturnType<typeof useNodesQuery>['nodes'][number]>();
    for (const n of nodesList || []) map.set(n.id, n);
    return map;
  }, [nodesList]);

  const hasActiveNode = useMemo(
    () => (nodesList || []).some((n) => n.enable && n.status === 'online'),
    [nodesList],
  );
  const hasNodeAttachedInbound = useMemo(
    () => (dbInbounds || []).some((ib) => ib?.nodeId != null),
    [dbInbounds],
  );
  const showNodeInfo = hasNodeAttachedInbound || hasActiveNode;

  // Ports already bound per clone target (0 = local panel, matching the
  // clients page node-filter sentinel), for the clone dialog's client-side
  // conflict pre-check.
  const clonePortsInUse = useMemo(() => {
    const map = new Map<number, Set<number>>();
    for (const ib of dbInbounds || []) {
      const key = ib.nodeId ?? 0;
      const ports = map.get(key) ?? new Set<number>();
      ports.add(ib.port);
      map.set(key, ports);
    }
    return map;
  }, [dbInbounds]);

  const [formOpen, setFormOpen] = useState(false);
  const [formMode, setFormMode] = useState<'add' | 'edit'>('add');
  const [formDbInbound, setFormDbInbound] = useState<DBInbound | null>(null);

  const [infoTarget, setInfoTarget] = useState<{
    inbound: DBInbound;
    projectInbound: (detail: DBInbound) => DBInbound;
  } | null>(null);

  const [attachOpen, setAttachOpen] = useState(false);
  const [attachSource, setAttachSource] = useState<DBInbound | null>(null);
  const [attachExistingOpen, setAttachExistingOpen] = useState(false);
  const [attachExistingTarget, setAttachExistingTarget] = useState<DBInbound | null>(null);
  const [detachOpen, setDetachOpen] = useState(false);
  const [detachSource, setDetachSource] = useState<DBInbound | null>(null);

  const [groupOpen, setGroupOpen] = useState(false);
  const [groupSourceID, setGroupSourceID] = useState<number | null>(null);

  const [cloneOpen, setCloneOpen] = useState(false);
  const [cloneSource, setCloneSource] = useState<DBInbound | null>(null);

  const [textOpen, setTextOpen] = useState(false);
  const [textTitle, setTextTitle] = useState('');
  const [textContent, setTextContent] = useState('');
  const [textFileName, setTextFileName] = useState('');
  const [textJson, setTextJson] = useState(false);
  const [textTabs, setTextTabs] = useState<TextModalTab[] | undefined>(undefined);

  const [promptOpen, setPromptOpen] = useState(false);
  const [promptTitle, setPromptTitle] = useState('');
  const [promptOkText, setPromptOkText] = useState('OK');
  const [promptType, setPromptType] = useState<'textarea' | 'input'>('textarea');
  const [promptInitial, setPromptInitial] = useState('');
  const [promptJson, setPromptJson] = useState(false);
  const [promptLoading, setPromptLoading] = useState(false);
  const [promptHandler, setPromptHandler] = useState<
    ((value: string) => Promise<boolean | void> | boolean | void) | null
  >(null);

  const hostOverrideFor = useCallback(
    (dbInbound: DBInbound | null) => {
      if (!dbInbound || dbInbound.nodeId == null) return '';
      return nodesById.get(dbInbound.nodeId)?.address || '';
    },
    [nodesById],
  );

  const infoNodeAddress = useMemo(
    () => hostOverrideFor(infoTarget?.inbound ?? null),
    [infoTarget, hostOverrideFor],
  );

  const openText = useCallback(
    (opts: {
      title: string;
      content: string;
      fileName?: string;
      json?: boolean;
      tabs?: TextModalTab[];
    }) => {
      setTextTitle(opts.title);
      setTextContent(opts.content);
      setTextFileName(opts.fileName || '');
      setTextJson(opts.json || false);
      setTextTabs(opts.tabs);
      setTextOpen(true);
    },
    [],
  );

  const openPrompt = useCallback(
    (opts: {
      title: string;
      okText?: string;
      type?: 'textarea' | 'input';
      value?: string;
      json?: boolean;
      confirm: (value: string) => Promise<boolean | void> | boolean | void;
    }) => {
      setPromptTitle(opts.title);
      setPromptOkText(opts.okText || t('confirm'));
      setPromptType(opts.type || 'textarea');
      setPromptInitial(opts.value || '');
      setPromptJson(opts.json || false);
      setPromptHandler(() => opts.confirm);
      setPromptOpen(true);
    },
    [t],
  );

  const onPromptConfirm = useCallback(
    async (value: string) => {
      if (!promptHandler) {
        setPromptOpen(false);
        return;
      }
      setPromptLoading(true);
      try {
        const ok = await promptHandler(value);
        if (ok !== false) setPromptOpen(false);
      } finally {
        setPromptLoading(false);
      }
    },
    [promptHandler],
  );

  const projectChildThroughMaster = useCallback(
    (child: DBInbound, master: DBInbound): DBInbound => {
      const projected = JSON.parse(JSON.stringify(child)) as DBInbound;
      projected.listen = master.listen;
      projected.port = master.port;
      const masterStream = coerceInboundJsonField(master.streamSettings) as Record<string, unknown>;
      const childStream = {
        ...(coerceInboundJsonField(child.streamSettings) as Record<string, unknown>),
      };
      childStream.security = masterStream.security;
      childStream.tlsSettings = masterStream.tlsSettings;
      childStream.realitySettings = masterStream.realitySettings;
      childStream.externalProxy = masterStream.externalProxy;
      projected.streamSettings = JSON.stringify(childStream);
      const Ctor = child.constructor as new (data: DBInbound) => DBInbound;
      return new Ctor(projected);
    },
    [],
  );

  const resolveFallbackMaster = useCallback(
    async (dbInbound: DBInbound): Promise<DBInbound | null> => {
      const parent = dbInbound?.fallbackParent;
      if (parent?.masterId) return fetchInboundDetail(parent.masterId, { silent: true });
      if (!dbInbound?.listen?.startsWith?.('@')) return null;
      if (summaryMode) {
        const masterId = dbInbound.legacyFallbackMasterId;
        return masterId ? fetchInboundDetail(masterId, { silent: true }) : null;
      }
      for (const candidate of dbInbounds) {
        if (candidate.id === dbInbound.id) continue;
        if ((candidate.nodeId ?? 0) !== (dbInbound.nodeId ?? 0)) continue;
        if (!['trojan', 'vless'].includes(candidate.protocol)) continue;
        const candStream = coerceInboundJsonField(candidate.streamSettings) as { network?: string };
        if (candStream.network !== 'tcp') continue;
        const { fallbacks } = coerceInboundJsonField(candidate.settings);
        if (
          Array.isArray(fallbacks) &&
          fallbacks.some((fallback) => fallback?.dest === dbInbound.listen)
        )
          return candidate;
      }
      return null;
    },
    [dbInbounds, summaryMode],
  );

  const exportInboundLinks = useCallback(
    async (dbInbound: DBInbound, superseded: () => boolean) => {
      const title = t('pages.inbounds.exportLinksTitle');
      const fileName = dbInbound.remark || 'inbound';
      const isAmneziaWG = dbInbound.protocol === Protocols.AMNEZIAWG;
      if (!dbInbound.isWireguard && !isAmneziaWG) {
        let links: string[];
        try {
          links = await fetchInboundLinks(dbInbound.id);
        } catch (error) {
          const reason = error instanceof Error ? error.message : '';
          HttpUtil._handleMsg(new Msg(false, reason || t('somethingWentWrong')));
          return;
        }
        if (!superseded()) openText({ title, content: links.join('\r\n'), fileName });
        return;
      }
      const hostOverride = hostOverrideFor(dbInbound);
      const fallbackHostname = preferPublicHost(window.location.hostname, subSettings.publicHost);
      const baseInbound = inboundFromDb(dbInbound);
      if (hostLinksClosed(baseInbound, dbInbound.id, hosts)) {
        openText({ title, content: '', fileName });
        return;
      }
      let peerEndpoints: GenTunnelFanoutInput['peerEndpoints'];
      const { clients } = coerceInboundJsonField(dbInbound.settings);
      if (Array.isArray(clients) && clients.length > 0) {
        try {
          peerEndpoints = await fetchInboundPeerEndpoints(dbInbound.id);
        } catch {
          HttpUtil._handleMsg(new Msg(false, t('somethingWentWrong')));
          return;
        }
        if (superseded()) return;
      }
      const genInput = {
        inbound: withHostEndpoints(
          baseInbound,
          dbInbound.id,
          hosts,
          hostOverride,
          fallbackHostname,
        ),
        remark: dbInbound.remark,
        hostOverride,
        fallbackHostname,
        peerEndpoints,
      };
      const content = isAmneziaWG ? genAmneziaWGConfigs(genInput) : genWireguardConfigs(genInput);
      const tabs: TextModalTab[] = [
        { key: 'config', label: t('pages.clients.config'), content },
        {
          key: 'links',
          label: t('pages.clients.tabLinks'),
          content: isAmneziaWG ? genAmneziaWGLinks(genInput) : genWireguardLinks(genInput),
        },
      ];
      openText({ title, content, fileName, tabs });
    },
    [hostOverrideFor, hosts, subSettings.publicHost, openText, t],
  );

  const exportInboundClipboard = useCallback(
    (dbInbound: DBInbound) => {
      openText({
        title: t('pages.inbounds.inboundJsonTitle'),
        content: JSON.stringify(dbInbound, null, 2),
        json: true,
      });
    },
    [openText, t],
  );

  const exportInboundSubs = useCallback(
    (dbInbound: DBInbound) => {
      const settings = coerceInboundJsonField(dbInbound.settings) as {
        clients?: { subId?: string }[];
      };
      const clients = settings.clients || [];
      const subLinks: string[] = [];
      for (const c of clients) {
        if (c.subId && subSettings.subURI) {
          subLinks.push(subscriptionUrl(subSettings.subURI, c.subId));
        }
      }
      openText({
        title: t('pages.inbounds.exportSubsTitle'),
        content: [...new Set(subLinks)].join('\n'),
        fileName: `${dbInbound.remark || 'inbound'}-Subs`,
      });
    },
    [subSettings, openText, t],
  );

  const exportAllLinks = useCallback(async () => {
    const msg = await HttpUtil.get('/panel/api/inbounds/allLinks');
    const links = msg?.success && Array.isArray(msg.obj) ? (msg.obj as string[]) : [];
    openText({
      title: t('pages.inbounds.exportAllLinksTitle'),
      content: links.join('\r\n'),
      fileName: t('pages.inbounds.exportAllLinksFileName'),
    });
  }, [openText, t]);

  const exportingAllSubs = useRef(false);
  const exportAllSubs = useCallback(async () => {
    if (exportingAllSubs.current) return;
    exportingAllSubs.current = true;
    try {
      const links = new Set<string>();
      for (let start = 0; start < dbInbounds.length; start += subscriptionExportBatchSize) {
        const batch = dbInbounds.slice(start, start + subscriptionExportBatchSize);
        const details = await Promise.allSettled(
          batch.map((row) => fetchInboundDetail(row.id, { silent: true })),
        );
        for (const [index, result] of details.entries()) {
          if (result.status === 'rejected') {
            const row = batch[index];
            const reason = result.reason instanceof Error && result.reason.message;
            messageApi.error(
              [
                t('pages.inbounds.exportAllSubsTitle'),
                row?.remark || '#' + row?.id,
                reason || t('somethingWentWrong'),
              ].join(' - '),
            );
            return;
          }
          const { clients } = coerceInboundJsonField(result.value.settings);
          if (!Array.isArray(clients)) continue;
          for (const client of clients) {
            if (typeof client?.subId === 'string' && client.subId && subSettings.subURI)
              links.add(subscriptionUrl(subSettings.subURI, client.subId));
          }
        }
      }
      openText({
        title: t('pages.inbounds.exportAllSubsTitle'),
        content: [...links].join('\r\n'),
        fileName: t('pages.inbounds.exportAllSubsFileName'),
      });
    } finally {
      exportingAllSubs.current = false;
    }
  }, [dbInbounds, subSettings.subURI, openText, messageApi, t]);

  const importInbound = useCallback(() => {
    openPrompt({
      title: t('pages.inbounds.importInbound'),
      okText: t('pages.inbounds.import'),
      type: 'textarea',
      value: '',
      json: true,
      confirm: async (value) => {
        const msg = await HttpUtil.post('/panel/api/inbounds/import', { data: value });
        if (msg?.success) {
          await refresh();
          return true;
        }
        return false;
      },
    });
  }, [openPrompt, refresh, t]);

  // An inbound still loading for one action must not open its dialog over that of a later click.
  const rowRequest = useRef(0);
  const onAddInbound = useCallback(() => {
    rowRequest.current += 1;
    setFormMode('add');
    setFormDbInbound(null);
    setFormOpen(true);
  }, []);

  const openEdit = useCallback((dbInbound: DBInbound) => {
    setFormMode('edit');
    setFormDbInbound(dbInbound);
    setFormOpen(true);
  }, []);

  const confirmDelete = useCallback(
    (dbInbound: DBInbound) => {
      modal.confirm({
        title: t('pages.inbounds.deleteConfirmTitle', { remark: dbInbound.remark }),
        content: t('pages.inbounds.deleteConfirmContent'),
        okText: t('delete'),
        okType: 'danger',
        cancelText: t('cancel'),
        onOk: async () => {
          if (!isCurrentView()) return;
          const msg = await HttpUtil.post(`/panel/api/inbounds/del/${dbInbound.id}`);
          if (msg?.success) await refresh();
        },
      });
    },
    [isCurrentView, modal, refresh, t],
  );

  const confirmBulkDelete = useCallback(
    (ids: number[]) =>
      new Promise<boolean>((resolve) => {
        if (!isCurrentView() || ids.length === 0) {
          resolve(false);
          return;
        }
        modal.confirm({
          title: t('pages.inbounds.bulkDeleteConfirmTitle', { count: ids.length }),
          content: t('pages.inbounds.bulkDeleteConfirmContent'),
          okText: t('delete'),
          okType: 'danger',
          cancelText: t('cancel'),
          onOk: async () => {
            if (!isCurrentView()) {
              resolve(false);
              return;
            }
            const msg = await HttpUtil.post(
              '/panel/api/inbounds/bulkDel',
              { ids },
              { headers: { 'Content-Type': 'application/json' } },
            );
            const obj = (msg?.obj ?? {}) as {
              deleted?: number;
              skipped?: { id: number; reason: string }[];
            };
            const ok = obj.deleted ?? 0;
            const skipped = obj.skipped ?? [];
            if (msg?.success && skipped.length === 0) {
              messageApi.success(t('pages.inbounds.toasts.bulkDeleted', { count: ok }));
            } else {
              const firstError = skipped[0]?.reason ?? msg?.msg ?? '';
              const base = t('pages.inbounds.toasts.bulkDeletedMixed', {
                ok,
                failed: skipped.length,
              });
              messageApi.warning(firstError ? `${base} — ${firstError}` : base);
            }
            await refresh();
            resolve(true);
          },
          onCancel: () => resolve(false),
        });
      }),
    [isCurrentView, modal, refresh, t, messageApi],
  );

  const confirmResetTraffic = useCallback(
    (dbInbound: DBInbound) => {
      modal.confirm({
        title: t('pages.inbounds.resetConfirmTitle', { remark: dbInbound.remark }),
        content: t('pages.inbounds.resetConfirmContent'),
        okText: t('reset'),
        cancelText: t('cancel'),
        onOk: async () => {
          if (!isCurrentView()) return;
          const msg = await HttpUtil.post(`/panel/api/inbounds/${dbInbound.id}/resetTraffic`);
          if (msg?.success) await refresh();
        },
      });
    },
    [isCurrentView, modal, refresh, t],
  );

  const confirmDelAllClients = useCallback(
    (dbInbound: DBInbound) => {
      const count = clientCount[dbInbound.id]?.clients;
      if (count === undefined || count === 0) return;
      modal.confirm({
        title: t('pages.inbounds.delAllClientsConfirmTitle', { remark: dbInbound.remark, count }),
        content: t('pages.inbounds.delAllClientsConfirmContent'),
        okText: t('delete'),
        okType: 'danger',
        cancelText: t('cancel'),
        onOk: async () => {
          if (!isCurrentView()) return;
          const msg = await HttpUtil.post(`/panel/api/inbounds/${dbInbound.id}/delAllClients`);
          if (msg?.success) await refresh();
        },
      });
    },
    [isCurrentView, modal, refresh, t, clientCount],
  );

  const confirmClone = useCallback(
    (dbInbound: DBInbound) => {
      // Node-eligible protocol with at least one deployable node → open the
      // target picker; anything else keeps the original one-click local clone.
      if (
        NODE_ELIGIBLE_PROTOCOLS[dbInbound.protocol] &&
        (nodesList || []).some((n) => n.enable && n.status === 'online')
      ) {
        setCloneSource(dbInbound);
        setCloneOpen(true);
        return;
      }
      modal.confirm({
        title: t('pages.inbounds.cloneConfirmTitle', { remark: dbInbound.remark }),
        content: t('pages.inbounds.cloneConfirmContent'),
        okText: t('pages.inbounds.clone'),
        cancelText: t('cancel'),
        onOk: async () => {
          if (!isCurrentView()) return;
          const msg = await HttpUtil.post(
            '/panel/api/inbounds/add',
            buildClonePayload(dbInbound, RandomUtil.randomInteger(10000, 60000), null),
          );
          if (msg?.success) await refresh();
        },
      });
    },
    [isCurrentView, modal, nodesList, refresh, t],
  );

  const onGeneralAction = useCallback(
    (key: GeneralAction) => {
      switch (key) {
        case 'import':
          importInbound();
          break;
        case 'export':
          exportAllLinks();
          break;
        case 'subs':
          if (defaultsReady) void exportAllSubs();
          else messageApi.warning(defaultsError || t('loading'));
          break;
        case 'resetInbounds':
          modal.confirm({
            title: t('pages.inbounds.resetAllTrafficTitle'),
            okText: t('reset'),
            cancelText: t('cancel'),
            onOk: async () => {
              const msg = await HttpUtil.post('/panel/api/inbounds/resetAllTraffics');
              if (msg?.success) await refresh();
            },
          });
          break;
      }
    },
    [
      modal,
      importInbound,
      exportAllLinks,
      exportAllSubs,
      defaultsReady,
      defaultsError,
      refresh,
      messageApi,
      t,
    ],
  );

  const onRowAction = useCallback(
    async ({ key, dbInbound }: { key: RowAction; dbInbound: DBInbound }) => {
      if (!isCurrentView()) return;
      // The backend renders a non-tunnel export from the inbound id alone.
      const backendExport =
        key === 'export' && !dbInbound.isWireguard && dbInbound.protocol !== Protocols.AMNEZIAWG;
      const needsHosts = (key === 'export' && !backendExport) || key === 'showInfo';
      const needsNodes =
        (needsHosts && dbInbound.nodeId != null) ||
        (key === 'clone' && NODE_ELIGIBLE_PROTOCOLS[dbInbound.protocol]) ||
        key === 'move';
      if ((needsHosts || key === 'subs') && !defaultsReady) {
        messageApi.warning(defaultsError || t('loading'));
        return;
      }
      if ((needsHosts && !hostsReady) || (needsNodes && !nodesReady)) {
        messageApi.warning(
          (needsHosts && hostsError) || (needsNodes && nodesError) || t('loading'),
        );
        return;
      }
      const hydratingKeys: RowAction[] = [
        'edit',
        'export',
        'subs',
        'clipboard',
        'clone',
        'attachClients',
        'detachClients',
      ];
      let target = dbInbound;
      const request = ++rowRequest.current;
      const superseded = () => request !== rowRequest.current || !isCurrentView();
      if (hydratingKeys.includes(key) && !backendExport) {
        const hydrated = await hydrateInbound(dbInbound.id);
        if (!hydrated) return;
        target = hydrated;
      }
      let master: DBInbound | null = null;
      if (key === 'showInfo') {
        try {
          master = await resolveFallbackMaster(target);
        } catch {
          messageApi.error(t('somethingWentWrong'));
          return;
        }
      }
      if (superseded()) return;
      switch (key) {
        case 'edit':
          openEdit(target);
          break;
        case 'showInfo':
          if (summaryMode) loadLastOnline();
          setInfoTarget({
            inbound: target,
            projectInbound: (detail) => {
              detail.fallbackParent = target.fallbackParent;
              return master ? projectChildThroughMaster(detail, master) : detail;
            },
          });
          break;
        case 'export':
          await exportInboundLinks(target, superseded);
          break;
        case 'subs':
          exportInboundSubs(target);
          break;
        case 'clipboard':
          exportInboundClipboard(target);
          break;
        case 'delete':
          confirmDelete(target);
          break;
        case 'resetTraffic':
          confirmResetTraffic(target);
          break;
        case 'delAllClients':
          confirmDelAllClients(target);
          break;
        case 'attachClients':
          setAttachSource(target);
          setAttachOpen(true);
          break;
        case 'attachExisting':
          setAttachExistingTarget(target);
          setAttachExistingOpen(true);
          break;
        case 'detachClients':
          setDetachSource(target);
          setDetachOpen(true);
          break;
        case 'addToGroup':
          setGroupSourceID(target.id);
          setGroupOpen(true);
          break;
        case 'clone':
          confirmClone(target);
          break;
        case 'move':
          setMoveTarget(target);
          break;
      }
    },
    [
      isCurrentView,
      hydrateInbound,
      resolveFallbackMaster,
      projectChildThroughMaster,
      loadLastOnline,
      defaultsReady,
      defaultsError,
      hostsReady,
      hostsError,
      nodesReady,
      nodesError,
      summaryMode,
      t,
      openEdit,
      exportInboundLinks,
      exportInboundSubs,
      exportInboundClipboard,
      confirmDelete,
      confirmResetTraffic,
      confirmDelAllClients,
      confirmClone,
      messageApi,
    ],
  );

  const summaryStats = useMemo(() => {
    let activeCount = 0;
    let disabledCount = 0;
    let upSpeed = 0;
    let downSpeed = 0;
    for (const ib of dbInbounds) {
      if (ib.enable) activeCount += 1;
      else disabledCount += 1;
      const speed = inboundSpeed[ib.id];
      if (speed) {
        upSpeed += speed.up;
        downSpeed += speed.down;
      }
    }
    return { activeCount, disabledCount, upSpeed, downSpeed };
  }, [dbInbounds, inboundSpeed]);

  return (
    <ConfigProvider theme={antdThemeConfig}>
      {messageContextHolder}
      {modalContextHolder}
      <Layout className={`inbounds-page${isDark ? ' is-dark' : ''}${isUltra ? ' is-ultra' : ''}`}>
        <AppSidebar />

        <Layout className="content-shell">
          <Layout.Content id="content-layout" className="content-area">
            <Spin
              aria-live="off"
              spinning={tableState === 'loading'}
              delay={200}
              description={t('loading')}
              size="large"
            >
              {tableState === 'loading' ? (
                <div className="loading-spacer" />
              ) : tableState === 'error' ? (
                <Result
                  status="error"
                  title={t('somethingWentWrong')}
                  subTitle={fetchError}
                  extra={
                    <Button type="primary" onClick={() => void retryList({ cancelRefetch: false })}>
                      {t('refresh')}
                    </Button>
                  }
                />
              ) : (
                <Row gutter={[isMobile ? 8 : 16, 12]}>
                  {[
                    { label: t('menu.inbounds'), error: refreshError, retry: retryList },
                    { label: t('menu.settings'), error: defaultsError, retry: retryDefaults },
                    { label: t('menu.hosts'), error: hostsError, retry: refetchHosts },
                    { label: t('menu.nodes'), error: nodesError, retry: refetchNodes },
                  ].map(({ label, error, retry }) =>
                    error ? (
                      <Col key={label} span={24}>
                        <Alert
                          type="warning"
                          showIcon
                          title={label + ': ' + error}
                          action={
                            <Button
                              size="small"
                              onClick={() => void retry({ cancelRefetch: false })}
                            >
                              {t('refresh')}
                            </Button>
                          }
                        />
                      </Col>
                    ) : null,
                  )}
                  <Col span={24}>
                    <Card size="small" hoverable className="summary-card">
                      <Row gutter={[16, 12]}>
                        <Col xs={24} sm={12} md={6}>
                          <Statistic
                            title={t('pages.inbounds.totalDownUp')}
                            value={0}
                            formatter={() => (
                              <span className="summary-pair">
                                <span className="nowrap inbound-speed-up">
                                  <ArrowUpOutlined aria-hidden />{' '}
                                  {SizeFormatter.sizeFormat(totals.up)}
                                </span>
                                {' / '}
                                <span className="nowrap inbound-speed-down">
                                  <ArrowDownOutlined aria-hidden />{' '}
                                  {SizeFormatter.sizeFormat(totals.down)}
                                </span>
                              </span>
                            )}
                          />
                        </Col>
                        <Col xs={12} sm={12} md={4}>
                          <Statistic
                            title={t('pages.inbounds.totalUsage')}
                            value={SizeFormatter.sizeFormat(totals.up + totals.down)}
                            prefix={<PieChartOutlined aria-hidden />}
                          />
                        </Col>
                        <Col xs={24} sm={12} md={5}>
                          <Statistic
                            title={t('pages.inbounds.speed')}
                            value={0}
                            formatter={() =>
                              summaryStats.upSpeed > 0 || summaryStats.downSpeed > 0 ? (
                                <span className="summary-pair">
                                  <span className="nowrap inbound-speed-up">
                                    ↑ {formatSpeed(summaryStats.upSpeed)}
                                  </span>
                                  {' / '}
                                  <span className="nowrap inbound-speed-down">
                                    ↓ {formatSpeed(summaryStats.downSpeed)}
                                  </span>
                                </span>
                              ) : (
                                <span className="inbound-speed-idle">—</span>
                              )
                            }
                          />
                        </Col>
                        <Col xs={8} sm={4} md={3}>
                          <Statistic
                            title={t('pages.inbounds.inboundCount')}
                            value={String(dbInbounds.length)}
                            prefix={<BarsOutlined aria-hidden />}
                          />
                        </Col>
                        <Col xs={8} sm={4} md={3}>
                          <Statistic
                            title={t('subscription.active')}
                            value={String(summaryStats.activeCount)}
                            prefix={<span className="dot dot-green" />}
                          />
                        </Col>
                        <Col xs={8} sm={4} md={3}>
                          <Statistic
                            title={t('disabled')}
                            value={String(summaryStats.disabledCount)}
                            prefix={<span className="dot dot-gray" />}
                          />
                        </Col>
                      </Row>
                    </Card>
                  </Col>

                  {(onlineAttributionError || retryingOnlineAttribution) && (
                    <Col span={24}>
                      <Alert
                        type="warning"
                        title={`${t('online')} · ${t('somethingWentWrong')}`}
                        action={
                          <Button
                            size="small"
                            loading={retryingOnlineAttribution}
                            onClick={() => void retryOnlineAttribution()}
                          >
                            {t('refresh')}
                          </Button>
                        }
                        showIcon
                      />
                    </Col>
                  )}

                  {clientCountsPending && (
                    <Col span={24}>
                      <div role="status">
                        <Spin size="small" /> {t('clients')} · {t('loading')}
                      </div>
                    </Col>
                  )}

                  <HeldInboundsNotice />

                  <Col span={24} aria-busy={clientCountsPending}>
                    <InboundList
                      dbInbounds={dbInbounds}
                      clientCount={clientCount}
                      clientCountsPending={clientCountsPending}
                      inboundSpeed={inboundSpeed}
                      expireDiff={expireDiff}
                      trafficDiff={trafficDiff}
                      pageSize={pageSize}
                      isMobile={isMobile}
                      subEnable={subSettings.enable}
                      nodesById={nodesById}
                      hasActiveNode={showNodeInfo}
                      hosts={hosts}
                      onAddInbound={onAddInbound}
                      onGeneralAction={onGeneralAction}
                      onRowAction={({ key, dbInbound }) =>
                        onRowAction({ key, dbInbound: dbInbound as unknown as DBInbound })
                      }
                      onBulkDelete={confirmBulkDelete}
                    />
                  </Col>
                </Row>
              )}
            </Spin>
          </Layout.Content>
        </Layout>

        <LazyMount when={formOpen}>
          <InboundFormModal
            open={formOpen}
            onClose={() => setFormOpen(false)}
            onSaved={refresh}
            isCurrentView={isCurrentView}
            mode={formMode}
            dbInbound={formDbInbound}
            dbInbounds={dbInbounds}
            availableNodes={nodesList}
            availableNodesFetched={nodesReady}
          />
        </LazyMount>
        {infoTarget && (
          <LazyMount when>
            <InboundInfoModal
              open
              onClose={() => setInfoTarget(null)}
              key={infoTarget.inbound.id}
              inboundID={infoTarget.inbound.id}
              projectInbound={infoTarget.projectInbound}
              expireDiff={expireDiff}
              trafficDiff={trafficDiff}
              ipLimitEnable={ipLimitEnable}
              tgBotEnable={tgBotEnable}
              subSettings={subSettings}
              hosts={hosts}
              lastOnlineMap={lastOnlineMap}
              nodeAddress={infoNodeAddress}
            />
          </LazyMount>
        )}
        <LazyMount when={attachOpen}>
          <AttachClientsModal
            open={attachOpen}
            onClose={() => setAttachOpen(false)}
            onAttached={refresh}
            source={attachSource}
            dbInbounds={dbInbounds}
          />
        </LazyMount>
        <LazyMount when={attachExistingOpen}>
          <AttachExistingClientsModal
            open={attachExistingOpen}
            onClose={() => setAttachExistingOpen(false)}
            onAttached={refresh}
            target={attachExistingTarget}
          />
        </LazyMount>
        <LazyMount when={detachOpen}>
          <DetachClientsModal
            open={detachOpen}
            onClose={() => setDetachOpen(false)}
            onDetached={refresh}
            source={detachSource}
          />
        </LazyMount>
        {groupSourceID !== null && (
          <LazyMount when={groupOpen}>
            <AddClientsToGroupModal
              open={groupOpen}
              onClose={() => setGroupOpen(false)}
              onAdded={refresh}
              inboundId={groupSourceID}
              count={clientCount[groupSourceID]?.clients ?? 0}
            />
          </LazyMount>
        )}
        <LazyMount when={cloneOpen}>
          <CloneInboundModal
            open={cloneOpen}
            onClose={() => setCloneOpen(false)}
            onCloned={refresh}
            dbInbound={cloneSource}
            nodes={nodesList || []}
            portsInUse={clonePortsInUse}
          />
        </LazyMount>

        {moveTarget && (
          <LazyMount when>
            <MoveInboundModal
              record={moveTarget}
              nodes={nodesList}
              onMoved={refresh}
              onClose={() => setMoveTarget(null)}
            />
          </LazyMount>
        )}
        <LazyMount when={textOpen}>
          <TextModal
            open={textOpen}
            onClose={() => setTextOpen(false)}
            title={textTitle}
            content={textContent}
            fileName={textFileName}
            json={textJson}
            tabs={textTabs}
          />
        </LazyMount>
        <LazyMount when={promptOpen}>
          <PromptModal
            open={promptOpen}
            onClose={() => setPromptOpen(false)}
            title={promptTitle}
            okText={promptOkText}
            type={promptType}
            initialValue={promptInitial}
            loading={promptLoading}
            json={promptJson}
            onConfirm={onPromptConfirm}
          />
        </LazyMount>
      </Layout>
    </ConfigProvider>
  );
}
