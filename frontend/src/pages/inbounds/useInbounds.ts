import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';

import { invalidateInboundQueries } from '@/api/inboundInvalidation';
import { HttpUtil } from '@/utils';
import { fetchInboundDetail } from '@/api/inboundInfo';
import { parseMsg } from '@/utils/zodValidate';
import { DBInbound, coerceInboundJsonField } from '@/models/dbinbound';
import type { ClientStats, DBInboundInit } from '@/models/dbinbound';
import { Protocols } from '@/schemas/primitives';
import { setDatepicker } from '@/hooks/useDatepicker';
import { keys } from '@/api/queryKeys';
import { SlimInboundListSchema, LastOnlineMapSchema } from '@/schemas/inbound';
import { OnlinesSchema, OnlineByNodeSchema, ActiveInboundsByNodeSchema } from '@/schemas/client';
import { DefaultsPayloadSchema, type DefaultsPayload } from '@/schemas/defaults';
import type { InboundSummaryCounts } from '@/generated/types';

import { sameCounters } from '@/hooks/useLiveCounters';
import type { InboundSpeedEntry } from './list/types';
import { summaryToInbound, useInboundSummary } from './summaryQuery';
import { TRAFFIC_POLL_INTERVAL_S } from '@/lib/traffic/poll-interval';

export interface SubSettings {
  enable: boolean;
  subTitle: string;
  subURI: string;
  subJsonURI: string;
  subJsonEnable: boolean;
  // Configured public host (Sub Domain, else Web Domain) used as the share/QR
  // link host when the panel is reached on a loopback address. Empty if neither
  // is set.
  publicHost: string;
}

type DBInboundInstance = InstanceType<typeof DBInbound>;

// Speed is delta-derived, so it can't be recomputed until the first poll after
// mount; navigating away and back would otherwise blank the column for up to one
// poll. Cache the last speed map across mounts (module scope) and reseed from it
// while recent, so returning to the page shows the last throughput immediately
// and the next poll refreshes it.
const SPEED_CACHE_TTL_MS = 15000;
let inboundSpeedCache: { at: number; data: Record<number, InboundSpeedEntry> } = {
  at: 0,
  data: {},
};

interface TrafficDelta {
  Tag: string;
  Up: number;
  Down: number;
  IsInbound?: boolean;
}

interface ClientRollup {
  clients: number;
  active: string[];
  deactive: string[];
  depleted: string[];
  expiring: string[];
  online: string[];
  onlineAttribution: 'pending' | 'unavailable' | 'inbound' | 'node' | 'unsupported';
  comments: Map<string, string>;
  summary?: InboundSummaryCounts;
  onlineTotal?: number | null;
}

interface CachedClientRollup {
  base: ClientRollup;
  refreshAt: number;
  online?: { emails?: Set<string>; result: ClientRollup };
}

interface EnableToggle {
  seq: number;
  enable: boolean;
}

function withEnable(row: DBInboundInstance, enable = row.enable): DBInboundInstance {
  if (row.enable === enable) return row;
  const next = new DBInbound(row as DBInboundInit);
  next.enable = enable;
  return next;
}

const EMPTY_ONLINE: string[] = [];
const EMPTY_ROLLUPS: Record<number, ClientRollup> = {};

const TRACKED_PROTOCOLS: readonly string[] = [
  Protocols.VMESS,
  Protocols.VLESS,
  Protocols.TROJAN,
  Protocols.SHADOWSOCKS,
  Protocols.HYSTERIA,
  Protocols.WIREGUARD,
  Protocols.MTPROTO,
  Protocols.AMNEZIAWG,
  Protocols.TUIC,
  Protocols.MASQUE,
];

