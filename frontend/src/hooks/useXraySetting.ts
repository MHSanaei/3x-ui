import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { z } from 'zod';

import { HttpUtil, Msg } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';
import { keys } from '@/api/queryKeys';
import {
  isOutboundDisabled,
  externalOutboundsOf,
  pendingSubscriptionSwitches,
  resolveOutboundAvailability,
  runningOutbounds,
  subscriptionItemId,
  withSubscriptionSwitches,
  type ExternalOutbounds,
  type SubscriptionSwitches,
} from '@/lib/xray/outbound-availability';
import { isOutboundProtocol } from '@/schemas/primitives';
import {
  OutboundTrafficListSchema,
  OpenVPNStatusMapSchema,
  OutboundTestResultListSchema,
  XrayConfigPayloadSchema,
  XraySettingsValueSchema,
  type OutboundTestResult,
  type OutboundTrafficRow,
  type SubscriptionItem,
  type UnlistedItem,
} from '@/schemas/xray';

const DEFAULT_TEST_URL = 'https://www.google.com/generate_204';
// One HTTP-mode batch request tests this many outbounds through a single
// shared temp xray instance; chunking keeps responses bounded (~30s worst
// case — each probe is a cold plus a warm request) and lands Test All
// results progressively.
const HTTP_BATCH_CHUNK = 16;

function normalizeOutboundTestUrl(url: string) {
  return url || DEFAULT_TEST_URL;
}

function hasActiveOpenVPNOutbound(outbounds: unknown): boolean {
  if (!Array.isArray(outbounds)) return false;
  return outbounds.some((outbound) => {
    if (!isOutboundProtocol(outbound, 'openvpn') || isOutboundDisabled(outbound)) return false;
    const settings = (outbound as { settings?: unknown }).settings;
    return !(
      settings != null &&
      typeof settings === 'object' &&
      (settings as { disabled?: unknown }).disabled === true
    );
  });
}

// The core lowercases a protocol id and a transport name before resolving
// either, so "WireGuard"/"KCP" still build a UDP handler a TCP dial misreports.
export function isUdpOutbound(outbound: unknown): boolean {
  const o = outbound as
    | { protocol?: unknown; streamSettings?: { network?: unknown } }
    | null
    | undefined;
  const rawNetwork = o?.streamSettings?.network;
  const network = typeof rawNetwork === 'string' ? rawNetwork.toLowerCase() : '';
  return (
    isOutboundProtocol(o, 'wireguard') ||
    isOutboundProtocol(o, 'hysteria') ||
    isOutboundProtocol(o, 'amneziawg') ||
    isOutboundProtocol(o, 'openvpn') ||
    network === 'hysteria' ||
    network === 'kcp' ||
    // The core resolves "kcp" and "mkcp" to the same mKCP transport.
    network === 'mkcp' ||
    network === 'quic'
  );
}

const NO_SWITCHES: SubscriptionSwitches = new Map();

function encodeSwitches(switches: SubscriptionSwitches): string {
  return JSON.stringify(
    [...switches].map(([id, enabled]) => {
      const at = id.indexOf('/');
      return { subscriptionId: Number(id.slice(0, at)), key: id.slice(at + 1), enabled };
    }),
  );
}

export type OutboundTestMode = 'tcp' | 'http' | 'real';

export type { OutboundTrafficRow, OutboundTestResult };

export type XraySettingsValue = z.infer<typeof XraySettingsValueSchema>;

// A probe through a disabled outbound would report a server the core does not run.
function testableTemplateOutbounds(
  settings: XraySettingsValue | null,
  external: ExternalOutbounds,
) {
  return runningOutbounds(
    settings?.outbounds ?? [],
    resolveOutboundAvailability(settings, external),
  );
}

export interface OutboundTestState {
  testing?: boolean;
  result?: OutboundTestResult | null;
  mode?: string;
}

// A result describes the configuration that was probed, not a row: delete and
// reorder keep it on its outbound, and an edit retires it.
export function outboundTestKey(outbound: unknown): string {
  return JSON.stringify(outbound);
}

export type SetTemplate = (
  next: XraySettingsValue | null | ((prev: XraySettingsValue | null) => XraySettingsValue | null),
) => void;

