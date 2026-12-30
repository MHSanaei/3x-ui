import { lazy, memo, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { FocusEvent, ReactNode } from 'react';
import { useLocation, useSearchParams } from 'react-router';
import { useQuery } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import {
  Badge,
  Button,
  Card,
  Checkbox,
  Col,
  ConfigProvider,
  Dropdown,
  Input,
  Layout,
  Modal,
  Pagination,
  Popover,
  Result,
  Row,
  Select,
  Spin,
  Statistic,
  Switch,
  Table,
  Tag,
  Tooltip,
  Typography,
  message,
} from 'antd';
import type { ColumnsType, TableProps } from 'antd/es/table';
import {
  CalendarOutlined,
  CheckCircleOutlined,
  ClockCircleOutlined,
  DeleteOutlined,
  DisconnectOutlined,
  DownloadOutlined,
  CopyOutlined,
  EditOutlined,
  FilterOutlined,
  InfoCircleOutlined,
  LinkOutlined,
  MoreOutlined,
  PlusOutlined,
  QrcodeOutlined,
  RestOutlined,
  RetweetOutlined,
  SearchOutlined,
  SortAscendingOutlined,
  StopOutlined,
  TagsOutlined,
  TeamOutlined,
  UploadOutlined,
  UsergroupAddOutlined,
  UsergroupDeleteOutlined,
} from '@ant-design/icons';
import { activateOnKey } from '@/utils/a11y';

import { useTheme } from '@/hooks/useTheme';
import { delayedDaysLabel, delayedStartText } from '@/lib/clients/delayed-start';
import { formatInboundLabel } from '@/lib/inbounds/label';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { useWebSocket } from '@/hooks/useWebSocket';
import { useClients } from '@/hooks/useClients';
import { useNodesQuery } from '@/api/queries/useNodesQuery';
import { useHostsQuery } from '@/api/queries/useHostsQuery';
import { useDatepicker } from '@/hooks/useDatepicker';
import type {
  ClientRecord,
  InboundOption,
  ExternalLink,
  ExternalLinkInput,
} from '@/hooks/useClients';
import ClientTrafficCell from '@/components/clients/ClientTrafficCell';
import ClientSpeedTag, { isActiveSpeed } from '@/components/clients/ClientSpeedTag';
import ClientCardComment from '@/components/clients/ClientCardComment';
import AppSidebar from '@/layouts/AppSidebar';
import { HttpUtil, IntlUtil, SizeFormatter } from '@/utils';
import { oneMonthFrom } from '@/lib/clients/expiry';
import { setMessageInstance } from '@/utils/messageBus';
import { LazyMount } from '@/components/utility';
const ClientFormModal = lazy(() => import('./ClientFormModal'));
const ClientInfoModal = lazy(() => import('./ClientInfoModal'));
const ClientQrModal = lazy(() => import('./ClientQrModal'));
const ClientBulkAddModal = lazy(() => import('./ClientBulkAddModal'));
const ClientBulkAdjustModal = lazy(() => import('./ClientBulkAdjustModal'));
const FilterDrawer = lazy(() => import('./FilterDrawer'));
const SubLinksModal = lazy(() => import('./SubLinksModal'));
const BulkAddToGroupModal = lazy(() => import('./BulkAddToGroupModal'));
const BulkAttachInboundsModal = lazy(() => import('./BulkAttachInboundsModal'));
const BulkDetachInboundsModal = lazy(() => import('./BulkDetachInboundsModal'));
const TextModal = lazy(() => import('@/components/feedback/TextModal'));
const PromptModal = lazy(() => import('@/components/feedback/PromptModal'));
import { ClientInboundChips, ClientRowActions, ClientStatusSpeedCell } from './RowCells';
import type { ClientSpeedStore } from './RowCells';
import { isRowInfoClick } from './rowClick';
import ClientColumnPicker from './ClientColumnPicker';
import { clientColumnOptions, hideClientColumns, useHiddenClientColumns } from './columnVisibility';
import ResizableHeaderCell from './ResizableHeaderCell';
import {
  CLIENT_COLUMN_SIZING,
  layOutClientColumns,
  useClientColumnWidths,
} from './useColumnWidths';
import type { ClientColumnKey } from './useColumnWidths';
import { emptyFilters, activeFilterCount } from './filters';
import { useClientSelection } from './useClientSelection';
import type { ClientFilters } from './filters';
import './ClientsPage.css';

const FILTER_STATE_KEY = 'clientsFilterState';
const DISABLED_PAGE_SIZE = 200;
const DEFAULT_TABLE_PAGE_SIZE = 25;

// Memoised shell so WebSocket speed ticks on ClientsPage do not re-render every
// row and tooltip in the AntD Table when table props have not changed.
const ClientsDesktopTable = memo(function ClientsDesktopTable(props: TableProps<ClientRecord>) {
  return <Table<ClientRecord> {...props} />;
});

function UngroupIcon() {
  return (
    <span
      style={{
        position: 'relative',
        display: 'inline-flex',
        alignItems: 'center',
        justifyContent: 'center',
        width: '1em',
        height: '1em',
      }}
    >
      <TagsOutlined aria-hidden />
      <span
        aria-hidden="true"
        style={{
          position: 'absolute',
          inset: 0,
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'center',
          pointerEvents: 'none',
        }}
      >
        <span
          style={{
            display: 'block',
            width: '125%',
            height: '1.5px',
            background: 'currentColor',
            transform: 'rotate(-45deg)',
            borderRadius: '1px',
          }}
        />
      </span>
    </span>
  );
}

// The server sends exact counters but caps the email arrays behind them, so a
// panel with thousands of depleted clients neither ships nor renders them all.
// The trailing chip reports what the popover left out.
function ClientEmailList({ emails, total }: { emails: string[]; total: number }) {
  const hidden = total - emails.length;
  return (
    <div className="client-email-list">
      {emails.map((e) => (
        <div key={e}>{e}</div>
      ))}
      {hidden > 0 && <div className="client-email-more">+{hidden}</div>}
    </div>
  );
}

interface SummaryStatProps {
  title: string;
  value: number;
  prefix: ReactNode;
  emails?: string[];
  selected?: boolean;
  onSelect: () => void;
}

function SummaryStat({ title, value, prefix, emails, selected, onSelect }: SummaryStatProps) {
  const stat = (
    <div
      role="button"
      tabIndex={0}
      aria-pressed={selected}
      className={selected ? 'summary-stat selected' : 'summary-stat'}
      onClick={onSelect}
      onKeyDown={activateOnKey(onSelect)}
    >
      <Statistic title={title} value={String(value)} prefix={prefix} />
    </div>
  );
  if (!emails) return stat;
  return (
    <Popover
      title={title}
      open={value ? undefined : false}
      content={<ClientEmailList emails={emails} total={value} />}
    >
      {stat}
    </Popover>
  );
}

type Bucket = 'active' | 'deactive' | 'depleted' | 'expiring';

interface PersistedFilterState {
  searchKey: string;
  filters: ClientFilters;
  sort: string;
  // The page size resolved on the previous visit. Without it the first list
  // request has to wait for /setting/defaultSettings just to learn how many rows
  // to ask for, which serialises two round trips on every load.
  pageSize: number | null;
}

const INBOUND_PROTOCOL_COLORS: Record<string, string> = {
  vless: 'blue',
  vmess: 'geekblue',
  trojan: 'volcano',
  shadowsocks: 'magenta',
  hysteria: 'cyan',
  hysteria2: 'green',
  wireguard: 'gold',
  amneziawg: 'yellow',
  http: 'purple',
  mixed: 'lime',
  tunnel: 'orange',
  tuic: 'orange',
};
const INBOUND_CHIP_LIMIT = 1;
// A shared empty array keeps the memoised chip cell from seeing a fresh prop for
// every unattached client on every render.
const EMPTY_INBOUND_IDS: number[] = [];

function readFilterState(): PersistedFilterState {
  try {
    const raw = JSON.parse(localStorage.getItem(FILTER_STATE_KEY) || '{}');
    const fromRaw = (raw.filters ?? {}) as Partial<ClientFilters>;
    return {
      searchKey: typeof raw.searchKey === 'string' ? raw.searchKey : '',
      filters: {
        ...emptyFilters(),
        ...fromRaw,
        buckets: Array.isArray(fromRaw.buckets) ? fromRaw.buckets : [],
        protocols: Array.isArray(fromRaw.protocols) ? fromRaw.protocols : [],
        inboundIds: Array.isArray(fromRaw.inboundIds) ? fromRaw.inboundIds : [],
        nodeIds: Array.isArray(fromRaw.nodeIds) ? fromRaw.nodeIds : [],
        groups: Array.isArray(fromRaw.groups) ? fromRaw.groups : [],
      },
      sort: typeof raw.sort === 'string' ? raw.sort : '',
      pageSize: typeof raw.pageSize === 'number' && raw.pageSize > 0 ? raw.pageSize : null,
    };
  } catch {
    return { searchKey: '', filters: emptyFilters(), sort: '', pageSize: null };
  }
}

function gbToBytes(gb: number | undefined): number {
  if (!gb || gb <= 0) return 0;
  return Math.round(gb * 1024 * 1024 * 1024);
}

const SORT_OPTIONS: {
  value: string;
  column: string;
  order: 'ascend' | 'descend';
  labelKey: string;
}[] = [
  {
    value: 'createdAt:ascend',
    column: 'createdAt',
    order: 'ascend',
    labelKey: 'pages.clients.sortOldest',
  },
  {
    value: 'createdAt:descend',
    column: 'createdAt',
    order: 'descend',
    labelKey: 'pages.clients.sortNewest',
  },
  {
    value: 'updatedAt:descend',
    column: 'updatedAt',
    order: 'descend',
    labelKey: 'pages.clients.sortRecentlyUpdated',
  },
  {
    value: 'lastOnline:descend',
    column: 'lastOnline',
    order: 'descend',
    labelKey: 'pages.clients.sortRecentlyOnline',
  },
  {
    value: 'email:ascend',
    column: 'email',
    order: 'ascend',
    labelKey: 'pages.clients.sortEmailAZ',
  },
  {
    value: 'email:descend',
    column: 'email',
    order: 'descend',
    labelKey: 'pages.clients.sortEmailZA',
  },
  {
    value: 'traffic:descend',
    column: 'traffic',
    order: 'descend',
    labelKey: 'pages.clients.sortMostTraffic',
  },
  {
    value: 'remaining:descend',
    column: 'remaining',
    order: 'descend',
    labelKey: 'pages.clients.sortHighestRemaining',
  },
  {
    value: 'expiryTime:ascend',
    column: 'expiryTime',
    order: 'ascend',
    labelKey: 'pages.clients.sortExpiringSoonest',
  },
];

const DEFAULT_SORT = SORT_OPTIONS[0];

function sortValueFor(column: string | null, order: 'ascend' | 'descend' | null): string {
  if (!column || !order) return DEFAULT_SORT.value;
  return `${column}:${order}`;
}

export default function ClientsPage() {
  const { t } = useTranslation();
  const { isDark, isUltra, antdThemeConfig } = useTheme();
  const { datepicker } = useDatepicker();
  const { isMobile } = useMediaQuery();
  const [modal, modalContextHolder] = Modal.useModal();
  const [messageApi, messageContextHolder] = message.useMessage();
  useEffect(() => {
    setMessageInstance(messageApi);
  }, [messageApi]);

  const {
    clients,
    total,
    filtered,
    summary,
    allGroups,
    setQuery,
    inbounds,
    onlines,
    transitioning,
    fetched,
    fetchError,
    subSettings,
    tgBotEnable,
    expireDiff,
    trafficDiff,
    pageSize,
    settingsReady,
    create,
    update,
    remove,
    bulkDelete,
    bulkAdjust,
    bulkEnable,
    bulkDisable,
    bulkAddToGroup,
    bulkRemoveFromGroup,
    attach,
    setExternalLinks,
    setWhitelistProfiles,
    bulkAttach,
    detach,
    bulkDetach,
    resetTraffic,
    resetAllTraffics,
    delDepleted,
    delOrphans,
    exportClients,
    importClients,
    setEnable,
    clientSpeed,
    applyTrafficEvent,
    applyClientStatsEvent,
    refresh,
    hydrate,
  } = useClients();

  useWebSocket({
    traffic: applyTrafficEvent,
    client_stats: applyClientStatsEvent,
  });

  // Node list for the Nodes filter; the section only renders when the panel
  // actually manages nodes (#4997).
  const { nodes } = useNodesQuery();
  // Tunnel configs advertise these Hosts, so an empty list must mean "no hosts"
  // and not "not loaded yet" — the page gate waits for it.
  const {
    hosts,
    fetched: hostsFetched,
    fetchError: hostsFetchError,
    refetch: refetchHosts,
  } = useHostsQuery();
  const hostsError = hosts.length > 0 ? '' : hostsFetchError;

  const [togglingEmail, setTogglingEmail] = useState<string | null>(null);
  const [whitelistSavingEmail, setWhitelistSavingEmail] = useState<string | null>(null);
  const { data: whitelistProfiles = [] } = useQuery({
    queryKey: ['clients', 'whitelistProfiles'],
    queryFn: async () => {
      const msg = await HttpUtil.get<{ id: number }[]>(
        '/panel/api/clients/whitelistProfiles',
        undefined,
        { silent: true },
      );
      return msg?.success && Array.isArray(msg.obj) ? msg.obj : [];
    },
    staleTime: 5 * 60_000,
  });
  const whitelistProfileIds = useMemo(
    () => whitelistProfiles.map((profile) => profile.id),
    [whitelistProfiles],
  );
  const [formOpen, setFormOpen] = useState(false);
  const formIntent = useRef({ latest: 0, active: 0 });
  const [formSession, setFormSession] = useState<{
    id: number;
    mode: 'add' | 'edit';
    client: ClientRecord | null;
    cloneOf?: ClientRecord;
    attachedIds?: number[];
    externalLinks?: ExternalLink[];
    whitelistProfileIds?: number[];
    tunnelAllowedIPs?: Record<number, string>;
  }>({ id: 0, mode: 'add', client: null });
  const [infoOpen, setInfoOpen] = useState(false);
  const [infoClient, setInfoClient] = useState<ClientRecord | null>(null);
  const [qrOpen, setQrOpen] = useState(false);
  const [qrClient, setQrClient] = useState<ClientRecord | null>(null);
  const [viewingTunnelAllowedIPs, setViewingTunnelAllowedIPs] = useState<Record<number, string>>(
    {},
  );
  const [bulkAddOpen, setBulkAddOpen] = useState(false);
  const [bulkAdjustOpen, setBulkAdjustOpen] = useState(false);
  const [subLinksOpen, setSubLinksOpen] = useState(false);
  const [bulkGroupOpen, setBulkGroupOpen] = useState(false);
  const [bulkAttachOpen, setBulkAttachOpen] = useState(false);
  const [bulkDetachOpen, setBulkDetachOpen] = useState(false);

  const [textOpen, setTextOpen] = useState(false);
  const [textTitle, setTextTitle] = useState('');
  const [textContent, setTextContent] = useState('');
  const [textFileName, setTextFileName] = useState('');
  const [promptOpen, setPromptOpen] = useState(false);
  const [promptTitle, setPromptTitle] = useState('');
  const [promptOkText, setPromptOkText] = useState('');
  const [promptInitial, setPromptInitial] = useState('');
  const [promptLoading, setPromptLoading] = useState(false);
  const [promptHandler, setPromptHandler] = useState<
    ((value: string) => Promise<boolean | void> | boolean | void) | null
  >(null);

  const initial = readFilterState();
  const location = useLocation();
  const [searchParams] = useSearchParams();
  const searchParam = searchParams.get('search');
  const [searchKey, setSearchKey] = useState(
    searchParam !== null ? searchParam : initial.searchKey,
  );
  const [filters, setFilters] = useState<ClientFilters>(initial.filters);
  const [filterDrawerOpen, setFilterDrawerOpen] = useState(false);

  const initialSort = SORT_OPTIONS.find((o) => o.value === initial.sort) ?? DEFAULT_SORT;
  const [sortColumn, setSortColumn] = useState<string | null>(initialSort.column);
  const [sortOrder, setSortOrder] = useState<'ascend' | 'descend' | null>(initialSort.order);
  const [currentPage, setCurrentPage] = useState(1);
  // Derived, not mirrored into state by an effect: an effect lags one render
  // behind the settings arriving, and that lag is what made the page fetch the
  // list once with the placeholder size and again with the real one.
  const [pageSizeChoice, setPageSizeChoice] = useState<number | null>(null);
  const settingsPageSize = settingsReady ? (pageSize > 0 ? pageSize : DISABLED_PAGE_SIZE) : null;
  // Last visit's resolved size stands in until the settings land, so the list
  // request goes out with the page mount instead of queueing behind them. If the
  // admin has since changed the setting the authoritative value replaces it and
  // costs one refetch — only on the load that follows the change. Null means
  // nothing is known yet, which is the one case worth waiting for.
  const resolvedPageSize = pageSizeChoice ?? settingsPageSize ?? initial.pageSize;
  const tablePageSize = resolvedPageSize ?? DEFAULT_TABLE_PAGE_SIZE;
  // debouncedSearch lags behind the input so we don't spam the server on every
  // keystroke; the search box still feels instant locally.
  const [debouncedSearch, setDebouncedSearch] = useState(searchKey);
  const [prevLocationKey, setPrevLocationKey] = useState(location.key);

  if (location.key !== prevLocationKey) {
    setPrevLocationKey(location.key);
    if (searchParam !== null) {
      setSearchKey(searchParam);
      setDebouncedSearch(searchParam);
    }
  }

  useEffect(() => {
    localStorage.setItem(
      FILTER_STATE_KEY,
      JSON.stringify({
        searchKey,
        filters,
        sort: sortValueFor(sortColumn, sortOrder),
        // Only ever persist a size we actually resolved, never the render fallback.
        pageSize: resolvedPageSize,
      }),
    );
  }, [searchKey, filters, sortColumn, sortOrder, resolvedPageSize]);

  useEffect(() => {
    const handle = window.setTimeout(() => setDebouncedSearch(searchKey), 300);
    return () => window.clearTimeout(handle);
  }, [searchKey]);

  // A filter or sort change returns to page 1 — otherwise an empty result set
  // on a high page number leaves the user staring at "no clients".
  const [pagedFor, setPagedFor] = useState({ debouncedSearch, filters, sortColumn, sortOrder });
  if (
    pagedFor.debouncedSearch !== debouncedSearch ||
    pagedFor.filters !== filters ||
    pagedFor.sortColumn !== sortColumn ||
    pagedFor.sortOrder !== sortOrder
  ) {
    setPagedFor({ debouncedSearch, filters, sortColumn, sortOrder });
    setCurrentPage(1);
  }

  // The node filter maps onto inbound ids client-side (#4997): the paging API
  // already accepts an inbound CSV, so nodes never have to reach the backend.
  // Sentinel 0 = "local panel" (inbounds without a nodeId).
  const effectiveInboundCsv = useMemo(() => {
    if (!filters.nodeIds.length) return filters.inboundIds.join(',');
    const nodeSet = new Set(filters.nodeIds);
    const nodeInboundIds = inbounds.filter((ib) => nodeSet.has(ib.nodeId ?? 0)).map((ib) => ib.id);
    const pool = filters.inboundIds.length
      ? nodeInboundIds.filter((id) => filters.inboundIds.includes(id))
      : nodeInboundIds;
    // Nothing matches the selected nodes: send an impossible id so the filter
    // yields an honest empty result instead of being silently ignored.
    return pool.length ? pool.join(',') : '-1';
  }, [filters.nodeIds, filters.inboundIds, inbounds]);

  useEffect(() => {
    // With no remembered size and no settings yet, any query we build would be a
    // guess, and issuing it costs a full server round trip that is thrown away as
    // soon as the real size arrives.
    if (resolvedPageSize === null) return;
    setQuery({
      page: currentPage,
      pageSize: tablePageSize,
      search: debouncedSearch,
      filter: filters.buckets.join(','),
      protocol: filters.protocols.join(','),
      inbound: effectiveInboundCsv,
      expiryFrom: filters.expiryFrom,
      expiryTo: filters.expiryTo,
      usageFrom: gbToBytes(filters.usageFromGB),
      usageTo: gbToBytes(filters.usageToGB),
      autoRenew: filters.autoRenew || undefined,
      hasTgId: filters.hasTgId || undefined,
      hasComment: filters.hasComment || undefined,
      group: filters.groups.join(',') || undefined,
      sort: sortColumn || undefined,
      order: sortOrder || undefined,
    });
  }, [
    setQuery,
    resolvedPageSize,
    currentPage,
    tablePageSize,
    debouncedSearch,
    filters,
    effectiveInboundCsv,
    sortColumn,
    sortOrder,
  ]);

  const activeCount = activeFilterCount(filters);

  // Row handlers take an email and look the row up here at call time. Keying
  // them on the record object instead would defeat the memoised cells: every
  // traffic push replaces the row object of every client whose counters moved,
  // so the memo would miss on exactly the rows that are busy. Reading through
  // the ref also means a modal opened mid-poll shows current usage.
  const clientsByEmail = useMemo(() => {
    const map = new Map<string, ClientRecord>();
    for (const c of clients) map.set(c.email, c);
    return map;
  }, [clients]);
  const rowsByEmail = useRef(clientsByEmail);
  useEffect(() => {
    rowsByEmail.current = clientsByEmail;
  }, [clientsByEmail]);
  const {
    selectedRowKeys,
    setSelectedRowKeys,
    selectedClients,
    selectPage,
    pageAllSelected,
    pageSomeSelected,
  } = useClientSelection(clientsByEmail);

  const onlineSet = useMemo(() => new Set(onlines || []), [onlines]);
  const inboundsById = useMemo(() => {
    const out: Record<number, InboundOption> = {};
    for (const ib of inbounds) out[ib.id] = ib;
    return out;
  }, [inbounds]);

  const protocolOptions = useMemo(() => {
    const values = new Set<string>(
      (inbounds || []).map((i) => i.protocol).filter((x): x is string => !!x),
    );
    return [...values].sort();
  }, [inbounds]);

  const groupOptions = useMemo(() => {
    const values = new Set<string>(allGroups);
    for (const g of filters.groups) values.add(g);
    return [...values].sort((a, b) => a.localeCompare(b));
  }, [allGroups, filters.groups]);

  const isOnline = useCallback((email: string) => !!email && onlineSet.has(email), [onlineSet]);

  function inboundLabel(id: number) {
    const ib = inboundsById[id];
    return formatInboundLabel(ib?.tag, ib?.remark);
  }

  const clientBucket = useCallback(
    (row: ClientRecord | null | undefined): Bucket | null => {
      if (!row) return null;
      const traffic = row.traffic || {};
      const used = (traffic.up || 0) + (traffic.down || 0);
      const total = row.totalGB || 0;
      const now = Date.now();
      const expired = (row.expiryTime ?? 0) > 0 && (row.expiryTime ?? 0) <= now;
      const exhausted = total > 0 && used >= total;
      if (expired || exhausted) return 'depleted';
      if (!row.enable) return 'deactive';
      const nearExpiry =
        (row.expiryTime ?? 0) > 0 && (row.expiryTime ?? 0) - now < (expireDiff || 0);
      const nearLimit = total > 0 && total - used < (trafficDiff || 0);
      if (nearExpiry || nearLimit) return 'expiring';
      return 'active';
    },
    [expireDiff, trafficDiff],
  );

  function bucketBadgeStatus(bucket: Bucket | null): 'success' | 'warning' | 'error' | 'default' {
    switch (bucket) {
      case 'depleted':
        return 'error';
      case 'expiring':
        return 'warning';
      case 'active':
        return 'success';
      default:
        return 'default';
    }
  }

  // The list page renders rows the server already sorted, filtered, and
  // paginated. Local filtering is gone — keep the variable name so the rest
  // of the file (table dataSource, mobile cards, select-all) doesn't need
  // a rename.
  const filteredClients = clients;

  // Sort is server-side now; the page already arrives in the requested
  // order, so we just hand it through.
  const sortedClients = filteredClients;

  function remainingLabel(row: ClientRecord) {
    const total = row.totalGB || 0;
    if (total <= 0) return '∞';
    const used = (row.traffic?.up || 0) + (row.traffic?.down || 0);
    const r = total - used;
    return r > 0 ? SizeFormatter.sizeFormat(r) : '0';
  }

  function remainingColor(row: ClientRecord): string {
    const total = row.totalGB || 0;
    if (total <= 0) return 'purple';
    const used = (row.traffic?.up || 0) + (row.traffic?.down || 0);
    const ratio = used / total;
    if (ratio >= 1) return 'red';
    if (ratio >= 0.85) return 'orange';
    return 'green';
  }

  const expiryLabel = useCallback(
    (row: ClientRecord) => {
      if (!row.expiryTime) return '∞';
      if (row.expiryTime < 0) {
        return delayedStartText(t('pages.clients.delayedStart'), row.expiryTime);
      }
      return IntlUtil.formatDate(row.expiryTime, datepicker);
    },
    [t, datepicker],
  );

  function expiryRelative(row: ClientRecord) {
    if (!row.expiryTime) return '';
    if (row.expiryTime < 0) return delayedDaysLabel(row.expiryTime);
    return IntlUtil.formatRelativeTime(row.expiryTime);
  }

  function expiryColor(row: ClientRecord): string {
    if (!row.expiryTime) return 'purple';
    if (row.expiryTime < 0) return 'blue';
    const now = Date.now();
    if (row.expiryTime <= now) return 'red';
    if (row.expiryTime - now < 86400 * 1000 * 3) return 'orange';
    return 'green';
  }

  // Info then QR on one client share the read in flight; a dialog other than Info or QR, a
  // change to that client or an explicit Refresh ends the sharing so a later click reads afresh.
  const pendingDetailReads = useRef(new Map<string, ReturnType<typeof hydrate>>());

  const onToggleEnable = useCallback(
    async (row: ClientRecord, next: boolean) => {
      pendingDetailReads.current.delete(row.email);
      setTogglingEmail(row.email);
      try {
        const msg = await setEnable(row, next);
        if (!msg?.success) {
          messageApi.error(msg?.msg || t('somethingWentWrong'));
        }
      } finally {
        pendingDetailReads.current.delete(row.email);
        setTogglingEmail(null);
      }
    },
    [setEnable, messageApi, t],
  );

  // Info, QR, Edit and Clone open only after a read; every dialog entry point claims
  // a new turn, so a slower earlier read never opens over or after a newer dialog.
  const dialogTurn = useRef(0);
  const claimDialogTurn = useCallback((reusePendingDetails = false) => {
    if (!reusePendingDetails) pendingDetailReads.current.clear();
    return ++dialogTurn.current;
  }, []);

  // Edit, Clone and the enable switch keep their own reads, so a strict form read never
  // takes a display result; a settled read only removes its own entry.
  const readClientDetail = useCallback(
    (email: string) => {
      const pending = pendingDetailReads.current.get(email);
      if (pending) return pending;
      const read = hydrate(email).finally(() => {
        if (pendingDetailReads.current.get(email) === read) {
          pendingDetailReads.current.delete(email);
        }
      });
      pendingDetailReads.current.set(email, read);
      return read;
    },
    [hydrate],
  );

  const onAdd = useCallback(() => {
    claimDialogTurn();
    const intent = formIntent.current;
    const id = ++intent.latest;
    intent.active = id;
    setFormSession({ id, mode: 'add', client: null });
    setFormOpen(true);
  }, [claimDialogTurn]);

  const hydrateForm = useCallback(
    async (email: string, mode: 'edit' | 'clone') => {
      const row = rowsByEmail.current.get(email);
      if (!row) return;
      const intent = formIntent.current;
      const id = ++intent.latest;
      const turn = claimDialogTurn();
      const full = await hydrate(email, true).catch(() => null);
      if (id !== intent.latest || turn !== dialogTurn.current) return;
      if (!full) {
        messageApi.error(t('somethingWentWrong'));
        return;
      }

      const attachedIds = [...full.inboundIds];
      const nextSession: typeof formSession =
        mode === 'edit'
          ? {
              id,
              mode: 'edit',
              client: { ...row, ...full.client },
              attachedIds,
              externalLinks: full.externalLinks,
              whitelistProfileIds: full.whitelistProfileIds ?? [],
              tunnelAllowedIPs: full.tunnelAllowedIPs,
            }
          : {
              id,
              mode: 'add',
              client: null,
              cloneOf: full.client,
              attachedIds,
              whitelistProfileIds: full.whitelistProfileIds ?? [],
            };

      intent.active = id;
      setFormSession(nextSession);
      setFormOpen(true);
    },
    [hydrate, claimDialogTurn, messageApi, t],
  );

  const onEdit = useCallback((email: string) => hydrateForm(email, 'edit'), [hydrateForm]);
  const onClone = useCallback((email: string) => hydrateForm(email, 'clone'), [hydrateForm]);

  const onFormOpenChange = useCallback(
    (open: boolean) => {
      const intent = formIntent.current;
      if (open || intent.active !== formSession.id) return;
      intent.latest++;
      intent.active = 0;
      setFormOpen(false);
    },
    [formSession.id],
  );

  const onDelete = useCallback(
    (email: string) => {
      const row = rowsByEmail.current.get(email);
      if (!row) return;
      claimDialogTurn();
      modal.confirm({
        title: t('pages.clients.deleteConfirmTitle', { email: row.email }),
        content: t('pages.clients.deleteConfirmContent'),
        okText: t('delete'),
        okType: 'danger',
        cancelText: t('cancel'),
        onOk: async () => {
          const msg = await remove(row.email);
          if (!msg?.success) return;
          setSelectedRowKeys((prev) => prev.filter((email) => email !== row.email));
          messageApi.success(t('pages.clients.toasts.deleted'));
        },
      });
    },
    [modal, t, remove, messageApi, setSelectedRowKeys, claimDialogTurn],
  );

  const onResetTraffic = useCallback(
    (email: string) => {
      const row = rowsByEmail.current.get(email);
      if (!row?.email) {
        messageApi.warning(t('pages.clients.resetNotPossible'));
        return;
      }
      claimDialogTurn();
      modal.confirm({
        title: `${t('pages.inbounds.resetTraffic')} — ${row.email}`,
        content: t('pages.inbounds.resetTrafficContent'),
        okText: t('reset'),
        cancelText: t('cancel'),
        onOk: async () => {
          const msg = await resetTraffic(row);
          if (msg?.success) messageApi.success(t('pages.clients.toasts.trafficReset'));
        },
      });
    },
    [modal, t, resetTraffic, messageApi, claimDialogTurn],
  );

  const onSetExpiry = useCallback(
    (email: string) => {
      const row = rowsByEmail.current.get(email);
      if (!row?.email) return;
      const expiry = oneMonthFrom();
      modal.confirm({
        title: `${t('pages.clients.setExpiry')} — ${row.email}`,
        content: t('pages.clients.setExpiryConfirm', {
          date: IntlUtil.formatDate(expiry, datepicker),
        }),
        okText: t('confirm'),
        cancelText: t('cancel'),
        onOk: async () => {
          const msg = await update(row.email, { expiryTime: expiry });
          if (msg?.success) messageApi.success(t('pages.clients.toasts.expiryUpdated'));
        },
      });
    },
    [modal, t, update, messageApi, datepicker],
  );

  const onToggleWhitelist = useCallback(
    async (row: ClientRecord, enabled: boolean) => {
      if (whitelistProfileIds.length === 0) return;
      setWhitelistSavingEmail(row.email);
      try {
        const msg = await setWhitelistProfiles(row.email, enabled ? whitelistProfileIds : []);
        if (msg?.success) {
          messageApi.success(
            t(enabled ? 'pages.clients.whitelistEnabled' : 'pages.clients.whitelistDisabled'),
          );
        }
      } finally {
        setWhitelistSavingEmail(null);
      }
    },
    [whitelistProfileIds, setWhitelistProfiles, messageApi, t],
  );

  const onShowInfo = useCallback(
    async (email: string) => {
      const row = rowsByEmail.current.get(email);
      if (!row) return;
      const turn = claimDialogTurn(true);
      const full = await readClientDetail(row.email);
      if (turn !== dialogTurn.current) return;
      setInfoClient(full ? { ...row, ...full.client, inboundIds: full.inboundIds } : row);
      setViewingTunnelAllowedIPs(full?.tunnelAllowedIPs ?? {});
      setInfoOpen(true);
    },
    [readClientDetail, claimDialogTurn],
  );

  const onShowQr = useCallback(
    async (email: string) => {
      const row = rowsByEmail.current.get(email);
      if (!row) return;
      const turn = claimDialogTurn(true);
      const full = await readClientDetail(row.email);
      if (turn !== dialogTurn.current) return;
      setQrClient(full ? { ...row, ...full.client, inboundIds: full.inboundIds } : row);
      setViewingTunnelAllowedIPs(full?.tunnelAllowedIPs ?? {});
      setQrOpen(true);
    },
    [readClientDetail, claimDialogTurn],
  );

  const [refreshing, setRefreshing] = useState(false);
  const onRefreshClick = useCallback(async () => {
    pendingDetailReads.current.clear();
    setRefreshing(true);
    try {
      await Promise.all([refresh(), refetchHosts()]);
    } finally {
      pendingDetailReads.current.clear();
      setRefreshing(false);
    }
  }, [refresh, refetchHosts]);

  const openText = useCallback((opts: { title: string; content: string; fileName?: string }) => {
    setTextTitle(opts.title);
    setTextContent(opts.content);
    setTextFileName(opts.fileName || '');
    setTextOpen(true);
  }, []);

  const openPrompt = useCallback(
    (opts: {
      title: string;
      okText?: string;
      value?: string;
      confirm: (value: string) => Promise<boolean | void> | boolean | void;
    }) => {
      setPromptTitle(opts.title);
      setPromptOkText(opts.okText || t('confirm'));
      setPromptInitial(opts.value || '');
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

  function openToolbarDialog(setOpen: (open: boolean) => void) {
    claimDialogTurn();
    setOpen(true);
  }

  function onResetAllTraffics() {
    claimDialogTurn();
    modal.confirm({
      title: t('pages.clients.resetAllTrafficsTitle'),
      content: t('pages.clients.resetAllTrafficsContent'),
      okText: t('reset'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: async () => {
        const msg = await resetAllTraffics();
        if (msg?.success) messageApi.success(t('pages.clients.toasts.allTrafficsReset'));
      },
    });
  }

  function onDelDepleted() {
    claimDialogTurn();
    modal.confirm({
      title: t('pages.clients.delDepletedConfirmTitle'),
      content: t('pages.clients.delDepletedConfirmContent'),
      okText: t('delete'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: async () => {
        const msg = await delDepleted();
        if (msg?.success) {
          const deleted = msg.obj?.deleted ?? 0;
          messageApi.success(t('pages.clients.toasts.delDepleted', { count: deleted }));
        }
      },
    });
  }

  function onDeleteOrphans() {
    claimDialogTurn();
    modal.confirm({
      title: t('pages.clients.delOrphansConfirmTitle'),
      content: t('pages.clients.delOrphansConfirmContent'),
      okText: t('delete'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: async () => {
        const msg = await delOrphans();
        if (msg?.success) {
          const deleted = msg.obj?.deleted ?? 0;
          messageApi.success(t('pages.clients.toasts.delOrphans', { count: deleted }));
        }
      },
    });
  }

  async function onExportClients() {
    const turn = claimDialogTurn();
    const items = await exportClients();
    if (!items || turn !== dialogTurn.current) return;
    openText({
      title: t('pages.clients.exportClients'),
      content: JSON.stringify(items, null, 2),
      fileName: 'clients-export.json',
    });
  }

  function onImportClients() {
    claimDialogTurn();
    openPrompt({
      title: t('pages.clients.importClients'),
      okText: t('pages.clients.import'),
      value: '',
      confirm: async (value) => {
        const msg = await importClients(value);
        if (!msg?.success) return false;
        const created = msg.obj?.created ?? 0;
        const skipped = msg.obj?.skipped ?? [];
        if (skipped.length === 0) {
          messageApi.success(t('pages.clients.toasts.imported', { count: created }));
        } else {
          const firstError = skipped[0]?.reason ?? '';
          messageApi.warning(
            firstError
              ? `${t('pages.clients.toasts.importedMixed', { ok: created, failed: skipped.length })} — ${firstError}`
              : t('pages.clients.toasts.importedMixed', { ok: created, failed: skipped.length }),
          );
        }
        return true;
      },
    });
  }

  function onBulkUngroup() {
    const emails = [...selectedRowKeys];
    if (emails.length === 0) return;
    claimDialogTurn();
    modal.confirm({
      title: t('pages.clients.ungroupConfirmTitle', { count: emails.length }),
      content: t('pages.clients.ungroupConfirmContent'),
      okText: t('confirm'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: async () => {
        const msg = await bulkRemoveFromGroup(emails);
        if (msg?.success) {
          setSelectedRowKeys([]);
          const affected =
            (msg.obj as { affected?: number } | undefined)?.affected ?? emails.length;
          messageApi.success(t('pages.clients.ungroupSuccessToast', { count: affected }));
        }
      },
    });
  }

  function onBulkSetEnable(enable: boolean) {
    const emails = [...selectedRowKeys];
    if (emails.length === 0) return;
    claimDialogTurn();
    modal.confirm({
      title: t(
        enable ? 'pages.clients.bulkEnableConfirmTitle' : 'pages.clients.bulkDisableConfirmTitle',
        { count: emails.length },
      ),
      content: t(
        enable
          ? 'pages.clients.bulkEnableConfirmContent'
          : 'pages.clients.bulkDisableConfirmContent',
      ),
      okText: t('confirm'),
      okType: enable ? 'primary' : 'danger',
      cancelText: t('cancel'),
      onOk: async () => {
        const msg = enable ? await bulkEnable(emails) : await bulkDisable(emails);
        setSelectedRowKeys([]);
        const changed = msg?.obj?.changed ?? 0;
        const skipped = msg?.obj?.skipped ?? [];
        const failed = skipped.length;
        const firstError = skipped[0]?.reason ?? msg?.msg ?? '';
        const okKey = enable
          ? 'pages.clients.toasts.bulkEnabled'
          : 'pages.clients.toasts.bulkDisabled';
        const mixedKey = enable
          ? 'pages.clients.toasts.bulkEnabledMixed'
          : 'pages.clients.toasts.bulkDisabledMixed';
        if (failed === 0 && msg?.success) {
          messageApi.success(t(okKey, { count: changed }));
        } else {
          messageApi.warning(
            firstError
              ? `${t(mixedKey, { ok: changed, failed })} — ${firstError}`
              : t(mixedKey, { ok: changed, failed }),
          );
        }
      },
    });
  }

  function onBulkDelete() {
    const emails = [...selectedRowKeys];
    if (emails.length === 0) return;
    claimDialogTurn();
    modal.confirm({
      title: t('pages.clients.bulkDeleteConfirmTitle', { count: emails.length }),
      content: t('pages.clients.bulkDeleteConfirmContent'),
      okText: t('delete'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: async () => {
        const msg = await bulkDelete(emails);
        setSelectedRowKeys([]);
        const ok = msg?.obj?.deleted ?? 0;
        const skipped = msg?.obj?.skipped ?? [];
        const failed = skipped.length;
        const firstError = skipped[0]?.reason ?? msg?.msg ?? '';
        if (failed === 0 && msg?.success) {
          messageApi.success(t('pages.clients.toasts.bulkDeleted', { count: ok }));
        } else {
          messageApi.warning(
            firstError
              ? `${t('pages.clients.toasts.bulkDeletedMixed', { ok, failed })} — ${firstError}`
              : t('pages.clients.toasts.bulkDeletedMixed', { ok, failed }),
          );
        }
      },
    });
  }

  const onSave = useCallback(
    async (
      payload: Record<string, unknown> | { client: Record<string, unknown>; inboundIds: number[] },
      meta:
        | {
            isEdit: false;
            email: string;
            externalLinks: ExternalLinkInput[];
            whitelistProfileIds: number[];
          }
        | {
            isEdit: true;
            email: string;
            attach: number[];
            detach: number[];
            externalLinks: ExternalLinkInput[];
            whitelistProfileIds: number[];
          },
    ) => {
      if (!meta.isEdit) {
        const createMsg = await create(payload);
        if (!createMsg?.success) return createMsg;
        if (meta.email && meta.externalLinks.length > 0) {
          const r = await setExternalLinks(meta.email, meta.externalLinks);
          if (!r?.success) return r;
        }
        if (meta.email) {
          const r = await setWhitelistProfiles(meta.email, meta.whitelistProfileIds);
          if (!r?.success) return r;
        }
        return createMsg;
      }
      const updateMsg = await update(meta.email, payload);
      if (!updateMsg?.success) return updateMsg;
      const rawEmail = (payload as { email?: unknown }).email;
      const emailKey =
        typeof rawEmail === 'string' && rawEmail.trim() ? rawEmail.trim() : meta.email;
      if (Array.isArray(meta.attach) && meta.attach.length > 0) {
        const r = await attach(emailKey, meta.attach);
        if (!r?.success) return r;
      }
      if (Array.isArray(meta.detach) && meta.detach.length > 0) {
        const r = await detach(emailKey, meta.detach);
        if (!r?.success) return r;
      }
      // Always replace the client's external links (an empty set clears them).
      const r = await setExternalLinks(emailKey, meta.externalLinks);
      if (!r?.success) return r;
      const w = await setWhitelistProfiles(emailKey, meta.whitelistProfileIds);
      if (!w?.success) return w;
      return updateMsg;
    },
    [create, update, attach, detach, setExternalLinks, setWhitelistProfiles],
  );

  const pageClass = useMemo(() => {
    const classes = ['clients-page'];
    if (isDark) classes.push('is-dark');
    if (isUltra) classes.push('is-ultra');
    return classes.join(' ');
  }, [isDark, isUltra]);

  const keepMobileFocusVisible = useCallback(
    (event: FocusEvent<HTMLElement>) => {
      if (!isMobile) return;
      const target = event.target;
      if (!(target instanceof HTMLElement) || !event.currentTarget.contains(target)) return;
      if (!target.matches(':focus-visible') || target.closest('.filter-bar.mobile')) return;
      const filterRect = event.currentTarget
        .querySelector<HTMLElement>('.filter-bar.mobile')
        ?.getBoundingClientRect();
      const boundary =
        filterRect && filterRect.top <= 61 && filterRect.bottom > 60
          ? Math.max(60, filterRect.bottom)
          : 60;
      const top = target.getBoundingClientRect().top;
      if (top < boundary) {
        window.scrollBy({ top: top - boundary - 4, behavior: 'instant' });
      }
    },
    [isMobile],
  );

  const onTableChange = useCallback<NonNullable<TableProps<ClientRecord>['onChange']>>((pag) => {
    if (pag?.current) setCurrentPage(pag.current);
    if (pag?.pageSize) setPageSizeChoice(pag.pageSize);
  }, []);

  const [hiddenColumns, setHiddenColumns] = useHiddenClientColumns();
  const actionsHidden = hiddenColumns.includes('actionsEnable');

  // Push live speed updates through a tiny subscription store so WebSocket
  // ticks only re-render affected status cells instead of rebuilding table columns.
  const speedSnapshotRef = useRef(clientSpeed);
  const speedListenersRef = useRef(new Set<() => void>());
  useEffect(() => {
    speedSnapshotRef.current = clientSpeed;
    for (const listener of speedListenersRef.current) listener();
  }, [clientSpeed]);
  const speedStore = useMemo<ClientSpeedStore>(
    () => ({
      subscribe: (listener) => {
        speedListenersRef.current.add(listener);
        return () => {
          speedListenersRef.current.delete(listener);
        };
      },
      getSpeed: (email) => speedSnapshotRef.current[email],
    }),
    [],
  );

  const {
    customWidths,
    hasCustomWidths,
    widthFor,
    commitColumnWidth,
    resetColumnWidth,
    resetAllWidths,
  } = useClientColumnWidths();

  const headerCellFor = useCallback(
    (key: ClientColumnKey, columnLabel: string) => () =>
      ({
        columnKey: key,
        resizeLabel: t('pages.clients.resizeColumn', { column: columnLabel }),
        minWidth: CLIENT_COLUMN_SIZING[key].minWidth,
        onResizeEnd: (width: number) => commitColumnWidth(key, width),
        onResetWidth: () => resetColumnWidth(key),
      }) as React.HTMLAttributes<HTMLElement>,
    [t, commitColumnWidth, resetColumnWidth],
  );

  const tableComponents = useMemo(() => ({ header: { cell: ResizableHeaderCell } }), []);

  const onToggleEnableByEmail = useCallback(
    (email: string, next: boolean) => {
      const row = rowsByEmail.current.get(email);
      if (row) void onToggleEnable(row, next);
    },
    [onToggleEnable],
  );

  const baseColumns = useMemo<ColumnsType<ClientRecord>>(() => {
    const actionsLabel = t('pages.clients.actionsAndEnabled');
    const clientLabel = t('pages.clients.client');
    const groupLabel = t('pages.clients.group');
    const inboundsLabel = t('pages.clients.attachedInbounds');
    const whitelistLabel = t('pages.clients.tabWhitelist');
    const expiresLabel = t('pages.clients.expires');
    const statusSpeedLabel = t('pages.clients.statusAndSpeed');
    const trafficLabel = t('pages.clients.traffic');
    const remainingLabelText = t('pages.clients.remaining');

    return [
      {
        title: actionsLabel,
        key: 'actionsEnable',
        width: widthFor('actionsEnable'),
        onHeaderCell: headerCellFor('actionsEnable', actionsLabel),
        className: 'client-actions-cell',
        render: (_v, record) => (
          <ClientRowActions
            email={record.email}
            enabled={!!record.enable}
            toggling={togglingEmail === record.email}
            onToggleEnable={onToggleEnableByEmail}
            onShowQr={onShowQr}
            onShowInfo={onShowInfo}
            onResetTraffic={onResetTraffic}
            onSetExpiry={onSetExpiry}
            onEdit={onEdit}
            onClone={onClone}
            onDelete={onDelete}
          />
        ),
      },
      {
        title: clientLabel,
        key: 'email',
        width: widthFor('email'),
        onHeaderCell: headerCellFor('email', clientLabel),
        render: (_v, record) => (
          <div className="email-cell">
            <span className="email-line">
              <span className="email" title={record.email}>
                {record.email}
              </span>
              {/* A row click is mouse-only; with the actions hidden this is the keyboard path. */}
              {actionsHidden && (
                <Button
                  type="text"
                  size="small"
                  className="email-cell-info"
                  icon={<InfoCircleOutlined aria-hidden />}
                  aria-label={t('pages.clients.clientInfo')}
                  onClick={() => onShowInfo(record.email)}
                />
              )}
            </span>
            {record.subId && (
              <span className="sub" title={record.subId}>
                {record.subId}
              </span>
            )}
            <ClientCardComment comment={record.comment} className="sub" />
          </div>
        ),
      },
      {
        title: groupLabel,
        key: 'group',
        width: widthFor('group'),
        onHeaderCell: headerCellFor('group', groupLabel),
        hidden: allGroups.length === 0,
        render: (_v, record) => {
          if (!record.group) return <Typography.Text type="secondary">—</Typography.Text>;
          const isActive = filters.groups.includes(record.group);
          const filterByGroup = () => {
            if (!isActive) setFilters({ ...filters, groups: [...filters.groups, record.group!] });
          };
          return (
            <Tag
              color="geekblue"
              title={record.group}
              className="client-group-tag"
              style={{ opacity: isActive ? 0.6 : 1 }}
              role="button"
              tabIndex={0}
              onClick={(e) => {
                e.stopPropagation();
                filterByGroup();
              }}
              onKeyDown={activateOnKey(filterByGroup)}
            >
              {record.group}
            </Tag>
          );
        },
      },
      {
        title: inboundsLabel,
        key: 'inboundIds',
        width: widthFor('inboundIds'),
        onHeaderCell: headerCellFor('inboundIds', inboundsLabel),
        className: 'client-inbounds-col',
        render: (_v, record) => {
          return (
            <ClientInboundChips
              ids={record.inboundIds || EMPTY_INBOUND_IDS}
              inboundsById={inboundsById}
              protocolColors={INBOUND_PROTOCOL_COLORS}
              chipLimit={INBOUND_CHIP_LIMIT}
            />
          );
        },
      },
      {
        title: whitelistLabel,
        key: 'whitelist',
        width: widthFor('whitelist'),
        onHeaderCell: headerCellFor('whitelist', whitelistLabel),
        align: 'center',
        render: (_v, record) => {
          const selected = record.whitelistProfileIds ?? [];
          const allSelected =
            whitelistProfileIds.length > 0 &&
            whitelistProfileIds.every((id) => selected.includes(id));
          const someSelected = selected.length > 0 && !allSelected;
          return (
            <Tooltip
              title={
                whitelistProfileIds.length === 0
                  ? t('pages.clients.noWhitelistProfiles')
                  : t('pages.clients.tabWhitelist')
              }
            >
              <Checkbox
                checked={allSelected}
                indeterminate={someSelected}
                disabled={whitelistProfileIds.length === 0 || whitelistSavingEmail === record.email}
                aria-label={t('pages.clients.tabWhitelist')}
                onChange={(event) => void onToggleWhitelist(record, event.target.checked)}
              />
            </Tooltip>
          );
        },
      },
      {
        title: expiresLabel,
        key: 'expiryTime',
        width: widthFor('expiryTime'),
        onHeaderCell: headerCellFor('expiryTime', expiresLabel),
        className: 'client-nowrap-col',
        render: (_v, record) => (
          <Tooltip title={expiryLabel(record)}>
            <Tag color={expiryColor(record)} className="client-inline-tag">
              {record.expiryTime ? expiryRelative(record) : '∞'}
            </Tag>
          </Tooltip>
        ),
      },
      {
        title: statusSpeedLabel,
        key: 'statusSpeed',
        width: widthFor('statusSpeed'),
        onHeaderCell: headerCellFor('statusSpeed', statusSpeedLabel),
        className: 'client-status-speed-col',
        render: (_v, record) => {
          const bucket = clientBucket(record);
          const lastOnline = record.traffic?.lastOnline ?? 0;
          const lastSubFetch = record.traffic?.lastSubFetch ?? 0;
          const lastOnlineTitle = `${t('lastOnline')}: ${lastOnline > 0 ? IntlUtil.formatDate(lastOnline, datepicker) : '-'}\n${t('lastSubFetch')}: ${lastSubFetch > 0 ? IntlUtil.formatDate(lastSubFetch, datepicker) : '-'}`;
          let statusBadge: ReactNode;
          if (bucket === 'depleted') {
            statusBadge = (
              <Tooltip title={lastOnlineTitle}>
                <Tag color="red" className="client-inline-tag">
                  {t('depleted')}
                </Tag>
              </Tooltip>
            );
          } else if (record.enable && isOnline(record.email)) {
            statusBadge = (
              <Tag color="green" className="dot-tag client-inline-tag">
                <span className="online-dot" />
                {t('pages.clients.online')}
              </Tag>
            );
          } else if (!record.enable) {
            statusBadge = <Tag className="client-inline-tag">{t('disabled')}</Tag>;
          } else if (bucket === 'expiring') {
            statusBadge = (
              <Tag color="orange" className="client-inline-tag">
                {t('depletingSoon')}
              </Tag>
            );
          } else {
            statusBadge = (
              <Tooltip title={lastOnlineTitle}>
                <Tag className="client-inline-tag">{t('pages.clients.offline')}</Tag>
              </Tooltip>
            );
          }
          return (
            <ClientStatusSpeedCell
              email={record.email}
              statusBadge={statusBadge}
              speedStore={speedStore}
            />
          );
        },
      },
      {
        title: trafficLabel,
        key: 'traffic',
        width: widthFor('traffic'),
        onHeaderCell: headerCellFor('traffic', trafficLabel),
        render: (_v, record) => (
          <ClientTrafficCell
            up={record.traffic?.up}
            down={record.traffic?.down}
            total={record.totalGB}
            enabled={record.enable}
            trafficDiff={trafficDiff}
          />
        ),
      },
      {
        title: remainingLabelText,
        key: 'remaining',
        width: widthFor('remaining'),
        onHeaderCell: headerCellFor('remaining', remainingLabelText),
        className: 'client-nowrap-col',
        render: (_v, record) => (
          <Tag color={remainingColor(record)} className="client-inline-tag">
            {remainingLabel(record)}
          </Tag>
        ),
      },
    ];
  }, [
    t,
    togglingEmail,
    onToggleEnableByEmail,
    onShowQr,
    onShowInfo,
    onResetTraffic,
    onEdit,
    onClone,
    onDelete,
    clientBucket,
    isOnline,
    inboundsById,
    filters,
    allGroups,
    datepicker,
    expiryLabel,
    trafficDiff,
    speedStore,
    actionsHidden,
    widthFor,
    headerCellFor,
    onSetExpiry,
    onToggleWhitelist,
    whitelistProfileIds,
    whitelistSavingEmail,
  ]);

  const columnOptions = useMemo(() => clientColumnOptions(baseColumns), [baseColumns]);
  // An explicit scroll.x keeps AntD from emitting width:auto, which disables
  // CSS table-layout:fixed and inflates every column proportionally.
  const { columns, tableWidth } = useMemo(
    () => layOutClientColumns(hideClientColumns(baseColumns, hiddenColumns), customWidths),
    [baseColumns, hiddenColumns, customWidths],
  );

  const rowClassName = useCallback(
    (record: ClientRecord) => {
      const bucket = clientBucket(record);
      if (bucket === 'depleted') return 'client-row-depleted';
      if (bucket === 'expiring') return 'client-row-expiring';
      return '';
    },
    [clientBucket],
  );

  const onRow = useCallback<NonNullable<TableProps<ClientRecord>['onRow']>>(
    (record) => ({
      onClick: (e) => {
        if (isRowInfoClick(e)) onShowInfo(record.email);
      },
    }),
    [onShowInfo],
  );

  const tablePagination = useMemo(
    () => ({
      current: currentPage,
      pageSize: tablePageSize,
      total: filtered,
      showSizeChanger: filtered > 10 ? { showSearch: false } : false,
      pageSizeOptions: ['10', '25', '50', '100', '200'],
      hideOnSinglePage: filtered <= tablePageSize,
      showTotal: (n: number) => `${n}`,
    }),
    [currentPage, tablePageSize, filtered],
  );

  const rowSelection = useMemo(
    () => ({
      selectedRowKeys,
      preserveSelectedRowKeys: true,
      onChange: (keys: React.Key[]) => setSelectedRowKeys(keys as string[]),
    }),
    [selectedRowKeys, setSelectedRowKeys],
  );

  const tableScroll = useMemo(() => ({ x: tableWidth }), [tableWidth]);

  const tableLocale = useMemo(
    () => ({
      emptyText: (
        <div className="clients-empty">
          <TeamOutlined aria-hidden style={{ fontSize: 32, marginBottom: 8 }} />
          <div>{t('noData')}</div>
        </div>
      ),
    }),
    [t],
  );

  function toggleSelect(email: string, checked: boolean) {
    setSelectedRowKeys((prev) => {
      const next = new Set(prev);
      if (checked) next.add(email);
      else next.delete(email);
      return Array.from(next);
    });
  }

  const isOnlyBucket = (bucket: string) =>
    filters.buckets.length === 1 && filters.buckets[0] === bucket;

  // Clicking the card that is already the sole status filter clears it again.
  function selectBucket(bucket: string | null) {
    const buckets = bucket && !isOnlyBucket(bucket) ? [bucket] : [];
    setFilters({ ...filters, buckets });
  }

  function clearOneFilter<K extends keyof ClientFilters>(key: K) {
    if (key === 'expiryFrom' || key === 'expiryTo') {
      setFilters({ ...filters, expiryFrom: undefined, expiryTo: undefined });
      return;
    }
    if (key === 'usageFromGB' || key === 'usageToGB') {
      setFilters({ ...filters, usageFromGB: undefined, usageToGB: undefined });
      return;
    }
    setFilters({ ...filters, [key]: emptyFilters()[key] });
  }

  return (
    <ConfigProvider theme={antdThemeConfig}>
      {messageContextHolder}
      {modalContextHolder}
      <Layout className={pageClass}>
        <AppSidebar />

        <Layout className="content-shell">
          <Layout.Content
            id="content-layout"
            className="content-area"
            onFocusCapture={keepMobileFocusVisible}
          >
            <Spin
              aria-live="off"
              spinning={!fetched || !hostsFetched}
              delay={200}
              description={t('loading')}
              size="large"
            >
              {!fetched || !hostsFetched ? (
                <div className="loading-spacer" />
              ) : fetchError || hostsError ? (
                <Result
                  status="error"
                  title={t('somethingWentWrong')}
                  subTitle={fetchError || hostsError}
                  extra={
                    <Button type="primary" loading={refreshing} onClick={onRefreshClick}>
                      {t('refresh')}
                    </Button>
                  }
                />
              ) : (
                <Row gutter={[isMobile ? 8 : 16, isMobile ? 8 : 12]}>
                  <Col span={24}>
                    <Card size="small" hoverable className="summary-card">
                      <Row gutter={[16, 12]}>
                        <Col xs={12} sm={8} md={4}>
                          <SummaryStat
                            title={t('clients')}
                            value={summary.total}
                            prefix={<TeamOutlined aria-hidden />}
                            onSelect={() => selectBucket(null)}
                          />
                        </Col>
                        <Col xs={12} sm={8} md={4}>
                          <SummaryStat
                            title={t('online')}
                            value={summary.onlineCount}
                            emails={summary.online}
                            prefix={<span className="dot dot-blue" />}
                            selected={isOnlyBucket('online')}
                            onSelect={() => selectBucket('online')}
                          />
                        </Col>
                        <Col xs={12} sm={8} md={4}>
                          <SummaryStat
                            title={t('depleted')}
                            value={summary.depletedCount}
                            emails={summary.depleted}
                            prefix={<span className="dot dot-red" />}
                            selected={isOnlyBucket('depleted')}
                            onSelect={() => selectBucket('depleted')}
                          />
                        </Col>
                        <Col xs={12} sm={8} md={4}>
                          <SummaryStat
                            title={t('depletingSoon')}
                            value={summary.expiringCount}
                            emails={summary.expiring}
                            prefix={<span className="dot dot-orange" />}
                            selected={isOnlyBucket('expiring')}
                            onSelect={() => selectBucket('expiring')}
                          />
                        </Col>
                        <Col xs={12} sm={8} md={4}>
                          <SummaryStat
                            title={t('disabled')}
                            value={summary.deactiveCount}
                            emails={summary.deactive}
                            prefix={<span className="dot dot-gray" />}
                            selected={isOnlyBucket('deactive')}
                            onSelect={() => selectBucket('deactive')}
                          />
                        </Col>
                        <Col xs={12} sm={8} md={4}>
                          <SummaryStat
                            title={t('subscription.active')}
                            value={summary.active}
                            prefix={<span className="dot dot-green" />}
                            selected={isOnlyBucket('active')}
                            onSelect={() => selectBucket('active')}
                          />
                        </Col>
                      </Row>
                    </Card>
                  </Col>

                  <Col span={24}>
                    <Card
                      size="small"
                      hoverable
                      title={
                        <div className="card-toolbar">
                          {selectedRowKeys.length === 0 ? (
                            <Button
                              type="primary"
                              icon={<PlusOutlined aria-hidden />}
                              onClick={onAdd}
                              aria-label={t('pages.clients.addClients')}
                            >
                              {!isMobile && t('pages.clients.addClients')}
                            </Button>
                          ) : (
                            <Tag
                              color="blue"
                              closable
                              onClose={() => setSelectedRowKeys([])}
                              style={{ marginInlineEnd: 0, padding: '4px 8px', fontSize: 13 }}
                            >
                              {t('pages.clients.selectedCount', { count: selectedRowKeys.length })}
                            </Tag>
                          )}
                          <Dropdown
                            trigger={['click']}
                            placement="bottomRight"
                            menu={{
                              items:
                                selectedRowKeys.length > 0
                                  ? [
                                      {
                                        key: 'attach',
                                        icon: <UsergroupAddOutlined aria-hidden />,
                                        label: t('pages.clients.attach'),
                                        onClick: () => openToolbarDialog(setBulkAttachOpen),
                                      },
                                      {
                                        key: 'detach',
                                        icon: <UsergroupDeleteOutlined aria-hidden />,
                                        label: t('pages.clients.detach'),
                                        danger: true,
                                        onClick: () => openToolbarDialog(setBulkDetachOpen),
                                      },
                                      {
                                        key: 'addToGroup',
                                        icon: <TagsOutlined aria-hidden />,
                                        label: t('pages.clients.addToGroup'),
                                        onClick: () => openToolbarDialog(setBulkGroupOpen),
                                      },
                                      {
                                        key: 'ungroup',
                                        icon: <UngroupIcon />,
                                        label: t('pages.clients.ungroup'),
                                        danger: true,
                                        onClick: onBulkUngroup,
                                      },
                                      { type: 'divider' as const },
                                      {
                                        key: 'enable',
                                        icon: <CheckCircleOutlined aria-hidden />,
                                        label: t('pages.clients.enable'),
                                        onClick: () => onBulkSetEnable(true),
                                      },
                                      {
                                        key: 'disable',
                                        icon: <StopOutlined aria-hidden />,
                                        label: t('pages.clients.disable'),
                                        danger: true,
                                        onClick: () => onBulkSetEnable(false),
                                      },
                                      {
                                        key: 'adjust',
                                        icon: <ClockCircleOutlined aria-hidden />,
                                        label: t('pages.clients.adjust'),
                                        onClick: () => openToolbarDialog(setBulkAdjustOpen),
                                      },
                                      {
                                        key: 'subLinks',
                                        icon: <LinkOutlined aria-hidden />,
                                        label: t('pages.clients.subLinks'),
                                        onClick: () => openToolbarDialog(setSubLinksOpen),
                                      },
                                    ]
                                  : [
                                      {
                                        key: 'bulk',
                                        icon: <UsergroupAddOutlined aria-hidden />,
                                        label: t('pages.clients.bulk'),
                                        onClick: () => openToolbarDialog(setBulkAddOpen),
                                      },
                                      {
                                        key: 'export',
                                        icon: <DownloadOutlined aria-hidden />,
                                        label: t('pages.clients.exportClients'),
                                        onClick: onExportClients,
                                      },
                                      {
                                        key: 'import',
                                        icon: <UploadOutlined aria-hidden />,
                                        label: t('pages.clients.importClients'),
                                        onClick: onImportClients,
                                      },
                                      {
                                        key: 'resetAll',
                                        icon: <RetweetOutlined aria-hidden />,
                                        label: t('pages.clients.resetAllTraffics'),
                                        onClick: onResetAllTraffics,
                                      },
                                      { type: 'divider' as const },
                                      {
                                        key: 'delDepleted',
                                        icon: <RestOutlined aria-hidden />,
                                        label: t('pages.clients.delDepleted'),
                                        danger: true,
                                        onClick: onDelDepleted,
                                      },
                                      {
                                        key: 'delOrphans',
                                        icon: <DisconnectOutlined aria-hidden />,
                                        label: t('pages.clients.delOrphans'),
                                        danger: true,
                                        onClick: onDeleteOrphans,
                                      },
                                    ],
                            }}
                          >
                            <Button icon={<MoreOutlined aria-hidden />} aria-label={t('more')}>
                              {!isMobile && t('more')}
                            </Button>
                          </Dropdown>
                          {selectedRowKeys.length > 0 && (
                            <Button
                              danger
                              icon={<DeleteOutlined aria-hidden />}
                              onClick={onBulkDelete}
                              style={{ marginInlineStart: 'auto' }}
                              aria-label={t('delete')}
                            >
                              {!isMobile && t('delete')}
                            </Button>
                          )}
                        </div>
                      }
                    >
                      <div className={isMobile ? 'filter-bar mobile' : 'filter-bar'}>
                        <Input
                          value={searchKey}
                          onChange={(e) => setSearchKey(e.target.value)}
                          placeholder={t('pages.clients.searchPlaceholder')}
                          allowClear
                          prefix={<SearchOutlined aria-hidden />}
                          size={isMobile ? 'small' : 'middle'}
                          style={isMobile ? { width: '100%' } : { width: 380, maxWidth: '100%' }}
                          aria-label={t('search')}
                        />
                        <Badge count={activeCount} size="small" offset={[-4, 4]}>
                          <Button
                            icon={<FilterOutlined aria-hidden />}
                            size={isMobile ? 'small' : 'middle'}
                            onClick={() => openToolbarDialog(setFilterDrawerOpen)}
                            type={activeCount > 0 ? 'primary' : 'default'}
                            aria-label={t('filter')}
                          >
                            {!isMobile && t('filter')}
                          </Button>
                        </Badge>
                        {!isMobile && (
                          <ClientColumnPicker
                            options={columnOptions}
                            hidden={hiddenColumns}
                            onChange={setHiddenColumns}
                            hasCustomWidths={hasCustomWidths}
                            onResetWidths={resetAllWidths}
                          />
                        )}
                        <Select
                          value={sortValueFor(sortColumn, sortOrder)}
                          aria-label={t('sort')}
                          size={isMobile ? 'small' : 'middle'}
                          suffix={<SortAscendingOutlined aria-hidden />}
                          style={{ minWidth: isMobile ? 130 : 200 }}
                          onChange={(value) => {
                            const opt = SORT_OPTIONS.find((o) => o.value === value);
                            setSortColumn(opt?.column ?? null);
                            setSortOrder(opt?.order ?? null);
                          }}
                          options={SORT_OPTIONS.map((o) => ({
                            value: o.value,
                            label: t(o.labelKey),
                          }))}
                        />
                        {activeCount > 0 && (
                          <Button
                            size={isMobile ? 'small' : 'middle'}
                            onClick={() => setFilters(emptyFilters())}
                          >
                            {t('pages.clients.clearAllFilters')}
                          </Button>
                        )}
                        {(activeCount > 0 || debouncedSearch.trim().length > 0) && (
                          <span className="filter-count">
                            {t('pages.clients.showingCount', { shown: filtered, total })}
                          </span>
                        )}
                      </div>

                      {activeCount > 0 && (
                        <div className="filter-chips">
                          {filters.buckets.map((b) => (
                            <Tag
                              key={`b-${b}`}
                              closable
                              onClose={() =>
                                setFilters({
                                  ...filters,
                                  buckets: filters.buckets.filter((x) => x !== b),
                                })
                              }
                            >
                              {bucketChipLabel(b, t)}
                            </Tag>
                          ))}
                          {filters.protocols.map((p) => (
                            <Tag
                              key={`p-${p}`}
                              closable
                              color="blue"
                              onClose={() =>
                                setFilters({
                                  ...filters,
                                  protocols: filters.protocols.filter((x) => x !== p),
                                })
                              }
                            >
                              {p}
                            </Tag>
                          ))}
                          {filters.inboundIds.map((id) => (
                            <Tag
                              key={`i-${id}`}
                              closable
                              color="cyan"
                              onClose={() =>
                                setFilters({
                                  ...filters,
                                  inboundIds: filters.inboundIds.filter((x) => x !== id),
                                })
                              }
                            >
                              {inboundLabel(id)}
                            </Tag>
                          ))}
                          {filters.groups.map((g) => (
                            <Tag
                              key={`g-${g}`}
                              closable
                              color="geekblue"
                              onClose={() =>
                                setFilters({
                                  ...filters,
                                  groups: filters.groups.filter((x) => x !== g),
                                })
                              }
                            >
                              {t('pages.clients.group')}: {g}
                            </Tag>
                          ))}
                          {(filters.expiryFrom || filters.expiryTo) && (
                            <Tag
                              closable
                              color="purple"
                              onClose={() => clearOneFilter('expiryFrom')}
                            >
                              {t('pages.clients.expiryTime')}:{' '}
                              {filters.expiryFrom
                                ? IntlUtil.formatDate(filters.expiryFrom, datepicker)
                                : '…'}
                              {' → '}
                              {filters.expiryTo
                                ? IntlUtil.formatDate(filters.expiryTo, datepicker)
                                : '…'}
                            </Tag>
                          )}
                          {(filters.usageFromGB || filters.usageToGB) && (
                            <Tag
                              closable
                              color="orange"
                              onClose={() => clearOneFilter('usageFromGB')}
                            >
                              {t('pages.clients.traffic')}: {filters.usageFromGB ?? 0}
                              {filters.usageToGB ? `–${filters.usageToGB}` : '+'} GB
                            </Tag>
                          )}
                          {filters.autoRenew && (
                            <Tag closable color="gold" onClose={() => clearOneFilter('autoRenew')}>
                              {t('pages.clients.renew')}:{' '}
                              {filters.autoRenew === 'on' ? t('enabled') : t('disabled')}
                            </Tag>
                          )}
                          {filters.hasTgId && (
                            <Tag closable onClose={() => clearOneFilter('hasTgId')}>
                              {t('pages.clients.telegramId')}:{' '}
                              {filters.hasTgId === 'yes'
                                ? t('pages.clients.has')
                                : t('pages.clients.hasNot')}
                            </Tag>
                          )}
                          {filters.hasComment && (
                            <Tag closable onClose={() => clearOneFilter('hasComment')}>
                              {t('pages.clients.comment')}:{' '}
                              {filters.hasComment === 'yes'
                                ? t('pages.clients.has')
                                : t('pages.clients.hasNot')}
                            </Tag>
                          )}
                        </div>
                      )}

                      {!isMobile ? (
                        <div className="clients-table">
                          <ClientsDesktopTable
                            columns={columns}
                            components={tableComponents}
                            dataSource={sortedClients}
                            loading={transitioning}
                            rowKey="email"
                            rowSelection={rowSelection}
                            rowClassName={rowClassName}
                            onRow={onRow}
                            pagination={tablePagination}
                            size="small"
                            tableLayout="fixed"
                            scroll={tableScroll}
                            onChange={onTableChange}
                            locale={tableLocale}
                          />
                        </div>
                      ) : (
                        <Spin aria-live="off" spinning={transitioning}>
                          <div className="client-cards">
                            {filteredClients.length > 0 && (
                              <div className="card-bulk-bar">
                                <Checkbox
                                  checked={pageAllSelected}
                                  indeterminate={pageSomeSelected}
                                  onChange={(e) => selectPage(e.target.checked)}
                                >
                                  {t('pages.clients.selectAll')}
                                </Checkbox>
                                {selectedRowKeys.length > 0 && (
                                  <span className="bulk-count">{selectedRowKeys.length}</span>
                                )}
                              </div>
                            )}
                            {filteredClients.length === 0 && (
                              <div className="card-empty">
                                <TeamOutlined aria-hidden style={{ fontSize: 28, opacity: 0.5 }} />
                                <div>{t('noData')}</div>
                              </div>
                            )}
                            {filteredClients.length > 0 && (
                              <div className="card-pagination">
                                <Pagination
                                  current={currentPage}
                                  pageSize={tablePageSize}
                                  total={filtered}
                                  showSizeChanger={filtered > 10 ? { showSearch: false } : false}
                                  pageSizeOptions={['10', '25', '50', '100', '200']}
                                  hideOnSinglePage={filtered <= tablePageSize}
                                  size="small"
                                  showTotal={(n) => `${n}`}
                                  onChange={(p, s) => {
                                    setCurrentPage(p);
                                    if (s && s !== tablePageSize) setPageSizeChoice(s);
                                  }}
                                />
                              </div>
                            )}
                            {filteredClients.map((row) => {
                              const bucket = clientBucket(row);
                              const cardClass = ['client-card'];
                              if (selectedRowKeys.includes(row.email))
                                cardClass.push('is-selected');
                              if (bucket === 'depleted' || bucket === 'expiring')
                                cardClass.push(`is-${bucket}`);
                              return (
                                // Mouse shortcut only: the card's info button stays the keyboard path.
                                // oxlint-disable-next-line jsx-a11y/no-static-element-interactions, jsx-a11y/click-events-have-key-events
                                <div
                                  key={row.email}
                                  className={cardClass.join(' ')}
                                  onClick={(e) => {
                                    if (isRowInfoClick(e)) onShowInfo(row.email);
                                  }}
                                >
                                  <div className="card-head">
                                    <Checkbox
                                      checked={selectedRowKeys.includes(row.email)}
                                      onChange={(e) => toggleSelect(row.email, e.target.checked)}
                                    />
                                    {row.enable && bucket !== 'depleted' && isOnline(row.email) ? (
                                      <span className="online-dot" style={{ marginInlineEnd: 0 }} />
                                    ) : (
                                      <Badge status={bucketBadgeStatus(bucket)} />
                                    )}
                                    <span className="tag-name">{row.email}</span>
                                    {bucket === 'depleted' && (
                                      <Tag color="red" className="status-tag">
                                        {t('depleted')}
                                      </Tag>
                                    )}
                                    {bucket === 'expiring' && (
                                      <Tag color="orange" className="status-tag">
                                        {t('depletingSoon')}
                                      </Tag>
                                    )}
                                    <div className="card-actions">
                                      <Tooltip title={t('pages.clients.clientInfo')}>
                                        <Button
                                          type="text"
                                          size="small"
                                          className="row-action-trigger"
                                          icon={<InfoCircleOutlined aria-hidden />}
                                          aria-label={t('pages.clients.clientInfo')}
                                          onClick={() => onShowInfo(row.email)}
                                        />
                                      </Tooltip>
                                      <Switch
                                        checked={!!row.enable}
                                        size="small"
                                        loading={togglingEmail === row.email}
                                        aria-label={t('pages.clients.enabled')}
                                        onChange={(next) => onToggleEnable(row, next)}
                                      />
                                      <Dropdown
                                        trigger={['click']}
                                        placement="bottomRight"
                                        menu={{
                                          items: [
                                            {
                                              key: 'qr',
                                              label: (
                                                <>
                                                  <QrcodeOutlined aria-hidden />{' '}
                                                  {t('pages.clients.qrCode')}
                                                </>
                                              ),
                                              onClick: () => onShowQr(row.email),
                                            },
                                            {
                                              key: 'reset',
                                              label: (
                                                <>
                                                  <RetweetOutlined aria-hidden />{' '}
                                                  {t('pages.inbounds.resetTraffic')}
                                                </>
                                              ),
                                              onClick: () => onResetTraffic(row.email),
                                            },
                                            {
                                              key: 'set-expiry',
                                              label: (
                                                <>
                                                  <CalendarOutlined aria-hidden />{' '}
                                                  {t('pages.clients.setExpiry')}
                                                </>
                                              ),
                                              onClick: () => onSetExpiry(row.email),
                                            },
                                            {
                                              key: 'edit',
                                              label: (
                                                <>
                                                  <EditOutlined aria-hidden /> {t('edit')}
                                                </>
                                              ),
                                              onClick: () => onEdit(row.email),
                                            },
                                            {
                                              key: 'clone',
                                              label: (
                                                <>
                                                  <CopyOutlined aria-hidden />{' '}
                                                  {t('pages.inbounds.clone')}
                                                </>
                                              ),
                                              onClick: () => onClone(row.email),
                                            },
                                            {
                                              key: 'delete',
                                              danger: true,
                                              label: (
                                                <>
                                                  <DeleteOutlined aria-hidden /> {t('delete')}
                                                </>
                                              ),
                                              onClick: () => onDelete(row.email),
                                            },
                                          ],
                                        }}
                                      >
                                        <Button
                                          type="text"
                                          size="small"
                                          className="row-action-trigger"
                                          icon={<MoreOutlined aria-hidden />}
                                          aria-label={t('more')}
                                        />
                                      </Dropdown>
                                    </div>
                                  </div>
                                  <ClientCardComment comment={row.comment} />
                                  <ClientTrafficCell
                                    compact
                                    up={row.traffic?.up}
                                    down={row.traffic?.down}
                                    total={row.totalGB}
                                    enabled={row.enable}
                                    trafficDiff={trafficDiff}
                                  />
                                  {(() => {
                                    const speed = clientSpeed[row.email];
                                    if (!isActiveSpeed(speed)) return null;
                                    return (
                                      <div className="client-card-speed">
                                        <ClientSpeedTag speed={speed} />
                                      </div>
                                    );
                                  })()}
                                </div>
                              );
                            })}
                          </div>
                        </Spin>
                      )}
                    </Card>
                  </Col>
                </Row>
              )}
            </Spin>
          </Layout.Content>
        </Layout>

        <LazyMount when={formOpen}>
          <ClientFormModal
            key={formSession.id}
            open={formOpen}
            mode={formSession.mode}
            cloneOf={formSession.cloneOf}
            client={formSession.client}
            attachedIds={formSession.attachedIds}
            attachedExternalLinks={formSession.externalLinks}
            attachedWhitelistIds={formSession.whitelistProfileIds}
            tunnelAllowedIPs={formSession.tunnelAllowedIPs}
            inbounds={inbounds}
            tgBotEnable={tgBotEnable}
            groups={allGroups}
            save={onSave}
            resetTraffic={resetTraffic}
            onOpenChange={onFormOpenChange}
          />
        </LazyMount>
        <LazyMount when={infoOpen}>
          <ClientInfoModal
            open={infoOpen}
            client={infoClient}
            inboundsById={inboundsById}
            tunnelAllowedIPs={viewingTunnelAllowedIPs}
            isOnline={infoClient ? isOnline(infoClient.email) : false}
            subSettings={subSettings}
            hosts={hosts}
            onOpenChange={setInfoOpen}
          />
        </LazyMount>
        <LazyMount when={qrOpen}>
          <ClientQrModal
            open={qrOpen}
            client={qrClient}
            inboundsById={inboundsById}
            tunnelAllowedIPs={viewingTunnelAllowedIPs}
            subSettings={subSettings}
            hosts={hosts}
            onOpenChange={setQrOpen}
          />
        </LazyMount>
        <LazyMount when={bulkAddOpen}>
          <ClientBulkAddModal
            open={bulkAddOpen}
            inbounds={inbounds}
            groups={allGroups}
            onOpenChange={setBulkAddOpen}
            onSaved={() => setBulkAddOpen(false)}
          />
        </LazyMount>
        <LazyMount when={bulkAdjustOpen}>
          <ClientBulkAdjustModal
            open={bulkAdjustOpen}
            count={selectedRowKeys.length}
            onOpenChange={setBulkAdjustOpen}
            onSubmit={async (addDays, addBytes, flow, limitHwid, adTag, externalLinks) => {
              const msg = await bulkAdjust(
                [...selectedRowKeys],
                addDays,
                addBytes,
                flow,
                limitHwid,
                adTag,
                externalLinks,
              );
              if (msg?.success) {
                setSelectedRowKeys([]);
                return msg.obj ?? { adjusted: 0 };
              }
              return null;
            }}
          />
        </LazyMount>
        <LazyMount when={subLinksOpen}>
          <SubLinksModal
            open={subLinksOpen}
            emails={selectedRowKeys}
            clients={selectedClients}
            subSettings={subSettings}
            onOpenChange={setSubLinksOpen}
          />
        </LazyMount>
        <LazyMount when={bulkGroupOpen}>
          <BulkAddToGroupModal
            open={bulkGroupOpen}
            count={selectedRowKeys.length}
            groups={allGroups}
            onOpenChange={setBulkGroupOpen}
            onSubmit={async (group) => {
              const msg = await bulkAddToGroup([...selectedRowKeys], group);
              if (msg?.success) {
                setSelectedRowKeys([]);
                return (msg.obj as { affected?: number } | undefined) ?? { affected: 0 };
              }
              return null;
            }}
          />
        </LazyMount>
        <LazyMount when={bulkAttachOpen}>
          <BulkAttachInboundsModal
            open={bulkAttachOpen}
            count={selectedRowKeys.length}
            inbounds={inbounds}
            onOpenChange={setBulkAttachOpen}
            onSubmit={async (inboundIds) => {
              const msg = await bulkAttach([...selectedRowKeys], inboundIds);
              if (msg?.success) {
                setSelectedRowKeys([]);
                return msg.obj ?? { attached: [], skipped: [], errors: [] };
              }
              return null;
            }}
          />
        </LazyMount>
        <LazyMount when={bulkDetachOpen}>
          <BulkDetachInboundsModal
            open={bulkDetachOpen}
            count={selectedRowKeys.length}
            inbounds={inbounds}
            onOpenChange={setBulkDetachOpen}
            onSubmit={async (inboundIds) => {
              const msg = await bulkDetach([...selectedRowKeys], inboundIds);
              if (msg?.success) {
                setSelectedRowKeys([]);
                return msg.obj ?? { detached: [], skipped: [], errors: [] };
              }
              return null;
            }}
          />
        </LazyMount>
        <LazyMount when={filterDrawerOpen}>
          <FilterDrawer
            open={filterDrawerOpen}
            onOpenChange={setFilterDrawerOpen}
            filters={filters}
            onChange={setFilters}
            inbounds={inbounds}
            protocols={protocolOptions}
            groups={groupOptions}
            nodes={nodes}
          />
        </LazyMount>
        <LazyMount when={textOpen}>
          <TextModal
            open={textOpen}
            onClose={() => setTextOpen(false)}
            title={textTitle}
            content={textContent}
            fileName={textFileName}
            json
          />
        </LazyMount>
        <LazyMount when={promptOpen}>
          <PromptModal
            open={promptOpen}
            onClose={() => setPromptOpen(false)}
            title={promptTitle}
            okText={promptOkText}
            initialValue={promptInitial}
            loading={promptLoading}
            json
            onConfirm={onPromptConfirm}
          />
        </LazyMount>
      </Layout>
    </ConfigProvider>
  );
}

function bucketChipLabel(b: string, t: (k: string) => string): string {
  switch (b) {
    case 'active':
      return t('subscription.active');
    case 'expiring':
      return t('depletingSoon');
    case 'depleted':
      return t('depleted');
    case 'deactive':
      return t('disabled');
    case 'online':
      return t('online');
    default:
      return b;
  }
}