async function fetchSlimInbounds(): Promise<unknown[]> {
  const msg = await HttpUtil.get('/panel/api/inbounds/list/slim', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch inbounds');
  const validated = parseMsg(msg, SlimInboundListSchema, 'inbounds/list/slim');
  return Array.isArray(validated.obj) ? validated.obj : [];
}

async function fetchOnlineClients(): Promise<string[]> {
  const msg = await HttpUtil.post('/panel/api/clients/onlines', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch onlines');
  const validated = parseMsg(msg, OnlinesSchema, 'clients/onlines');
  return Array.isArray(validated.obj) ? validated.obj : [];
}

// Online emails grouped by the panelGuid of the node that physically hosts each
// client, used to scope the per-inbound online rollup so a client online on one
// node is not shown online on every node's inbounds — and a client on a
// sub-node is attributed to that sub-node, not the node it syncs through (#4983).
async function fetchOnlineClientsByGuid(signal?: AbortSignal): Promise<Record<string, string[]>> {
  const msg = await HttpUtil.post('/panel/api/clients/onlinesByGuid', undefined, {
    silent: true,
    signal,
  });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch onlinesByGuid');
  const validated = parseMsg(msg, OnlineByNodeSchema, 'clients/onlinesByGuid');
  return validated.obj && typeof validated.obj === 'object'
    ? (validated.obj as Record<string, string[]>)
    : {};
}

// Inbound tags that carried traffic recently, grouped by node (local = key 0).
// Pairs with the per-node online map so a client attached to several inbounds
// is only marked online on the ones that actually moved bytes — Xray's
// user-level stat can't attribute traffic to a single inbound on its own.
async function fetchActiveInboundsByNode(): Promise<Record<string, string[] | null>> {
  const msg = await HttpUtil.post('/panel/api/clients/activeInbounds', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch activeInbounds');
  const validated = parseMsg(msg, ActiveInboundsByNodeSchema, 'clients/activeInbounds');
  return validated.obj && typeof validated.obj === 'object'
    ? (validated.obj as Record<string, string[] | null>)
    : {};
}

function toGuidOnlineMap(data: Record<string, string[]>): Map<string, Set<string>> {
  const map = new Map<string, Set<string>>();
  for (const [key, emails] of Object.entries(data)) {
    if (!Array.isArray(emails)) continue;
    map.set(key, new Set(emails));
  }
  return map;
}

function toActiveInboundMap(
  data: Record<string, string[] | null>,
): Map<string, Set<string> | null> {
  const map = new Map<string, Set<string> | null>();
  for (const [guid, tags] of Object.entries(data)) {
    if (tags === null) map.set(guid, null);
    else if (Array.isArray(tags)) map.set(guid, new Set(tags));
  }
  return map;
}

function reuseGuidSets<T extends Set<string> | null>(
  previous: Map<string, T>,
  next: Map<string, T>,
): Map<string, T> {
  let changed = previous.size !== next.size;
  for (const [guid, set] of next) {
    const prior = previous.get(guid);
    if (prior === set) continue;
    let same = !!prior && !!set && prior.size === set.size;
    if (same && prior && set) {
      for (const value of set) {
        if (!prior.has(value)) {
          same = false;
          break;
        }
      }
    }
    if (same && prior) {
      next.set(guid, prior);
    } else {
      changed = true;
    }
  }
  return changed ? next : previous;
}

async function fetchLastOnlineMap(): Promise<Record<string, number>> {
  const msg = await HttpUtil.post('/panel/api/clients/lastOnline', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch lastOnline');
  const validated = parseMsg(msg, LastOnlineMapSchema, 'clients/lastOnline');
  return validated.obj && typeof validated.obj === 'object' ? validated.obj : {};
}

async function fetchDefaultSettings(): Promise<DefaultsPayload> {
  const msg = await HttpUtil.post('/panel/api/setting/defaultSettings', undefined, {
    silent: true,
  });
  if (!msg?.success || msg.obj == null) throw new Error(msg?.msg || 'Failed to fetch defaults');
  return DefaultsPayloadSchema.parse(msg.obj);
}

export function useInbounds(summaryMode = false, onSummaryReset?: () => void) {
  const queryClient = useQueryClient();
  const summaryQuery = useInboundSummary(summaryMode, onSummaryReset);

  const slimQuery = useQuery({
    queryKey: keys.inbounds.slim(),
    queryFn: fetchSlimInbounds,
    enabled: !summaryMode,
    staleTime: Infinity,
  });

  const onlinesQuery = useQuery({
    queryKey: keys.clients.onlines(),
    queryFn: fetchOnlineClients,
    enabled: !summaryMode,
    staleTime: Infinity,
  });

  const onlinesByGuidQuery = useQuery({
    queryKey: keys.clients.onlinesByGuid(),
    queryFn: ({ signal }) => fetchOnlineClientsByGuid(signal),
    enabled: !summaryMode,
    staleTime: Infinity,
  });

  const activeInboundsQuery = useQuery({
    queryKey: keys.clients.activeInbounds(),
    queryFn: fetchActiveInboundsByNode,
    enabled: !summaryMode,
    staleTime: Infinity,
  });

  const lastOnlineQuery = useQuery({
    queryKey: keys.clients.lastOnline(),
    queryFn: fetchLastOnlineMap,
    enabled: !summaryMode,
    staleTime: Infinity,
  });

  const defaultsQuery = useQuery({
    queryKey: keys.settings.defaults(),
    queryFn: fetchDefaultSettings,
    staleTime: Infinity,
  });

  const defaults = defaultsQuery.data ?? {};
  const expireDiff = (defaults.expireDiff ?? 0) * 86400000;
  const trafficDiff = (defaults.trafficDiff ?? 0) * 1073741824;
  const tgBotEnable = !!defaults.tgBotEnable;
  const ipLimitEnable = !!defaults.ipLimitEnable;
  const pageSize = defaults.pageSize ?? 0;
  const datepicker = (defaults.datepicker as 'gregorian' | 'jalalian') || 'gregorian';

  const subSettings: SubSettings = useMemo(
    () => ({
      enable: !!defaults.subEnable,
      subTitle: defaults.subTitle || '',
      subURI: defaults.subURI || '',
      subJsonURI: defaults.subJsonURI || '',
      subJsonEnable: !!defaults.subJsonEnable,
      publicHost: defaults.subDomain || defaults.webDomain || '',
    }),
    [
      defaults.subEnable,
      defaults.subTitle,
      defaults.subURI,
      defaults.subJsonURI,
      defaults.subJsonEnable,
      defaults.subDomain,
      defaults.webDomain,
    ],
  );

  useEffect(() => {
    if (defaults.datepicker) setDatepicker(datepicker);
  }, [datepicker, defaults.datepicker]);

  // serverInbounds mirrors the slim query data wrapped as DBInbound instances. The
  // WS handlers rebuild only the rows they touch, so no refetch is needed.
  const [serverInbounds, setServerInbounds] = useState<DBInboundInstance[]>([]);
  const [inboundGeneration, setInboundGeneration] = useState(0);
  const serverInboundsRef = useRef<DBInboundInstance[]>([]);
  useEffect(() => {
    serverInboundsRef.current = serverInbounds;
  });

  // A toggle awaiting its response is laid over the server rows, so dropping it
  // on failure reveals whatever the server reported in the meantime.
  const [pendingEnable, setPendingEnable] = useState<Record<number, EnableToggle>>({});
  const toggleSeqRef = useRef(0);
  const appliedToggleRef = useRef(new Map<number, number>());
  const dbInbounds = useMemo(() => {
    if (Object.keys(pendingEnable).length === 0) return serverInbounds;
    return serverInbounds.map((row) => withEnable(row, pendingEnable[row.id]?.enable));
  }, [serverInbounds, pendingEnable]);

  const [inboundSpeed, setInboundSpeed] = useState<Record<number, InboundSpeedEntry>>(() =>
    Date.now() - inboundSpeedCache.at < SPEED_CACHE_TTL_MS ? inboundSpeedCache.data : {},
  );
  useEffect(() => {
    inboundSpeedCache = { at: Date.now(), data: inboundSpeed };
  }, [inboundSpeed]);

  const [onlineClients, setOnlineClients] = useState<string[]>([]);

  // Online emails keyed by the hosting node's panelGuid. The rollup reads this
  // so each inbound only counts clients online on the node that physically
  // hosts it, attributing a sub-node's clients to that sub-node (#4983).
  const [onlineByGuid, setOnlineByGuid] = useState<Map<string, Set<string>>>(() => new Map());

  // An explicit empty set is an idle node. A missing set has no usable activity sample.
  const [activeByGuid, setActiveByGuid] = useState<Map<string, Set<string> | null>>(
    () => new Map(),
  );
  const onlinePending = onlinesByGuidQuery.isPending || activeInboundsQuery.isPending;
  const onlineAttributionError = onlinesByGuidQuery.isError || activeInboundsQuery.isError;
  const [retryingOnlineAttribution, setRetryingOnlineAttribution] = useState(false);

  async function retryOnlineAttribution() {
    setRetryingOnlineAttribution(true);
    try {
      await Promise.all([
        onlinesByGuidQuery.isError && onlinesByGuidQuery.refetch({ cancelRefetch: false }),
        activeInboundsQuery.isError && activeInboundsQuery.refetch({ cancelRefetch: false }),
      ]);
    } finally {
      setRetryingOnlineAttribution(false);
    }
  }

  const [lastOnlineMap, setLastOnlineMap] = useState<Record<string, number>>({});

  const rollupClients = useCallback(
    (dbInbound: DBInboundInstance, now: number): CachedClientRollup => {
      const clientStats = Array.isArray((dbInbound as { clientStats?: unknown }).clientStats)
        ? (
            dbInbound as unknown as {
              clientStats: {
                email: string;
                total: number;
                up: number;
                down: number;
                expiryTime: number;
              }[];
            }
          ).clientStats
        : [];
      const settings = coerceInboundJsonField(dbInbound.settings) as {
        clients?: { email?: string; enable?: boolean; comment?: string }[];
      };
      const clients = Array.isArray(settings.clients) ? settings.clients : [];
      const active: string[] = [];
      const deactive: string[] = [];
      const depleted: string[] = [];
      const expiring: string[] = [];
      const comments = new Map<string, string>();
      let refreshAt = Infinity;

      if (dbInbound.enable) {
        const statsByEmail = new Map<
          string,
          { email: string; total: number; up: number; down: number; expiryTime: number }
        >();
        for (const stats of clientStats) {
          if (stats.email) statsByEmail.set(stats.email.toLowerCase(), stats);
        }
        for (const client of clients) {
          if (client.comment && client.email) comments.set(client.email, client.comment);
          if (!client.email) continue;
          const stats = statsByEmail.get(client.email.toLowerCase());
          const exhausted =
            stats != null && stats.total > 0 && stats.up + stats.down >= stats.total;
          const expired = stats != null && stats.expiryTime > 0 && stats.expiryTime <= now;
          if (expired || exhausted) {
            depleted.push(client.email);
            continue;
          }
          if (stats && stats.expiryTime > now) refreshAt = Math.min(refreshAt, stats.expiryTime);
          if (!client.enable) {
            deactive.push(client.email);
            continue;
          }
          active.push(client.email);
          if (stats) {
            const expiringSoon =
              (stats.expiryTime > 0 && stats.expiryTime - now < expireDiff) ||
              (stats.total > 0 && stats.total - (stats.up + stats.down) < trafficDiff);
            if (expiringSoon) expiring.push(client.email);
            if (stats.expiryTime > now && !expiringSoon && expireDiff > 0) {
              refreshAt = Math.min(refreshAt, Math.floor(stats.expiryTime - expireDiff) + 1);
            }
          }
        }
      } else {
        for (const client of clients) {
          if (client.email) deactive.push(client.email);
        }
      }

      return {
        base: {
          clients: clients.length,
          active,
          deactive,
          depleted,
          expiring,
          online: EMPTY_ONLINE,
          onlineAttribution: 'inbound',
          comments,
        },
        refreshAt,
      };
    },
    [expireDiff, trafficDiff],
  );

  const rollupCache = useMemo(
    () => ({ rows: new WeakMap<DBInboundInstance, CachedClientRollup>(), compute: rollupClients }),
    [rollupClients],
  );

  // The WebSocket subscription keeps the callback installed at mount.
  const rollupCacheRef = useRef(rollupCache);
  useLayoutEffect(() => {
    rollupCacheRef.current = rollupCache;
  }, [rollupCache]);

  const rollupForInbound = useCallback(
    (dbInbound: DBInboundInstance, now = Date.now()) => {
      if (!TRACKED_PROTOCOLS.includes(dbInbound.protocol)) return undefined;
      let rollup = rollupCache.rows.get(dbInbound);
      if (rollup === undefined || now >= rollup.refreshAt) {
        rollup = rollupCache.compute(dbInbound, now);
        rollupCache.rows.set(dbInbound, rollup);
      }

      // Scope the report to the node that physically hosts this inbound.
      const guid =
        dbInbound.originNodeGuid || (dbInbound.nodeId != null ? `node:${dbInbound.nodeId}` : '');
      const nodeOnline = onlineByGuid.get(guid);
      const activeForNode = activeByGuid.get(guid);
      let attribution: ClientRollup['onlineAttribution'] = onlinePending
        ? 'pending'
        : 'unavailable';
      let inboundActive = false;
      if (!dbInbound.enable) {
        attribution = 'inbound';
      } else if (activeForNode === null) {
        attribution = nodeOnline === undefined ? 'unsupported' : 'node';
        inboundActive = true;
      } else if (nodeOnline !== undefined && activeForNode !== undefined && dbInbound.tag) {
        inboundActive = activeForNode.has(dbInbound.tag);
        // A partial report only vouches for the listed sidecar inbounds.
        if (inboundActive || !activeForNode.has('\0')) attribution = 'inbound';
      }

      const emails = inboundActive && nodeOnline?.size ? nodeOnline : undefined;
      const cached = rollup.online;
      if (cached && cached.emails === emails && cached.result.onlineAttribution === attribution) {
        return cached.result;
      }

      const matched = emails
        ? rollup.base.active.filter((email) => emails.has(email))
        : EMPTY_ONLINE;
      const result =
        matched.length || attribution !== rollup.base.onlineAttribution
          ? { ...rollup.base, online: matched, onlineAttribution: attribution }
          : rollup.base;
      rollup.online = { emails, result };
      return result;
    },
    [rollupCache, activeByGuid, onlineByGuid, onlinePending],
  );

  const largeList = useMemo(
    () =>
      dbInbounds.reduce((size, row) => {
        const settings = row.settings;
        const objectClients =
          settings && typeof settings === 'object' && !Array.isArray(settings)
            ? settings.clients
            : undefined;
        return (
          size +
          (typeof settings === 'string' ? settings.length : 0) +
          (Array.isArray(objectClients) ? objectClients.length * 64 : 0) +
          (Array.isArray(row.clientStats) ? row.clientStats.length * 100 : 0)
        );
      }, 0) >
      256 * 1024,
    [dbInbounds],
  );
  type RollupWork = {
    generation: number;
    rows: DBInboundInstance[];
    collect: typeof rollupForInbound;
  };
  const [scheduled, setScheduled] = useState<RollupWork>();
  const [computed, setComputed] = useState<{
    work: RollupWork;
    counts: Record<number, ClientRollup>;
  }>();

  // Finish live snapshots before coalescing queued pushes. Structural changes
  // supersede in-flight work immediately and invalidate its published counts.
  if (!largeList) {
    if (scheduled) setScheduled(undefined);
    if (computed) setComputed(undefined);
  } else if (
    !scheduled ||
    scheduled.generation !== inboundGeneration ||
    (computed?.work === scheduled &&
      (scheduled.rows !== dbInbounds || scheduled.collect !== rollupForInbound))
  ) {
    setScheduled({ generation: inboundGeneration, rows: dbInbounds, collect: rollupForInbound });
  }

  useEffect(() => {
    if (!scheduled) return;
    const work = scheduled;
    const counts: Record<number, ClientRollup> = {};
    const now = Date.now();
    let index = 0;
    let timer: ReturnType<typeof setTimeout>;
    function computeSlice() {
      const end = performance.now() + 8;
      do {
        const row = work.rows[index++];
        const rollup = work.collect(row, now);
        if (rollup) counts[row.id] = rollup;
      } while (index < work.rows.length && performance.now() < end);
      if (index < work.rows.length) {
        timer = setTimeout(computeSlice, 0);
      } else {
        setComputed({ work, counts });
      }
    }
    timer = setTimeout(computeSlice, 0);
    return () => clearTimeout(timer);
  }, [scheduled]);

  const syncCounts = useMemo(() => {
    if (largeList) return EMPTY_ROLLUPS;
    const counts: Record<number, ClientRollup> = {};
    for (const row of dbInbounds) {
      const rollup = rollupForInbound(row);
      if (rollup) counts[row.id] = rollup;
    }
    return counts;
  }, [largeList, dbInbounds, rollupForInbound]);
  // Online and counter updates can reuse the last rollup while the next slice
  // runs, but a refetch or hydration may have changed the client membership.
  const rollupsReady = !largeList || computed?.work.generation === inboundGeneration;
  const legacyCount = largeList
    ? ((rollupsReady ? computed?.counts : undefined) ?? EMPTY_ROLLUPS)
    : syncCounts;
  const summaryCounts = useMemo(() => {
    const counts: Record<number, ClientRollup> = {};
    for (const row of summaryQuery.data ?? []) {
      if (!TRACKED_PROTOCOLS.includes(row.protocol)) continue;
      counts[row.id] = {
        clients: row.counts.total,
        active: EMPTY_ONLINE,
        deactive: EMPTY_ONLINE,
        depleted: EMPTY_ONLINE,
        expiring: EMPTY_ONLINE,
        online: EMPTY_ONLINE,
        onlineAttribution: summaryQuery.isRefetchError ? 'unavailable' : row.onlineAttribution,
        comments: new Map(),
        summary: row.counts,
        onlineTotal: summaryQuery.isRefetchError ? null : row.online,
      };
    }
    return counts;
  }, [summaryQuery.data, summaryQuery.isRefetchError]);
  const clientCount = summaryMode ? summaryCounts : legacyCount;

  // Adopting fetched data during render (rather than in an effect) keeps the
  // list from painting one frame of the previous data after a refetch.
  const [syncedSlim, setSyncedSlim] = useState<unknown>();
  const listData = summaryMode ? summaryQuery.data : slimQuery.data;
  if ((summaryMode || listData) && listData !== syncedSlim) {
    setSyncedSlim(listData);
    setInboundGeneration((generation) => generation + 1);
    setServerInbounds(
      summaryQuery.data && summaryMode
        ? summaryQuery.data.map(summaryToInbound)
        : ((listData ?? []) as { protocol: string; id: number }[]).map((row) => new DBInbound(row)),
    );
  }

  const [syncedOnlines, setSyncedOnlines] = useState<unknown>();
  if (onlinesQuery.data && onlinesQuery.data !== syncedOnlines) {
    setSyncedOnlines(onlinesQuery.data);
    setOnlineClients(onlinesQuery.data);
  }

  const [syncedOnlinesByGuid, setSyncedOnlinesByGuid] = useState<unknown>();
  if (onlinesByGuidQuery.data && onlinesByGuidQuery.data !== syncedOnlinesByGuid) {
    setSyncedOnlinesByGuid(onlinesByGuidQuery.data);
    setOnlineByGuid(toGuidOnlineMap(onlinesByGuidQuery.data));
  }

  const [syncedActiveInbounds, setSyncedActiveInbounds] = useState<unknown>();
  if (activeInboundsQuery.data && activeInboundsQuery.data !== syncedActiveInbounds) {
    setSyncedActiveInbounds(activeInboundsQuery.data);
    setActiveByGuid(toActiveInboundMap(activeInboundsQuery.data));
  }

  const [syncedLastOnline, setSyncedLastOnline] = useState<unknown>();
  if (lastOnlineQuery.data && lastOnlineQuery.data !== syncedLastOnline) {
    setSyncedLastOnline(lastOnlineQuery.data);
    setLastOnlineMap(lastOnlineQuery.data);
  }

  const listQuery = summaryMode ? summaryQuery : slimQuery;
  const fetched = listQuery.data !== undefined || listQuery.isError;
  const fetchError = listQuery.isLoadingError ? listQuery.error.message : '';
  const refreshError = listQuery.isRefetchError ? listQuery.error.message : '';

  const refresh = useCallback(async () => {
    // Invalidate at the inbounds root so both `slim` (this page's list)
    // and `options` (the Clients page's inbound picker) refetch. Without
    // the options bucket, a freshly-created inbound stays invisible in
    // the client add/edit modal until a full page reload. The xray config
    // response carries inboundTags for the routing-rule tag picker, so it
    // needs invalidating too or that list stays stale until a hard refresh.
    await Promise.all([
      invalidateInboundQueries(queryClient),
      queryClient.invalidateQueries({ queryKey: keys.clients.onlines() }),
      queryClient.invalidateQueries({ queryKey: keys.clients.onlinesByGuid() }),
      queryClient.invalidateQueries({ queryKey: keys.clients.activeInbounds() }),
      queryClient.invalidateQueries({ queryKey: keys.clients.lastOnline() }),
      queryClient.invalidateQueries({ queryKey: keys.xray.config() }),
    ]);
  }, [queryClient]);

  // Detail actions use the full inbound without widening the summary cache.
  const hydrateInbound = useCallback(
    async (id: number, signal?: AbortSignal) => {
      const dbInbound = await fetchInboundDetail(id, { signal, silent: !!signal }).catch(
        () => null,
      );
      if (!dbInbound) return null;
      if (summaryMode) return dbInbound;
      setInboundGeneration((generation) => generation + 1);
      setServerInbounds((prev) => {
        const next = prev.map((row) =>
          (row as unknown as { id: number }).id === id ? dbInbound : row,
        );
        serverInboundsRef.current = next;
        return next;
      });
      return dbInbound;
    },
    [summaryMode],
  );

  const setInboundEnable = useCallback(
    async ({ id }: { id: number }, enable: boolean) => {
      toggleSeqRef.current += 1;
      const seq = toggleSeqRef.current;
      setPendingEnable((prev) => ({ ...prev, [id]: { seq, enable } }));
      const formData = new FormData();
      formData.append('enable', String(enable));
      const msg = await HttpUtil.post(`/panel/api/inbounds/setEnable/${id}`, formData).catch(
        () => null,
      );
      // Responses can overtake each other: an older toggle must not undo a newer one.
      if (msg?.success && seq > (appliedToggleRef.current.get(id) ?? 0)) {
        appliedToggleRef.current.set(id, seq);
        const next = serverInboundsRef.current.map((row) =>
          row.id === id ? withEnable(row, enable) : row,
        );
        serverInboundsRef.current = next;
        setServerInbounds(next);
      }
      if (msg?.success) void invalidateInboundQueries(queryClient);
      setPendingEnable((prev) => {
        if (prev[id]?.seq !== seq) return prev;
        const { [id]: _settled, ...rest } = prev;
        return rest;
      });
    },
    [queryClient],
  );

  const loadLastOnline = useCallback(() => {
    void queryClient
      .query({ queryKey: keys.clients.lastOnline(), queryFn: fetchLastOnlineMap })
      .catch(() => {});
  }, [queryClient]);

  const applyTrafficEvent = useCallback(
    (payload: unknown) => {
      if (!payload || typeof payload !== 'object') return;
      const p = payload as {
        traffics?: TrafficDelta[];
        nodeTraffics?: TrafficDelta[];
        onlineClients?: string[];
        onlineByGuid?: Record<string, string[]>;
        activeInbounds?: Record<string, string[] | null>;
        lastOnlineMap?: Record<string, number>;
      };
      if (!summaryMode && Array.isArray(p.onlineClients)) {
        const next = p.onlineClients;
        setOnlineClients((prev) =>
          prev.length === next.length && prev.every((email, i) => email === next[i]) ? prev : next,
        );
      }
      if (!summaryMode && p.onlineByGuid && typeof p.onlineByGuid === 'object') {
        const next = toGuidOnlineMap(p.onlineByGuid);
        setOnlineByGuid((prev) => reuseGuidSets(prev, next));
      }
      if (!summaryMode && p.activeInbounds && typeof p.activeInbounds === 'object') {
        const next = toActiveInboundMap(p.activeInbounds);
        setActiveByGuid((prev) => reuseGuidSets(prev, next));
      }
      if (!summaryMode && p.lastOnlineMap && typeof p.lastOnlineMap === 'object') {
        const updates = p.lastOnlineMap;
        setLastOnlineMap((prev) =>
          Object.entries(updates).every(([email, at]) => prev[email] === at)
            ? prev
            : { ...prev, ...updates },
        );
      }
      // Speed arrives from two independent 5s polls: the local Xray poll sends
      // `traffics` (local inbounds) and the node sync sends `nodeTraffics` (node
      // inbounds). Each replaces speed only within its own scope so the two don't
      // clobber each other; an idle in-scope inbound — absent from its payload —
      // clears instead of showing a stale value.
      const applyTraffics = (
        traffics: TrafficDelta[],
        inScope: (ib: DBInboundInstance) => boolean,
      ) => {
        const byTag = new Map<string, TrafficDelta>();
        for (const tr of traffics) {
          if (!tr || typeof tr.Tag !== 'string') continue;
          if (tr.IsInbound === false) continue;
          byTag.set(tr.Tag, tr);
        }
        // An unchanged tick keeps the map, so the cache effect cannot renew its age.
        inboundSpeedCache.at = Date.now();
        setInboundSpeed((prev) => {
          const next = { ...prev };
          for (const ib of serverInboundsRef.current) {
            if (!inScope(ib)) continue;
            const delta = byTag.get(ib.tag);
            if (delta) {
              next[ib.id] = {
                up: (delta.Up || 0) / TRAFFIC_POLL_INTERVAL_S,
                down: (delta.Down || 0) / TRAFFIC_POLL_INTERVAL_S,
              };
            } else {
              delete next[ib.id];
            }
          }
          return sameCounters(prev, next) ? prev : next;
        });
      };
      if (Array.isArray(p.traffics)) applyTraffics(p.traffics, (ib) => ib.nodeId == null);
      if (Array.isArray(p.nodeTraffics)) applyTraffics(p.nodeTraffics, (ib) => ib.nodeId != null);
    },
    [summaryMode],
  );

  const applyClientStatsEvent = useCallback(
    (payload: unknown) => {
      if (!payload || typeof payload !== 'object') return;
      const p = payload as {
        inbounds?: { id: number; up?: number; down?: number; total?: number; enable?: boolean }[];
        clients?: {
          email: string;
          up?: number;
          down?: number;
          total?: number;
          expiryTime?: number;
          enable?: boolean;
        }[];
      };

      const byId = new Map<
        number,
        { id: number; up?: number; down?: number; total?: number; enable?: boolean }
      >();
      if (Array.isArray(p.inbounds)) {
        for (const row of p.inbounds) {
          if (row && row.id != null) byId.set(row.id, row);
        }
      }
      const byEmail = new Map<
        string,
        {
          email: string;
          up?: number;
          down?: number;
          total?: number;
          expiryTime?: number;
          enable?: boolean;
        }
      >();
      if (!summaryMode && Array.isArray(p.clients)) {
        for (const row of p.clients) {
          if (row && row.email) byEmail.set(row.email, row);
        }
      }
      if (byId.size === 0 && byEmail.size === 0) return;

      // Rows carrying an update are rebuilt rather than patched in place: the
      // derived clientCount only recomputes when a row's identity changes.
      let touched = false;
      const next = serverInboundsRef.current.map((ib) => {
        const upd = byId.get(ib.id);
        const stats = Array.isArray(ib.clientStats) ? ib.clientStats : null;
        let statsTouched = false;
        const nextStats =
          stats && byEmail.size > 0
            ? stats.map((stat) => {
                const su = byEmail.get(stat.email);
                if (!su) return stat;
                const merged = {
                  ...stat,
                  up: typeof su.up === 'number' ? su.up : stat.up,
                  down: typeof su.down === 'number' ? su.down : stat.down,
                  total: typeof su.total === 'number' ? su.total : stat.total,
                  expiryTime: typeof su.expiryTime === 'number' ? su.expiryTime : stat.expiryTime,
                  enable: typeof su.enable === 'boolean' ? su.enable : stat.enable,
                } as ClientStats;
                if (
                  merged.up === stat.up &&
                  merged.down === stat.down &&
                  merged.total === stat.total &&
                  merged.expiryTime === stat.expiryTime &&
                  merged.enable === stat.enable
                ) {
                  return stat;
                }
                statsTouched = true;
                return merged;
              })
            : null;
        // Every push lists all inbounds' totals, so only a row whose numbers moved counts.
        const inboundMoved =
          !!upd &&
          ((typeof upd.up === 'number' && upd.up !== ib.up) ||
            (typeof upd.down === 'number' && upd.down !== ib.down) ||
            (typeof upd.total === 'number' && upd.total !== ib.total) ||
            (!summaryMode && typeof upd.enable === 'boolean' && upd.enable !== ib.enable));
        if (!inboundMoved && !statsTouched) return ib;
        touched = true;
        const row = new DBInbound(ib as DBInboundInit) as DBInboundInstance;
        if (upd) {
          if (typeof upd.up === 'number') row.up = upd.up;
          if (typeof upd.down === 'number') row.down = upd.down;
          if (typeof upd.total === 'number') row.total = upd.total;
          if (!summaryMode && typeof upd.enable === 'boolean') row.enable = upd.enable;
        }
        if (statsTouched && nextStats) row.clientStats = nextStats;
        if (!statsTouched && ib.enable === row.enable) {
          const cache = rollupCacheRef.current.rows;
          const cached = cache.get(ib);
          if (cached) cache.set(row, cached);
        }
        return row;
      });

      if (!touched) return;
      serverInboundsRef.current = next;
      setServerInbounds(next);
    },
    [summaryMode],
  );

  const totals = useMemo(() => {
    let up = 0;
    let down = 0;
    for (const ib of dbInbounds) {
      const rec = ib as unknown as { up?: number; down?: number };
      up += rec.up || 0;
      down += rec.down || 0;
    }
    return { up, down };
  }, [dbInbounds]);

  return {
    fetched,
    fetchError,
    refreshError,
    retryList: listQuery.refetch,
    defaultsReady: defaultsQuery.isSuccess && !defaultsQuery.isFetching,
    defaultsError: defaultsQuery.error?.message ?? '',
    retryDefaults: defaultsQuery.refetch,
    dbInbounds,
    clientCount,
    clientCountsPending: !summaryMode && !rollupsReady,
    onlineAttributionError: !summaryMode && onlineAttributionError,
    retryingOnlineAttribution: !summaryMode && retryingOnlineAttribution,
    retryOnlineAttribution,
    onlineClients,
    lastOnlineMap,
    inboundSpeed,
    totals,
    expireDiff,
    trafficDiff,
    subSettings,
    datepicker,
    tgBotEnable,
    ipLimitEnable,
    pageSize,
    refresh,
    hydrateInbound,
    setInboundEnable,
    loadLastOnline,
    applyTrafficEvent,
    applyClientStatsEvent,
  };
}