export interface UseXraySettingResult {
  fetched: boolean;
  spinning: boolean;
  saveDisabled: boolean;
  fetchError: string;
  xraySetting: string;
  setXraySetting: (next: string) => void;
  templateSettings: XraySettingsValue | null;
  setTemplateSettings: SetTemplate;
  outboundTestUrl: string;
  setOutboundTestUrl: (v: string) => void;
  inboundTags: string[];
  clientReverseTags: string[];
  externalOutbounds: ExternalOutbounds;
  subscriptionOutbounds: unknown[];
  subscriptionOutboundTags: string[];
  subscriptionOutboundItems: SubscriptionItem[];
  subscriptionUnlistedItems: UnlistedItem[];
  pendingSubscriptionSwitches: SubscriptionSwitches;
  setSubscriptionOutboundEnabled: (item: SubscriptionItem, enabled: boolean) => void;
  openvpnEnabled: boolean;
  openvpnStatuses: XrayConfigPayload['openvpnStatuses'];
  outboundsTraffic: OutboundTrafficRow[];
  outboundTestStates: Record<string, OutboundTestState>;
  testingAll: boolean;
  fetchAll: () => Promise<void>;
  fetchOutboundsTraffic: () => Promise<void>;
  resetOutboundsTraffic: (tag: string) => Promise<void>;
  testOutbound: (outbound: unknown, mode?: string) => Promise<OutboundTestResult | null>;
  testAllOutbounds: (mode?: string) => Promise<void>;
  saveAll: () => Promise<void>;
  resetToDefault: () => Promise<void>;
}

type XrayConfigPayload = z.infer<typeof XrayConfigPayloadSchema>;

