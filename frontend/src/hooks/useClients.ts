import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';

import { invalidateInboundQueries } from '@/api/inboundInvalidation';
import { HttpUtil, Msg } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';
import type { GroupBulkScope, GroupClientSelection } from '@/api/groupClients';
import { keys } from '@/api/queryKeys';
import { clientManagementPath } from '@/api/client-management';
import { markLocalInvalidate } from '@/api/invalidationTracker';
import {
  ClientHydrateSchema,
  ClientPageResponseSchema,
  InboundOptionsSchema,
  OnlinesSchema,
  BulkAdjustResultSchema,
  BulkAttachResultSchema,
  BulkCreateResultSchema,
  BulkDeleteResultSchema,
  BulkSetEnableResultSchema,
  BulkDetachResultSchema,
  DelDepletedResultSchema,
  type ClientHydrate,
  type ClientRecord,
  type ClientTraffic,
  type ClientsSummary,
  type ClientPageResponse,
  type InboundOption,
  type ExternalLink,
  type BulkAdjustResult,
  type BulkAttachResult,
  type BulkCreateResult,
  type BulkDeleteResult,
  type BulkSetEnableResult,
  type BulkDetachResult,
} from '@/schemas/client';
import { defaultSettingsQuery, publicHostOf } from '@/api/queries/defaultSettings';
import { TRAFFIC_POLL_INTERVAL_S } from '@/lib/traffic/poll-interval';
import { ExternalLinksAppendSchema, type ExternalLinkInput } from '@/schemas/external-link';

// One row sent to POST /clients/:email/externalLinks.
export type { ExternalLinkInput } from '@/schemas/external-link';

export type { ClientRecord, ClientTraffic, ClientsSummary, InboundOption, ExternalLink };

const JSON_HEADERS = { headers: { 'Content-Type': 'application/json' } } as const;

interface SubSettings {
  enable: boolean;
  happLinkEnable: boolean;
  subURI: string;
  subJsonURI: string;
  subHappURI: string;
  subJsonEnable: boolean;
  subClashURI: string;
  subClashEnable: boolean;
  publicHost: string;
}

export interface ClientQueryParams {
  page: number;
  pageSize: number;
  search?: string;
  // CSV strings — frontend joins arrays on ',', backend splits the same way.
  filter?: string;
  protocol?: string;
  inbound?: string;
  sort?: string;
  order?: 'ascend' | 'descend';
  expiryFrom?: number;
  expiryTo?: number;
  usageFrom?: number;
  usageTo?: number;
  autoRenew?: 'on' | 'off' | '';
  hasTgId?: 'yes' | 'no' | '';
  hasComment?: 'yes' | 'no' | '';
  group?: string;
}

const DEFAULT_QUERY: ClientQueryParams = { page: 1, pageSize: 25 };
const DEFAULT_SUMMARY: ClientsSummary = {
  total: 0,
  active: 0,
  onlineCount: 0,
  depletedCount: 0,
  expiringCount: 0,
  deactiveCount: 0,
  online: [],
  depleted: [],
  expiring: [],
  deactive: [],
};

export interface ClientSpeedEntry {
  up: number;
  down: number;
}

type ClientSpeedSource = 'xray' | 'tuic' | 'node';

type ClientStatRow = ClientTraffic & { email?: string };

export function sameSpeedMap(
  a: Record<string, ClientSpeedEntry>,
  b: Record<string, ClientSpeedEntry>,
): boolean {
  const aKeys = Object.keys(a);
  if (aKeys.length !== Object.keys(b).length) return false;
  for (const key of aKeys) {
    const left = a[key];
    const right = b[key];
    if (!right || left.up !== right.up || left.down !== right.down) return false;
  }
  return true;
}

function buildQS(p: ClientQueryParams): string {
  const sp = new URLSearchParams();
  sp.set('page', String(p.page || 1));
  sp.set('pageSize', String(p.pageSize || DEFAULT_QUERY.pageSize));
  if (p.search) sp.set('search', p.search);
  if (p.filter) sp.set('filter', p.filter);
  if (p.protocol) sp.set('protocol', p.protocol);
  if (p.inbound) sp.set('inbound', p.inbound);
  if (p.sort) sp.set('sort', p.sort);
  if (p.order) sp.set('order', p.order);
  if (p.expiryFrom && p.expiryFrom > 0) sp.set('expiryFrom', String(p.expiryFrom));
  if (p.expiryTo && p.expiryTo > 0) sp.set('expiryTo', String(p.expiryTo));
  if (p.usageFrom && p.usageFrom > 0) sp.set('usageFrom', String(p.usageFrom));
  if (p.usageTo && p.usageTo > 0) sp.set('usageTo', String(p.usageTo));
  if (p.autoRenew) sp.set('autoRenew', p.autoRenew);
  if (p.hasTgId) sp.set('hasTgId', p.hasTgId);
  if (p.hasComment) sp.set('hasComment', p.hasComment);
  if (p.group) sp.set('group', p.group);
  return sp.toString();
}

async function fetchClientPage(params: ClientQueryParams): Promise<ClientPageResponse> {
  const qs = buildQS(params);
  const msg = await HttpUtil.get(`/panel/api/clients/list/paged?${qs}`, undefined, {
    silent: true,
  });
  if (!msg?.success || !msg.obj) throw new Error(msg?.msg || 'Failed to fetch clients');
  const validated = parseMsg(msg, ClientPageResponseSchema, 'clients/list/paged', { strict: true });
  if (!validated.obj) throw new Error('Empty clients response');
  return validated.obj;
}