export async function fetchXrayConfig(): Promise<XrayConfigPayload> {
  const msg = await HttpUtil.post('/panel/api/xray/', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to load xray config');
  if (typeof msg.obj !== 'string')
    throw new Error('Malformed xray config response: expected string');
  let parsed: unknown;
  try {
    parsed = JSON.parse(msg.obj);
  } catch (e) {
    const err = e as Error;
    throw new Error(`Malformed xray config response: ${err.message}`, { cause: e });
  }
  const result = XrayConfigPayloadSchema.safeParse(parsed);
  if (!result.success) {
    console.warn('[zod] xray/ config payload failed validation', result.error.issues);
    return parsed as XrayConfigPayload;
  }
  return result.data;
}

async function fetchOutboundsTraffic(): Promise<OutboundTrafficRow[]> {
  const msg = await HttpUtil.get('/panel/api/xray/getOutboundsTraffic', undefined, {
    silent: true,
  });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch outbounds traffic');
  const validated = parseMsg(msg, OutboundTrafficListSchema, 'xray/getOutboundsTraffic');
  return Array.isArray(validated.obj) ? validated.obj : [];
}

export function useXraySetting(): UseXraySettingResult {
  const queryClient = useQueryClient();

  const configQuery = useQuery({
    queryKey: keys.xray.config(),
    queryFn: fetchXrayConfig,
    staleTime: Infinity,
  });

  const trafficQuery = useQuery({
    queryKey: keys.xray.outboundsTraffic(),
    queryFn: fetchOutboundsTraffic,
    staleTime: Infinity,
  });
  const hasConfiguredOpenVPN = hasActiveOpenVPNOutbound(configQuery.data?.xraySetting?.outbounds);
  const openvpnStatusActive = Boolean(
    configQuery.data?.openvpnEnabled &&
    (hasConfiguredOpenVPN || Object.keys(configQuery.data.openvpnStatuses ?? {}).length > 0),
  );
  const openvpnStatusQuery = useQuery({
    queryKey: keys.xray.openvpnStatus(),
    queryFn: async () => {
      const msg = await HttpUtil.get('/panel/api/xray/openvpnStatus', undefined, { silent: true });
      if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch OpenVPN status');
      return parseMsg(msg, OpenVPNStatusMapSchema, 'xray/openvpnStatus', { strict: true }).obj;
    },
    enabled: openvpnStatusActive,
    refetchInterval: (query) => {
      if (hasConfiguredOpenVPN) return 5000;
      const live =
        query.state.dataUpdatedAt >= configQuery.dataUpdatedAt && query.state.data != null
          ? query.state.data
          : configQuery.data?.openvpnStatuses;
      return Object.keys(live ?? {}).length > 0 ? 5000 : false;
    },
  });

  const [xraySetting, setXraySettingState] = useState('');
  const [templateSettings, setTemplateSettingsState] = useState<XraySettingsValue | null>(null);
  const [outboundTestUrl, setOutboundTestUrlState] = useState(DEFAULT_TEST_URL);
  const [savedXraySetting, setSavedXraySetting] = useState('');
  const [savedOutboundTestUrl, setSavedOutboundTestUrl] = useState(DEFAULT_TEST_URL);
  const config = configQuery.data;
  const inboundTags = useMemo(() => config?.inboundTags || [], [config]);
  const clientReverseTags = useMemo(() => config?.clientReverseTags || [], [config]);
  const [switches, setSwitches] = useState<SubscriptionSwitches>(NO_SWITCHES);
  const pendingSwitches = useMemo(
    () => (config ? pendingSubscriptionSwitches(config, switches) : NO_SWITCHES),
    [config, switches],
  );
  const draftConfig = useMemo(
    () => config && withSubscriptionSwitches(config, pendingSwitches),
    [config, pendingSwitches],
  );
  const externalOutbounds = useMemo(() => externalOutboundsOf(draftConfig), [draftConfig]);
  const subscriptionOutbounds = useMemo<unknown[]>(
    () => draftConfig?.subscriptionOutbounds || [],
    [draftConfig],
  );
  const subscriptionOutboundItems = useMemo(
    () => config?.subscriptionOutboundItems || [],
    [config],
  );
  const subscriptionUnlistedItems = useMemo(
    () => config?.subscriptionUnlistedItems || [],
    [config],
  );
  const subscriptionOutboundTags = useMemo(() => config?.subscriptionOutboundTags || [], [config]);
  const [outboundTestStates, setOutboundTestStates] = useState<Record<string, OutboundTestState>>(
    {},
  );
  const [testingAll, setTestingAll] = useState(false);

  const syncingRef = useRef(false);
  const xraySettingRef = useRef('');
  const outboundTestUrlRef = useRef(outboundTestUrl);
  const savedXraySettingRef = useRef(savedXraySetting);
  const savedOutboundTestUrlRef = useRef(savedOutboundTestUrl);
  const templateSettingsRef = useRef<XraySettingsValue | null>(null);
  const subscriptionOutboundsRef = useRef<unknown[]>([]);
  const externalOutboundsRef = useRef<ExternalOutbounds>({});
  const pendingSwitchesRef = useRef<SubscriptionSwitches>(NO_SWITCHES);

  const [syncedConfig, setSyncedConfig] = useState<XrayConfigPayload | undefined>();

  useEffect(() => {
    xraySettingRef.current = xraySetting;
    outboundTestUrlRef.current = outboundTestUrl;
    savedXraySettingRef.current = savedXraySetting;
    savedOutboundTestUrlRef.current = savedOutboundTestUrl;
    templateSettingsRef.current = templateSettings;
    subscriptionOutboundsRef.current = subscriptionOutbounds;
    externalOutboundsRef.current = externalOutbounds;
    pendingSwitchesRef.current = pendingSwitches;
  });

  // Adopt a fetched config during render, so the editor never paints one frame
  // of the previous config after a refetch. Local edits win over the refetch.
  if (config && config !== syncedConfig) {
    setSyncedConfig(config);
    // A switch the panel has stored, or whose outbound is gone, must not come back later.
    if (switches.size > 0) setSwitches(pendingSwitches);
    const isDirty =
      savedXraySetting !== xraySetting ||
      savedOutboundTestUrl !== normalizeOutboundTestUrl(outboundTestUrl);
    if (!isDirty) {
      const pretty = JSON.stringify(config.xraySetting, null, 2);
      const nextUrl = normalizeOutboundTestUrl(config.outboundTestUrl || '');
      setXraySettingState(pretty);
      setTemplateSettingsState(config.xraySetting);
      setSavedXraySetting(pretty);
      setOutboundTestUrlState(nextUrl);
      setSavedOutboundTestUrl(nextUrl);
    }
  }

  const fetched = configQuery.data !== undefined || configQuery.isError;
  const fetchError = configQuery.error ? (configQuery.error as Error).message : '';

  const setXraySetting = useCallback((next: string) => {
    setXraySettingState(next);
    if (syncingRef.current) return;
    try {
      const parsed = JSON.parse(next);
      // The tabs get the shapes a load gives them, not every one the core accepts.
      const known = XraySettingsValueSchema.safeParse(parsed);
      syncingRef.current = true;
      setTemplateSettingsState(known.success ? known.data : parsed);
      syncingRef.current = false;
    } catch {
      /* ignore — wait for user to finish */
    }
  }, []);

  const setTemplateSettings: SetTemplate = useCallback((nextOrFn) => {
    setTemplateSettingsState((prev) => {
      const next = typeof nextOrFn === 'function' ? nextOrFn(prev) : nextOrFn;
      if (next == null) return next;
      if (!syncingRef.current) {
        try {
          syncingRef.current = true;
          setXraySettingState(JSON.stringify(next, null, 2));
        } finally {
          syncingRef.current = false;
        }
      }
      return next;
    });
  }, []);

  const setSubscriptionOutboundEnabled = useCallback((item: SubscriptionItem, enabled: boolean) => {
    const id = subscriptionItemId(item);
    if (id) setSwitches((prev) => new Map(prev).set(id, enabled));
  }, []);

  const setOutboundTestUrl = useCallback((v: string) => {
    setOutboundTestUrlState(v);
  }, []);

  const fetchAll = useCallback(async () => {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: keys.xray.config() }),
      queryClient.invalidateQueries({ queryKey: keys.xray.openvpnStatus() }),
    ]);
  }, [queryClient]);

  const fetchOutboundsTrafficCb = useCallback(async () => {
    await queryClient.invalidateQueries({ queryKey: keys.xray.outboundsTraffic() });
  }, [queryClient]);

  const saveMut = useMutation({
    mutationFn: async () => {
      const sentXraySetting = xraySettingRef.current;
      const sentTestUrl = normalizeOutboundTestUrl(outboundTestUrlRef.current);
      const sentSwitches = pendingSwitchesRef.current;
      const msg = await HttpUtil.post('/panel/api/xray/update', {
        xraySetting: sentXraySetting,
        outboundTestUrl: sentTestUrl,
        ...(sentSwitches.size > 0 && { subscriptionSwitches: encodeSwitches(sentSwitches) }),
      });
      return { msg, sentXraySetting, sentTestUrl };
    },
    onSuccess: ({ msg, sentXraySetting, sentTestUrl }) => {
      if (!msg?.success) return;
      setSavedXraySetting(sentXraySetting);
      setSavedOutboundTestUrl(sentTestUrl);
      queryClient.invalidateQueries({ queryKey: keys.xray.config() });
      queryClient.invalidateQueries({ queryKey: keys.xray.openvpnStatus() });
    },
  });

  const resetTrafficMut = useMutation({
    mutationFn: (tag: string) => HttpUtil.post('/panel/api/xray/resetOutboundsTraffic', { tag }),
    onSuccess: (msg) => {
      if (msg?.success) queryClient.invalidateQueries({ queryKey: keys.xray.outboundsTraffic() });
    },
  });

  const resetDefaultMut = useMutation({
    mutationFn: async (): Promise<Msg<XraySettingsValue>> => {
      const raw = await HttpUtil.get('/panel/api/setting/getDefaultJsonConfig');
      return parseMsg(raw, XraySettingsValueSchema, 'setting/getDefaultJsonConfig');
    },
    onSuccess: (msg) => {
      if (msg?.success && msg.obj) {
        const cloned = JSON.parse(JSON.stringify(msg.obj));
        setTemplateSettings(cloned);
      }
    },
  });

  const saveAll = useCallback(async () => {
    await saveMut.mutateAsync();
  }, [saveMut]);
  const resetOutboundsTraffic = useCallback(
    async (tag: string) => {
      await resetTrafficMut.mutateAsync(tag);
    },
    [resetTrafficMut],
  );
  const resetToDefault = useCallback(async () => {
    await resetDefaultMut.mutateAsync();
  }, [resetDefaultMut]);

  const spinning = saveMut.isPending || resetDefaultMut.isPending;

  // Shared POST + parse for a batch of outbound tests. The backend probes the
  // whole batch through one shared temp xray instance and returns results in
  // request order; this aligns them by index and shapes failures so every
  // input gets an OutboundTestResult.
  const postOutboundTestBatch = useCallback(
    async (outbounds: unknown[], effMode: string): Promise<OutboundTestResult[]> => {
      const failAll = (error: string): OutboundTestResult[] =>
        outbounds.map(() => ({ success: false, error, mode: effMode }));
      try {
        const raw = await HttpUtil.post('/panel/api/xray/testOutbounds', {
          outbounds: JSON.stringify(outbounds),
          allOutbounds: JSON.stringify(
            testableTemplateOutbounds(templateSettingsRef.current, externalOutboundsRef.current),
          ),
          mode: effMode,
        });
        const msg = parseMsg(raw, OutboundTestResultListSchema, 'xray/testOutbounds');
        if (!msg?.success || !Array.isArray(msg.obj)) return failAll(msg?.msg || 'Unknown error');
        const list = msg.obj;
        return outbounds.map(
          (_ob, i) => list[i] ?? { success: false, error: 'Missing result', mode: effMode },
        );
      } catch (e) {
        return failAll(String(e));
      }
    },
    [],
  );

  const testOutbound = useCallback(
    async (outbound: unknown, mode = 'tcp'): Promise<OutboundTestResult | null> => {
      if (!outbound) return null;
      const key = outboundTestKey(outbound);
      const effMode = mode === 'tcp' && isUdpOutbound(outbound) ? 'http' : mode;
      setOutboundTestStates((prev) => ({
        ...prev,
        [key]: { testing: true, result: null, mode: effMode },
      }));
      const [result] = await postOutboundTestBatch([outbound], effMode);
      setOutboundTestStates((prev) => ({ ...prev, [key]: { testing: false, result } }));
      return result.success ? result : null;
    },
    [postOutboundTestBatch],
  );

  const testAllOutbounds = useCallback(
    async (mode = 'tcp') => {
      const external = externalOutboundsRef.current;
      const templateList = testableTemplateOutbounds(templateSettingsRef.current, external);
      const subList = runningOutbounds(
        (subscriptionOutboundsRef.current || []) as Array<{ tag?: unknown; protocol?: unknown }>,
        resolveOutboundAvailability(templateSettingsRef.current, external),
      );
      if ((templateList.length === 0 && subList.length === 0) || testingAll) return;
      setTestingAll(true);
      try {
        const tcpQueue: unknown[] = [];
        // HTTP batches stay homogeneous (all template or all subscription) so a
        // tag shared between a template and a subscription outbound can't collide.
        const probeMode = mode === 'real' ? 'real' : 'http';
        const httpTplQueue: unknown[] = [];
        const httpSubQueue: unknown[] = [];
        const enqueue = (ob: { tag?: unknown; protocol?: unknown }, httpQueue: unknown[]) => {
          if (
            isOutboundProtocol(ob, 'blackhole') ||
            isOutboundProtocol(ob, 'loopback') ||
            ob?.tag === 'blocked'
          ) {
            return;
          }
          // freedom ("direct") and dns aren't proxies — skip them in every mode.
          if (isOutboundProtocol(ob, 'freedom') || isOutboundProtocol(ob, 'dns')) return;
          if (mode !== 'tcp' || isUdpOutbound(ob)) httpQueue.push(ob);
          else tcpQueue.push(ob);
        };
        templateList.forEach((ob) => enqueue(ob, httpTplQueue));
        subList.forEach((ob) => enqueue(ob, httpSubQueue));

        // TCP probes are dial-only and cheap server-side; per-item requests
        // keep results landing one by one.
        const runTcpLane = async () => {
          const queue = [...tcpQueue];
          const worker = async () => {
            while (queue.length > 0) {
              await testOutbound(queue.shift(), mode);
            }
          };
          await Promise.all(Array.from({ length: Math.min(8, queue.length) }, () => worker()));
        };
        // HTTP probes go out as chunked batches — one temp xray spawn per
        // chunk instead of one per outbound, with results landing per chunk.
        const runHttpQueue = async (httpQueue: unknown[]) => {
          for (let at = 0; at < httpQueue.length; at += HTTP_BATCH_CHUNK) {
            const chunk = httpQueue.slice(at, at + HTTP_BATCH_CHUNK);
            const keys = chunk.map(outboundTestKey);
            setOutboundTestStates((prev) => {
              const next = { ...prev };
              for (const key of keys) next[key] = { testing: true, result: null, mode: probeMode };
              return next;
            });
            const results = await postOutboundTestBatch(chunk, probeMode);
            setOutboundTestStates((prev) => {
              const next = { ...prev };
              keys.forEach((key, i) => {
                next[key] = { testing: false, result: results[i] };
              });
              return next;
            });
          }
        };
        // The backend rejects a second concurrent HTTP batch, so the two HTTP
        // queues run one after the other; TCP probes take no lock and run alongside.
        const runHttpLane = async () => {
          await runHttpQueue(httpTplQueue);
          await runHttpQueue(httpSubQueue);
        };
        await Promise.all([runTcpLane(), runHttpLane()]);
      } finally {
        setTestingAll(false);
      }
    },
    [testingAll, testOutbound, postOutboundTestBatch],
  );

  const saveDisabled =
    pendingSwitches.size === 0 &&
    savedXraySetting === xraySetting &&
    savedOutboundTestUrl === normalizeOutboundTestUrl(outboundTestUrl);

  const outboundsTraffic = useMemo(() => trafficQuery.data ?? [], [trafficQuery.data]);

  return useMemo(
    () => ({
      fetched,
      spinning,
      saveDisabled,
      fetchError,
      xraySetting,
      setXraySetting,
      templateSettings,
      setTemplateSettings,
      outboundTestUrl,
      setOutboundTestUrl,
      inboundTags,
      clientReverseTags,
      externalOutbounds,
      subscriptionOutbounds,
      subscriptionOutboundTags,
      subscriptionOutboundItems,
      subscriptionUnlistedItems,
      pendingSubscriptionSwitches: pendingSwitches,
      setSubscriptionOutboundEnabled,
      openvpnEnabled: config?.openvpnEnabled ?? false,
      openvpnStatuses: !openvpnStatusActive
        ? config?.openvpnStatuses
        : openvpnStatusQuery.dataUpdatedAt >= configQuery.dataUpdatedAt &&
            openvpnStatusQuery.data != null
          ? openvpnStatusQuery.data
          : config?.openvpnStatuses,
      outboundsTraffic,
      outboundTestStates,
      testingAll,
      fetchAll,
      fetchOutboundsTraffic: fetchOutboundsTrafficCb,
      resetOutboundsTraffic,
      testOutbound,
      testAllOutbounds,
      saveAll,
      resetToDefault,
    }),
    [
      fetched,
      spinning,
      saveDisabled,
      fetchError,
      xraySetting,
      setXraySetting,
      templateSettings,
      setTemplateSettings,
      outboundTestUrl,
      setOutboundTestUrl,
      inboundTags,
      clientReverseTags,
      externalOutbounds,
      subscriptionOutbounds,
      subscriptionOutboundTags,
      subscriptionOutboundItems,
      subscriptionUnlistedItems,
      pendingSwitches,
      setSubscriptionOutboundEnabled,
      config,
      configQuery.dataUpdatedAt,
      openvpnStatusActive,
      openvpnStatusQuery.data,
      openvpnStatusQuery.dataUpdatedAt,
      outboundsTraffic,
      outboundTestStates,
      testingAll,
      fetchAll,
      fetchOutboundsTrafficCb,
      resetOutboundsTraffic,
      testOutbound,
      testAllOutbounds,
      saveAll,
      resetToDefault,
    ],
  );
}