async function fetchInboundOptions(): Promise<InboundOption[]> {
  const msg = await HttpUtil.get('/panel/api/inbounds/options', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch inbound options');
  const validated = parseMsg(msg, InboundOptionsSchema, 'inbounds/options');
  return Array.isArray(validated.obj) ? validated.obj : [];
}

export interface UseClientsOptions {
  // Callers that only need the mutations — the bulk modals, the groups page —
  // pass false. Mounting them used to start a second 5-second poll of the paged
  // list whose result they never read, which on a large panel means a full
  // summary aggregate every 5 seconds for nothing.
  list?: boolean;
}

// One empty list each: a fresh [] per render is a new identity, which re-renders every table row.
const NO_CLIENTS: ClientPageResponse['items'] = [];
const NO_GROUPS: NonNullable<ClientPageResponse['groups']> = [];

export function useClients(options: UseClientsOptions = {}) {
  const withList = options.list ?? true;
  const queryClient = useQueryClient();

  // Null until the page has settled on a query. The clients page cannot build
  // one until the persisted sort and the panel's configured page size are both
  // known, and fetching before then cost three sequential requests per load —
  // the first two thrown away (#trace).
  const [query, setQueryState] = useState<ClientQueryParams | null>(null);
  // setQuery shallow-compares so callers can pass a fresh object every render
  // (the common React pattern) without triggering a re-fetch when nothing
  // actually changed.
  const setQuery = useCallback((next: ClientQueryParams) => {
    setQueryState((prev) => {
      if (
        prev &&
        prev.page === next.page &&
        prev.pageSize === next.pageSize &&
        (prev.search ?? '') === (next.search ?? '') &&
        (prev.filter ?? '') === (next.filter ?? '') &&
        (prev.protocol ?? '') === (next.protocol ?? '') &&
        (prev.inbound ?? '') === (next.inbound ?? '') &&
        (prev.sort ?? '') === (next.sort ?? '') &&
        (prev.order ?? '') === (next.order ?? '') &&
        (prev.expiryFrom ?? 0) === (next.expiryFrom ?? 0) &&
        (prev.expiryTo ?? 0) === (next.expiryTo ?? 0) &&
        (prev.usageFrom ?? 0) === (next.usageFrom ?? 0) &&
        (prev.usageTo ?? 0) === (next.usageTo ?? 0) &&
        (prev.autoRenew ?? '') === (next.autoRenew ?? '') &&
        (prev.hasTgId ?? '') === (next.hasTgId ?? '') &&
        (prev.hasComment ?? '') === (next.hasComment ?? '') &&
        (prev.group ?? '') === (next.group ?? '')
      )
        return prev;
      return next;
    });
  }, []);

  const listQuery = useQuery({
    queryKey: keys.clients.list(query ?? DEFAULT_QUERY),
    queryFn: () => fetchClientPage(query ?? DEFAULT_QUERY),
    enabled: withList && query !== null,
    staleTime: Infinity,
    // List is sorted/paged server-side, so the WS patch can't add new or
    // re-sort rows; poll the current page to keep it live (pauses when hidden).
    refetchInterval: 5000,
    refetchOnWindowFocus: 'always',
    placeholderData: keepPreviousData,
  });

  const inboundOptionsQuery = useQuery({
    queryKey: keys.inbounds.options(),
    queryFn: fetchInboundOptions,
    enabled: withList,
    staleTime: Infinity,
  });

  const defaultsQuery = useQuery(defaultSettingsQuery);

  const onlinesQuery = useQuery({
    queryKey: keys.clients.onlines(),
    queryFn: async () => {
      const msg = await HttpUtil.post('/panel/api/clients/onlines', undefined, { silent: true });
      if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch onlines');
      const validated = parseMsg(msg, OnlinesSchema, 'clients/onlines');
      return Array.isArray(validated.obj) ? validated.obj : [];
    },
    enabled: withList,
    staleTime: Infinity,
  });

  const clients = listQuery.data?.items ?? NO_CLIENTS;
  const total = listQuery.data?.total ?? 0;
  const filtered = listQuery.data?.filtered ?? 0;
  const allGroups = listQuery.data?.groups ?? NO_GROUPS;
  const fetched = listQuery.data !== undefined || listQuery.isError;
  const fetchError = listQuery.error ? (listQuery.error as Error).message : '';
  // isFetching is deliberately NOT read here. Touching it makes it a tracked
  // property, so the 5s refetchInterval notifies twice per cycle — two whole
  // page renders even when structural sharing leaves the data identical, and
  // each one bumps rc-table's immutable mark and re-runs every cell renderer.
  // Callers that want a spinner for an explicit refresh drive it locally.
  // Showing kept-previous data for a new key (filter/sort/page) — drives the
  // table overlay so the 5s background poll doesn't flash it.
  const transitioning = listQuery.isPlaceholderData;

  const inbounds = useMemo(() => inboundOptionsQuery.data ?? [], [inboundOptionsQuery.data]);
  const onlines = useMemo(() => onlinesQuery.data ?? [], [onlinesQuery.data]);

  const defaults = defaultsQuery.data ?? {};
  const publicHost = publicHostOf(defaults);
  const subSettings: SubSettings = useMemo(
    () => ({
      enable: !!defaults.subEnable,
      happLinkEnable: defaults.happLinkEnable === true,
      subURI: (defaults.subURI as string) || '',
      subJsonURI: (defaults.subJsonURI as string) || '',
      subHappURI: (defaults.subHappURI as string) || '',
      subJsonEnable: !!defaults.subJsonEnable,
      subClashURI: (defaults.subClashURI as string) || '',
      subClashEnable: !!defaults.subClashEnable,
      publicHost,
    }),
    [
      defaults.subEnable,
      defaults.happLinkEnable,
      defaults.subURI,
      defaults.subJsonURI,
      defaults.subHappURI,
      defaults.subJsonEnable,
      defaults.subClashURI,
      defaults.subClashEnable,
      publicHost,
    ],
  );

  const ipLimitEnable = !!defaults.ipLimitEnable;
  const tgBotEnable = !!defaults.tgBotEnable;
  const expireDiff = ((defaults.expireDiff as number) ?? 0) * 86400000;
  const trafficDiff = ((defaults.trafficDiff as number) ?? 0) * 1073741824;
  const pageSize = (defaults.pageSize as number) ?? 0;
  // pageSize 0 means "one long page", which is indistinguishable from "the
  // settings have not arrived yet" — so callers need this flag to know when the
  // configured page size is real. isFetched (not isSuccess) so a failed
  // settings request still lets the page fall back and render.
  const settingsReady = defaultsQuery.isFetched;

  const [clientSpeedBySource, setClientSpeedBySource] = useState<
    Partial<Record<ClientSpeedSource, Record<string, ClientSpeedEntry>>>
  >({});
  const clientSpeedExpiryTimers = useRef<Partial<Record<ClientSpeedSource, number>>>({});
  const clientSpeedSourceVersions = useRef<Record<ClientSpeedSource, number>>({
    xray: 0,
    tuic: 0,
    node: 0,
  });
  const clientSpeed = useMemo(() => {
    const combined: Record<string, ClientSpeedEntry> = {};
    for (const source of Object.values(clientSpeedBySource)) {
      if (!source) continue;
      for (const [email, speed] of Object.entries(source)) {
        const current = combined[email] ?? { up: 0, down: 0 };
        combined[email] = { up: current.up + speed.up, down: current.down + speed.down };
      }
    }
    return combined;
  }, [clientSpeedBySource]);

  useEffect(
    () => () => {
      for (const timer of Object.values(clientSpeedExpiryTimers.current)) {
        if (timer !== undefined) window.clearTimeout(timer);
      }
    },
    [],
  );
  const summary = listQuery.data?.summary ?? DEFAULT_SUMMARY;

  const invalidateAll = useCallback(() => {
    markLocalInvalidate();
    return Promise.all([
      queryClient.invalidateQueries({ queryKey: keys.clients.root() }),
      invalidateInboundQueries(queryClient),
      queryClient.invalidateQueries({ queryKey: keys.xray.config() }),
    ]);
  }, [queryClient]);

  const refresh = useCallback(async () => {
    await invalidateAll();
  }, [invalidateAll]);

  const hydrate = useCallback(
    async (email: string, strict = false): Promise<ClientHydrate | null> => {
      if (!email) return null;
      const msg = await HttpUtil.get(clientManagementPath('get', email));
      if (!msg?.success || !msg.obj) return null;
      const validated = parseMsg(msg, ClientHydrateSchema, 'clients/get', { strict });
      return validated.obj;
    },
    [],
  );

  const createMut = useMutation({
    mutationFn: (payload: unknown) =>
      HttpUtil.post('/panel/api/clients/add', payload, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const bulkAddToGroupMut = useMutation({
    mutationFn: (
      body: ({ emails: string[] } | { selection: GroupClientSelection }) & { group: string },
    ) => HttpUtil.post('/panel/api/clients/groups/bulkAdd', body, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const bulkRemoveFromGroupMut = useMutation({
    mutationFn: (body: { emails: string[] } | { group: string; selection: GroupClientSelection }) =>
      HttpUtil.post('/panel/api/clients/groups/bulkRemove', body, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const updateMut = useMutation({
    mutationFn: ({ email, client }: { email: string; client: unknown }) =>
      HttpUtil.post(clientManagementPath('update', email), client, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const removeMut = useMutation({
    mutationFn: ({ email, keepTraffic }: { email: string; keepTraffic?: boolean }) => {
      let url = clientManagementPath('del', email);
      if (keepTraffic) url += `${url.includes('?') ? '&' : '?'}keepTraffic=1`;
      return HttpUtil.post(url);
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const bulkDeleteMut = useMutation({
    mutationFn: async (
      payload: ({ emails: string[] } | GroupBulkScope) & { keepTraffic?: boolean },
    ): Promise<Msg<BulkDeleteResult>> => {
      const raw = await HttpUtil.post('/panel/api/clients/bulkDel', payload, JSON_HEADERS);
      return parseMsg(raw, BulkDeleteResultSchema, 'clients/bulkDel');
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const bulkCreateMut = useMutation({
    mutationFn: async (payloads: unknown[]): Promise<Msg<BulkCreateResult>> => {
      const raw = await HttpUtil.post('/panel/api/clients/bulkCreate', payloads, JSON_HEADERS);
      return parseMsg(raw, BulkCreateResultSchema, 'clients/bulkCreate');
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const bulkAdjustMut = useMutation({
    mutationFn: async (
      payload: ({ emails: string[] } | GroupBulkScope) & {
        addDays: number;
        addBytes: number;
        flow?: string;
        limitHwid?: number | null;
        adTag?: string;
        externalLinks?: ExternalLinkInput[];
      },
    ): Promise<Msg<BulkAdjustResult>> => {
      if (payload.externalLinks !== undefined) ExternalLinksAppendSchema.parse(payload);
      const raw = await HttpUtil.post('/panel/api/clients/bulkAdjust', payload, JSON_HEADERS);
      return parseMsg(raw, BulkAdjustResultSchema, 'clients/bulkAdjust');
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const bulkSetEnableMut = useMutation({
    mutationFn: async (payload: {
      emails: string[];
      enable: boolean;
    }): Promise<Msg<BulkSetEnableResult>> => {
      const path = payload.enable
        ? '/panel/api/clients/bulkEnable'
        : '/panel/api/clients/bulkDisable';
      const raw = await HttpUtil.post(path, { emails: payload.emails }, JSON_HEADERS);
      return parseMsg(
        raw,
        BulkSetEnableResultSchema,
        payload.enable ? 'clients/bulkEnable' : 'clients/bulkDisable',
      );
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const attachMut = useMutation({
    mutationFn: ({ email, inboundIds }: { email: string; inboundIds: number[] }) =>
      HttpUtil.post(
        `/panel/api/clients/${encodeURIComponent(email)}/attach`,
        { inboundIds },
        { ...JSON_HEADERS, silentSuccess: true },
      ),
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const setExternalLinksMut = useMutation({
    mutationFn: ({ email, externalLinks }: { email: string; externalLinks: ExternalLinkInput[] }) =>
      HttpUtil.post(
        `/panel/api/clients/${encodeURIComponent(email)}/externalLinks`,
        { externalLinks },
        { ...JSON_HEADERS, silentSuccess: true },
      ),
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const setWhitelistProfilesMut = useMutation({
    mutationFn: ({ email, profileIds }: { email: string; profileIds: number[] }) =>
      HttpUtil.post(
        `/panel/api/clients/${encodeURIComponent(email)}/whitelistProfiles`,
        { profileIds },
        { ...JSON_HEADERS, silentSuccess: true },
      ),
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const bulkAttachMut = useMutation({
    mutationFn: async (payload: {
      emails: string[];
      inboundIds: number[];
    }): Promise<Msg<BulkAttachResult>> => {
      const raw = await HttpUtil.post('/panel/api/clients/bulkAttach', payload, JSON_HEADERS);
      return parseMsg(raw, BulkAttachResultSchema, 'clients/bulkAttach');
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const detachMut = useMutation({
    mutationFn: ({ email, inboundIds }: { email: string; inboundIds: number[] }) =>
      HttpUtil.post(
        `/panel/api/clients/${encodeURIComponent(email)}/detach`,
        { inboundIds },
        { ...JSON_HEADERS, silentSuccess: true },
      ),
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const bulkDetachMut = useMutation({
    mutationFn: async (payload: {
      emails: string[];
      inboundIds: number[];
    }): Promise<Msg<BulkDetachResult>> => {
      const raw = await HttpUtil.post('/panel/api/clients/bulkDetach', payload, JSON_HEADERS);
      return parseMsg(raw, BulkDetachResultSchema, 'clients/bulkDetach');
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const resetTrafficMut = useMutation({
    mutationFn: (email: string) =>
      HttpUtil.post(`/panel/api/clients/resetTraffic/${encodeURIComponent(email)}`),
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const resetAllTrafficsMut = useMutation({
    mutationFn: () => HttpUtil.post('/panel/api/clients/resetAllTraffics'),
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const delDepletedMut = useMutation({
    mutationFn: async () => {
      const raw = await HttpUtil.post('/panel/api/clients/delDepleted');
      return parseMsg(raw, DelDepletedResultSchema, 'clients/delDepleted');
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const delOrphansMut = useMutation({
    mutationFn: async () => {
      const raw = await HttpUtil.post('/panel/api/clients/delOrphans');
      return parseMsg(raw, DelDepletedResultSchema, 'clients/delOrphans');
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  const importClientsMut = useMutation({
    mutationFn: async (data: string): Promise<Msg<BulkCreateResult>> => {
      const raw = await HttpUtil.post('/panel/api/clients/import', { data }, JSON_HEADERS);
      return parseMsg(raw, BulkCreateResultSchema, 'clients/import');
    },
    onSuccess: (msg) => {
      if (msg?.success) invalidateAll();
    },
  });

  // Key row-action callbacks on stable mutateAsync functions rather than the
  // mutation result object (which useMutation spreads fresh on every render).
  const updateMutate = updateMut.mutateAsync;
  const removeMutate = removeMut.mutateAsync;
  const resetTrafficMutate = resetTrafficMut.mutateAsync;

  const create = useCallback((payload: unknown) => createMut.mutateAsync(payload), [createMut]);
  const update = useCallback(
    (email: string, client: unknown) => {
      if (!email) return Promise.resolve(null as unknown as Msg<unknown>);
      return updateMutate({ email, client });
    },
    [updateMutate],
  );
  const remove = useCallback(
    (email: string, keepTraffic = false) => {
      if (!email) return Promise.resolve(null as unknown as Msg<unknown>);
      return removeMutate({ email, keepTraffic });
    },
    [removeMutate],
  );
  const bulkDelete = useCallback(
    (scope: string[] | GroupBulkScope, keepTraffic = false) => {
      if (Array.isArray(scope) && scope.length === 0)
        return Promise.resolve(null as unknown as Msg<BulkDeleteResult>);
      return bulkDeleteMut.mutateAsync({
        ...(Array.isArray(scope) ? { emails: scope } : scope),
        keepTraffic,
      });
    },
    [bulkDeleteMut],
  );
  const bulkCreate = useCallback(
    (payloads: unknown[]) => {
      if (!Array.isArray(payloads) || payloads.length === 0)
        return Promise.resolve(null as unknown as Msg<BulkCreateResult>);
      return bulkCreateMut.mutateAsync(payloads);
    },
    [bulkCreateMut],
  );
  const bulkAdjust = useCallback(
    (
      scope: string[] | GroupBulkScope,
      addDays: number,
      addBytes: number,
      flow = '',
      limitHwid?: number | null,
      adTag?: string,
      externalLinks?: ExternalLinkInput[],
    ) => {
      if (Array.isArray(scope) && scope.length === 0) return Promise.resolve(null);
      return bulkAdjustMut.mutateAsync({
        ...(Array.isArray(scope) ? { emails: scope } : scope),
        addDays,
        addBytes,
        flow,
        limitHwid,
        adTag,
        externalLinks,
      });
    },
    [bulkAdjustMut],
  );
  const bulkEnable = useCallback(
    (emails: string[]) => {
      if (!Array.isArray(emails) || emails.length === 0)
        return Promise.resolve(null as unknown as Msg<BulkSetEnableResult>);
      return bulkSetEnableMut.mutateAsync({ emails, enable: true });
    },
    [bulkSetEnableMut],
  );
  const bulkDisable = useCallback(
    (emails: string[]) => {
      if (!Array.isArray(emails) || emails.length === 0)
        return Promise.resolve(null as unknown as Msg<BulkSetEnableResult>);
      return bulkSetEnableMut.mutateAsync({ emails, enable: false });
    },
    [bulkSetEnableMut],
  );
  const bulkAddToGroup = useCallback(
    (scope: string[] | GroupClientSelection, group: string) => {
      if (Array.isArray(scope) && scope.length === 0) return Promise.resolve(null);
      return bulkAddToGroupMut.mutateAsync({
        ...(Array.isArray(scope) ? { emails: scope } : { selection: scope }),
        group,
      });
    },
    [bulkAddToGroupMut],
  );
  const bulkRemoveFromGroup = useCallback(
    (scope: string[] | { group: string; selection: GroupClientSelection }) => {
      if (Array.isArray(scope) && scope.length === 0) return Promise.resolve(null);
      return bulkRemoveFromGroupMut.mutateAsync(Array.isArray(scope) ? { emails: scope } : scope);
    },
    [bulkRemoveFromGroupMut],
  );
  const attach = useCallback(
    (email: string, inboundIds: number[]) => {
      if (!email) return Promise.resolve(null as unknown as Msg<unknown>);
      return attachMut.mutateAsync({ email, inboundIds });
    },
    [attachMut],
  );
  const setExternalLinks = useCallback(
    (email: string, externalLinks: ExternalLinkInput[]) => {
      if (!email) return Promise.resolve(null as unknown as Msg<unknown>);
      return setExternalLinksMut.mutateAsync({ email, externalLinks });
    },
    [setExternalLinksMut],
  );
  const setWhitelistProfiles = useCallback(
    (email: string, profileIds: number[]) => {
      if (!email) return Promise.resolve(null as unknown as Msg<unknown>);
      return setWhitelistProfilesMut.mutateAsync({ email, profileIds });
    },
    [setWhitelistProfilesMut],
  );
  const bulkAttach = useCallback(
    (emails: string[], inboundIds: number[]) => {
      if (!Array.isArray(emails) || emails.length === 0)
        return Promise.resolve(null as unknown as Msg<BulkAttachResult>);
      if (!Array.isArray(inboundIds) || inboundIds.length === 0)
        return Promise.resolve(null as unknown as Msg<BulkAttachResult>);
      return bulkAttachMut.mutateAsync({ emails, inboundIds });
    },
    [bulkAttachMut],
  );
  const detach = useCallback(
    (email: string, inboundIds: number[]) => {
      if (!email) return Promise.resolve(null as unknown as Msg<unknown>);
      return detachMut.mutateAsync({ email, inboundIds });
    },
    [detachMut],
  );
  const bulkDetach = useCallback(
    (emails: string[], inboundIds: number[]) => {
      if (!Array.isArray(emails) || emails.length === 0)
        return Promise.resolve(null as unknown as Msg<BulkDetachResult>);
      if (!Array.isArray(inboundIds) || inboundIds.length === 0)
        return Promise.resolve(null as unknown as Msg<BulkDetachResult>);
      return bulkDetachMut.mutateAsync({ emails, inboundIds });
    },
    [bulkDetachMut],
  );
  const resetTraffic = useCallback(
    (client: ClientRecord) => {
      if (!client?.email) return Promise.resolve(null as unknown as Msg<unknown>);
      return resetTrafficMutate(client.email);
    },
    [resetTrafficMutate],
  );
  const resetAllTraffics = useCallback(
    () => resetAllTrafficsMut.mutateAsync(),
    [resetAllTrafficsMut],
  );
  const delDepleted = useCallback(() => delDepletedMut.mutateAsync(), [delDepletedMut]);
  const delOrphans = useCallback(() => delOrphansMut.mutateAsync(), [delOrphansMut]);
  const importClients = useCallback(
    (data: string) => importClientsMut.mutateAsync(data),
    [importClientsMut],
  );
  // Fetch the exported clients so the page can show them in a CodeMirror viewer
  // (Copy / Download), rather than triggering an immediate browser download.
  const exportClients = useCallback(async (): Promise<unknown[] | null> => {
    const msg = await HttpUtil.get('/panel/api/clients/export');
    if (!msg?.success) return null;
    return Array.isArray(msg.obj) ? msg.obj : [];
  }, []);

  const setEnable = useCallback(
    async (client: ClientRecord, enable: boolean) => {
      if (!client?.email) return null;
      const full = await hydrate(client.email);
      const base = full?.client;
      if (!base) return null;
      const payload: Record<string, unknown> = {
        email: base.email,
        subId: base.subId,
        id: base.uuid,
        password: base.password,
        auth: base.auth,
        flow: base.flow || '',
        security: base.security || 'auto',
        totalGB: base.totalGB || 0,
        expiryTime: base.expiryTime || 0,
        limitIp: base.limitIp || 0,
        limitHwid: base.limitHwid || 0,
        tgId: Number(base.tgId) || 0,
        reset: Number(base.reset) || 0,
        resetDay: Number(base.resetDay) || 0,
        resetWeekday: Number(base.resetWeekday) || 0,
        resetMax: Number(base.resetMax) || 0,
        trafficReset: base.trafficReset || 'never',
        trafficResetDay: Number(base.trafficResetDay) || 1,
        group: base.group || '',
        comment: base.comment || '',
        enable: !!enable,
      };
      if (base.reverse?.tag) {
        payload.reverse = { tag: base.reverse.tag };
      }
      return update(client.email, payload);
    },
    [hydrate, update],
  );

  // WS-driven in-place merges. Page wires these via useWebSocket; the bridge
  // covers coarse 'invalidate' and 'inbounds' events centrally.
  const queryRef = useRef(query);
  useEffect(() => {
    queryRef.current = query;
  });

  const applyTrafficEvent = useCallback(
    (payload: unknown) => {
      if (!payload || typeof payload !== 'object') return;
      const p = payload as {
        onlineClients?: string[];
        clientTraffics?: { email: string; up: number; down: number }[];
        clientTrafficSource?: ClientSpeedSource;
        clientTrafficIntervalMs?: number;
      };
      if (Array.isArray(p.onlineClients)) {
        queryClient.setQueryData(keys.clients.onlines(), p.onlineClients);
      }
      if (Array.isArray(p.clientTraffics)) {
        // Xray reports a row per client whether or not it moved a byte, so most of
        // this map used to be zeros. A missing entry and a zero entry render
        // identically (isActiveSpeed treats both as inactive), so the zeros are
        // dropped and an unchanged result returns the previous object — which lets
        // React bail out of the update instead of re-rendering the table.
        const next: Record<string, ClientSpeedEntry> = {};
        const source: ClientSpeedSource =
          p.clientTrafficSource === 'tuic' || p.clientTrafficSource === 'node'
            ? p.clientTrafficSource
            : 'xray';
        const sampleIntervalMs =
          typeof p.clientTrafficIntervalMs === 'number' &&
          Number.isFinite(p.clientTrafficIntervalMs) &&
          p.clientTrafficIntervalMs > 0
            ? p.clientTrafficIntervalMs
            : TRAFFIC_POLL_INTERVAL_S * 1000;
        const sampleIntervalSeconds = sampleIntervalMs / 1000;
        for (const ct of p.clientTraffics) {
          if (!ct || !ct.email) continue;
          const up = ct.up || 0;
          const down = ct.down || 0;
          if (up === 0 && down === 0) continue;
          const current = next[ct.email] ?? { up: 0, down: 0 };
          next[ct.email] = {
            up: current.up + up / sampleIntervalSeconds,
            down: current.down + down / sampleIntervalSeconds,
          };
        }
        setClientSpeedBySource((prev) =>
          sameSpeedMap(prev[source] ?? {}, next) ? prev : { ...prev, [source]: next },
        );

        const version = ++clientSpeedSourceVersions.current[source];
        const previousTimer = clientSpeedExpiryTimers.current[source];
        if (previousTimer !== undefined) window.clearTimeout(previousTimer);
        clientSpeedExpiryTimers.current[source] = window.setTimeout(
          () => {
            if (clientSpeedSourceVersions.current[source] !== version) return;
            delete clientSpeedExpiryTimers.current[source];
            setClientSpeedBySource((prev) => {
              if (!prev[source]) return prev;
              const nextSources = { ...prev };
              delete nextSources[source];
              return nextSources;
            });
          },
          Math.min(sampleIntervalMs * 2, 120_000),
        );
      }
    },
    [queryClient],
  );

  const applyClientStatsEvent = useCallback(
    (payload: unknown) => {
      if (!payload || typeof payload !== 'object') return;
      const p = payload as { clients?: ClientStatRow[] };
      if (!Array.isArray(p.clients) || p.clients.length === 0) return;
      const active = queryRef.current;
      if (!active) return;
      const byEmail = new Map<string, ClientTraffic>();
      for (const row of p.clients) {
        if (row && row.email) byEmail.set(row.email, row);
      }
      queryClient.setQueryData<ClientPageResponse>(keys.clients.list(active), (prev) => {
        if (!prev) return prev;
        let touched = false;
        const next = prev.items.slice();
        for (let i = 0; i < next.length; i++) {
          const row = next[i];
          const upd = byEmail.get(row?.email);
          if (!upd) continue;
          const merged: ClientTraffic = { ...(row.traffic || {}) };
          if (typeof upd.up === 'number') merged.up = upd.up;
          if (typeof upd.down === 'number') merged.down = upd.down;
          if (typeof upd.total === 'number') merged.total = upd.total;
          if (typeof upd.expiryTime === 'number') merged.expiryTime = upd.expiryTime;
          if (typeof upd.enable === 'boolean') merged.enable = upd.enable;
          if (typeof upd.lastOnline === 'number') merged.lastOnline = upd.lastOnline;
          next[i] = { ...row, traffic: merged };
          touched = true;
        }
        if (!touched) return prev;
        return { ...prev, items: next };
      });
    },
    [queryClient],
  );

  useEffect(() => {
    queryRef.current = query;
  }, [query]);

  return {
    clients,
    total,
    filtered,
    summary,
    allGroups,
    hydrate,
    query,
    setQuery,
    inbounds,
    onlines,
    transitioning,
    fetched,
    fetchError,
    subSettings,
    ipLimitEnable,
    tgBotEnable,
    expireDiff,
    trafficDiff,
    pageSize,
    settingsReady,
    refresh,
    create,
    bulkCreate,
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
  };
}
