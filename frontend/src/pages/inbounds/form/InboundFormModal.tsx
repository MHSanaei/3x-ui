import {
  TSUBASA_MAX_QUOTA_BYTES,
  TsubasaQuotaBytesSchema,
  TsubasaServerSettingsSchema,
} from '@/schemas/protocols/inbound/tsubasa';
import { NativeSelect } from '@/components/form/NativeSelect';
import { useEffect, useRef, useState, useId } from 'react';
import type { KeyboardEvent } from 'react';
import { useTranslation } from 'react-i18next';

import dayjs from 'dayjs';
import {
  Alert,
  ConfigProvider,
  Form,
  Input,
  InputNumber,
  Modal,
  Radio,
  Select,
  Switch,
  Tabs,
  message,
} from 'antd';
import { FormProvider, useForm, useWatch } from 'react-hook-form';

import {
  deriveWireguardPublicKey,
  HttpUtil,
  NumberFormatter,
  RandomUtil,
  SizeFormatter,
  Wireguard,
} from '@/utils';
import type { RealityScanResult, RealityWatchEntry } from '@/generated/types';
import {
  rawInboundToFormValues,
  formValuesToWirePayload,
  withoutClients,
} from '@/lib/xray/inbound-form-adapter';
import { createDefaultInboundSettings } from '@/lib/xray/inbound-defaults';
import { composeInboundTag, isAutoInboundTag, type InboundTagInput } from '@/lib/xray/inbound-tag';
import {
  canEnableReality,
  canEnableSniffing,
  canEnableStream,
  canEnableTls,
  canEnableTlsFlow,
  isProxyInbound,
  isSS2022,
} from '@/lib/xray/protocol-capabilities';
import {
  InboundDbFieldsSchema,
  InboundFormBaseSchema,
  InboundFormSchema,
  type InboundFormValues,
} from '@/schemas/forms/inbound-form';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { Protocols, TRAFFIC_RESETS } from '@/schemas/primitives';
import { newSockoptSettings } from '@/schemas/protocols/stream/sockopt';
import { HysteriaStreamSettingsSchema } from '@/schemas/protocols/stream/hysteria';
import {
  createHysteriaTlsSettingsWithDefaultCert,
  createMasqueTlsSettingsWithDefaultCert,
} from '@/lib/xray/inbound-tls-defaults';
import { MASQUE_DEFAULT_PATH } from '@/schemas/protocols/stream/masque';
import { NODE_ELIGIBLE_PROTOCOLS } from '@/lib/xray/node-protocols';
import { VLESS_AUTH_LABEL_KEYS, vlessEncryptionAuthKind } from '@/lib/xray/vless-encryption';
import { SniffingSchema } from '@/schemas/primitives/sniffing';
import { TcpStreamSettingsSchema } from '@/schemas/protocols/stream/tcp';
import { KcpStreamSettingsSchema } from '@/schemas/protocols/stream/kcp';
import { WsStreamSettingsSchema } from '@/schemas/protocols/stream/ws';
import { GrpcStreamSettingsSchema } from '@/schemas/protocols/stream/grpc';
import { HttpUpgradeStreamSettingsSchema } from '@/schemas/protocols/stream/httpupgrade';
import { XHttpStreamSettingsSchema } from '@/schemas/protocols/stream/xhttp';
import { XDriveStreamSettingsSchema } from '@/schemas/protocols/stream/xdrive';
import { DateTimePicker } from '@/components/form';
import { FinalMaskField } from '@/lib/xray/forms/fields';
import XDriveForm from '@/lib/xray/forms/transport/XDriveForm';
import './InboundFormModal.css';

import { AdvancedAllEditor, AdvancedSliceEditor } from './advanced-editors';
import InboundTagPreview from './InboundTagPreview';
import { formatInboundIssue, formatInboundValidation } from './formatValidationError';
import {
  AmneziawgFields,
  HttpFields,
  HysteriaFields,
  MasqueSettingsFields,
  MasqueStreamFields,
  MixedFields,
  MtprotoFields,
  ShadowsocksFields,
  TuicFields,
  TsubasaFields,
  TunFields,
  TunnelFields,
  VlessFields,
  WireguardFields,
} from './protocols';
import {
  GrpcForm,
  HttpUpgradeForm,
  KcpForm,
  RawForm,
  SockoptForm,
  WsForm,
  XhttpForm,
} from './transport';
import { RealityForm, TlsForm } from './security';
import { useSecurityActions } from './useSecurityActions';
import { useInboundFallbacks } from './useInboundFallbacks';
import FallbacksCard from './FallbacksCard';
import SniffingTab from './SniffingTab';

import type { DBInbound } from '@/models/dbinbound';
import type { NodeRecord } from '@/api/queries/useNodesQuery';

const PROTOCOL_OPTIONS = Object.values(Protocols).map((p) => ({ value: p, label: p }));
const SHARE_ADDR_STRATEGIES = ['node', 'listen', 'custom'] as const;
const SHARE_ADDR_HOSTNAME_RE =
  /^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$/;

function inboundPopupContainer(trigger?: HTMLElement): HTMLElement {
  return (
    trigger?.closest<HTMLElement>('.ant-modal-body') ?? trigger?.parentElement ?? document.body
  );
}

function loopInboundFocus(event: KeyboardEvent<HTMLDivElement>) {
  if (event.key !== 'Tab') return;
  const first = event.currentTarget.querySelector<HTMLButtonElement>(
    '.ant-modal-close:not(:disabled)',
  );
  const last = Array.from(
    event.currentTarget.querySelectorAll<HTMLButtonElement>(
      '.ant-modal-footer button:not(:disabled)',
    ),
  ).at(-1);
  if (first && last && event.target === (event.shiftKey ? first : last)) {
    event.preventDefault();
    (event.shiftKey ? last : first).focus();
  }
}

function isValidShareAddrInput(value: string): boolean {
  const v = value.trim();
  if (v.length === 0) return true;
  if (v.includes('://') || v.startsWith('//') || /[/?#@]/.test(v)) return false;
  if (v.startsWith('[')) {
    if (!v.endsWith(']')) return false;
    try {
      new URL(`http://${v}`);
      return true;
    } catch {
      return false;
    }
  }
  if (v.includes(':')) {
    try {
      new URL(`http://[${v}]`);
      return true;
    } catch {
      return false;
    }
  }
  return SHARE_ADDR_HOSTNAME_RE.test(v);
}

interface RhfValidationIssue {
  path: PropertyKey[];
  message: string;
}

function firstRhfValidationIssue(
  value: unknown,
  path: PropertyKey[] = [],
): RhfValidationIssue | null {
  if (!value || typeof value !== 'object') return null;
  const record = value as Record<string, unknown>;
  // `type` is what marks a react-hook-form leaf FieldError; anything else is a group.
  if ('type' in record) {
    return { path, message: typeof record.message === 'string' ? record.message : '' };
  }
  for (const key of Object.keys(record)) {
    const issue = firstRhfValidationIssue(record[key], [...path, key]);
    if (issue) return issue;
  }
  return null;
}

function tabForValidationPath(path: PropertyKey[]): string {
  if (path[0] === 'settings' && path[1] === 'server' && path[2] === 'portEnd') return 'basic';
  if (path[0] === 'settings') return 'protocol';
  if (path[0] === 'sniffing') return 'sniffing';
  if (path[0] === 'streamSettings') {
    if (path[1] === 'security' || path[1] === 'realitySettings' || path[1] === 'tlsSettings')
      return 'security';
    return 'stream';
  }
  return 'basic';
}

interface InboundFormModalProps {
  open: boolean;
  onClose: () => void;
  onSaved: () => void;
  isCurrentView?: () => boolean;
  mode: 'add' | 'edit';
  dbInbound: DBInbound | null;
  dbInbounds: DBInbound[];
  availableNodes?: NodeRecord[];
  availableNodesFetched?: boolean;
  tsubasaAvailable?: boolean;
}

function buildAddModeValues(): InboundFormValues {
  const settings = createDefaultInboundSettings('vless') ?? undefined;
  return rawInboundToFormValues({
    protocol: 'vless',
    settings,
    streamSettings: {
      network: 'tcp',
      security: 'none',
      tcpSettings: TcpStreamSettingsSchema.parse({ header: { type: 'none' } }),
    },
    sniffing: SniffingSchema.parse({}),
    port: RandomUtil.randomInteger(10000, 60000),
    listen: '',
    tag: '',
    enable: true,
    trafficReset: 'never',
  });
}

/*
 * Switching `network` swaps which per-network key (tcpSettings, wsSettings,
 * grpcSettings, ...) appears on the wire. Seed each network's blob with its
 * Zod schema defaults so every field inside the network sub-form has a
 * defined starting value (KCP needs MTU=1350 etc., XHTTP needs the ""
 * sentinels so the "Default" option shows instead of blank).
 */
function newStreamSlice(n: string): Record<string, unknown> {
  switch (n) {
    case 'tcp':
      return TcpStreamSettingsSchema.parse({ header: { type: 'none' } });
    case 'kcp':
      return KcpStreamSettingsSchema.parse({});
    case 'ws':
      return WsStreamSettingsSchema.parse({});
    case 'grpc':
      return GrpcStreamSettingsSchema.parse({});
    case 'httpupgrade':
      return HttpUpgradeStreamSettingsSchema.parse({});
    case 'xhttp':
      return XHttpStreamSettingsSchema.parse({});
    case 'xdrive':
      return XDriveStreamSettingsSchema.parse({});
    default:
      return {};
  }
}

export default function InboundFormModal({
  open,
  onClose,
  onSaved,
  isCurrentView,
  mode,
  dbInbound,
  dbInbounds,
  availableNodes,
  availableNodesFetched = true,
  tsubasaAvailable = false,
}: InboundFormModalProps) {
  const { t } = useTranslation();
  const uid = useId();
  const [messageApi, messageContextHolder] = message.useMessage();
  const [modal, modalContextHolder] = Modal.useModal();
  const methods = useForm<InboundFormValues>({ defaultValues: buildAddModeValues() });
  const setV = methods.setValue as unknown as (name: string, value: unknown) => void;
  const getV = methods.getValues as unknown as (name?: string) => unknown;
  const control = methods.control;
  const [saving, setSaving] = useState(false);
  const savedInboundId = useRef<number | null>(null);
  const [scanning, setScanning] = useState(false);
  const [scanResult, setScanResult] = useState<RealityScanResult | null>(null);
  const [formSession, setFormSession] = useState(0);
  const [activeTab, setActiveTab] = useState('basic');
  const {
    fallbacks,
    hasStoredFallbacks,
    fallbacksLoaded,
    fallbackChildOptions,
    loadFallbacks,
    saveFallbacks,
    addFallback,
    updateFallback,
    removeFallback,
    moveFallback,
    addAllFallbacks,
  } = useInboundFallbacks(dbInbound, dbInbounds);

  const selectableNodes = (availableNodes || []).filter((n) => n.enable);
  const protocol = (useWatch({ control, name: 'protocol' }) ?? '') as string;
  const isNodeEligible = !!NODE_ELIGIBLE_PROTOCOLS[protocol];
  const allowTsubasa =
    mode === 'edit'
      ? dbInbound?.protocol === Protocols.TSUBASA
      : tsubasaAvailable && !dbInbounds.some((row) => row.protocol === Protocols.TSUBASA);
  /*
   * The `node` share-address strategy only means something when the inbound can
   * actually live on a node — otherwise the node address it would resolve to is
   * always empty. Offer it only then; `listen`/`custom` work for local inbounds.
   */
  const nodeShareOptionAvailable = selectableNodes.length > 0 && isNodeEligible;
  const vlessDecryption = useWatch({ control, name: 'settings.decryption' }) ?? '';
  const vlessEncryption = useWatch({ control, name: 'settings.encryption' }) ?? '';
  const ssMethod = useWatch({ control, name: 'settings.method' });
  const isSSWith2022 = isSS2022({
    protocol,
    settings: typeof ssMethod === 'string' ? { method: ssMethod } : {},
  });
  const mixedUdpOn = (useWatch({ control, name: 'settings.udp' }) ?? false) as boolean;
  const network = (useWatch({ control, name: 'streamSettings.network' }) ?? '') as string;
  const security = (useWatch({ control, name: 'streamSettings.security' }) ?? 'none') as string;
  const proxyInbound = isProxyInbound(protocol);
  const streamEnabled = proxyInbound || canEnableStream({ protocol });
  const sniffingSupported = canEnableSniffing({ protocol });
  /*
   * Wireguard (always a UDP listener) and Tunnel (dokodemo-door) expose no
   * user-selectable transport — their stream tab is just sockopt, which is all
   * Tunnel's TProxy/redirect mode needs (sockopt.tproxy). Hysteria carries its
   * own dedicated transport form. For all of these the RAW/mKCP/WS/... network
   * picker and the per-network sub-forms are hidden.
   */
  const hasSelectableTransport =
    !proxyInbound &&
    protocol !== Protocols.HYSTERIA &&
    protocol !== Protocols.MASQUE &&
    protocol !== Protocols.WIREGUARD &&
    protocol !== Protocols.TUNNEL &&
    protocol !== Protocols.TUIC &&
    protocol !== Protocols.TSUBASA;

  const wPort = useWatch({ control, name: 'port' });
  const wListen = (useWatch({ control, name: 'listen' }) ?? '') as string;
  const isUdsListen = wListen.startsWith('/') || wListen.startsWith('@');
  const wNodeId = useWatch({ control, name: 'nodeId' }) ?? null;
  const shareAddrStrategy = useWatch({ control, name: 'shareAddrStrategy' }) ?? 'node';
  const wTag = (useWatch({ control, name: 'tag' }) ?? '') as string;
  const wSsNetwork = useWatch({ control, name: 'settings.network' });
  const wTunnelNetwork = useWatch({ control, name: 'settings.allowedNetwork' });
  const wTsubasaTransport = useWatch({ control, name: 'settings.server.transport' });
  const wAlpn = useWatch({ control, name: 'streamSettings.tlsSettings.alpn' });
  const alpnKey = Array.isArray(wAlpn) ? wAlpn.join(',') : '';
  const wTotal = (useWatch({ control, name: 'total' }) as number | undefined) ?? 0;
  const wExpiry = (useWatch({ control, name: 'expiryTime' }) as number | undefined) ?? 0;
  const trafficReset = useWatch({ control, name: 'trafficReset' }) ?? 'never';
  const autoTagRef = useRef(true);
  const lastWrittenTagRef = useRef<string | null>('');
  const realityWatchDraft = useRef<RealityWatchEntry | null>(null);
  const editedInboundId = useRef<number | null>(null);
  const currentTagInput = (): InboundTagInput => ({
    port: typeof wPort === 'number' ? wPort : 0,
    nodeId: typeof wNodeId === 'number' ? wNodeId : null,
    protocol,
    streamSettings: { network, tlsSettings: { alpn: wAlpn } },
    settings: {
      network: wSsNetwork,
      allowedNetwork: wTunnelNetwork,
      udp: mixedUdpOn,
      server: { transport: wTsubasaTransport ?? undefined },
    },
  });
  const hasVlessDecryption =
    protocol === Protocols.VLESS && vlessDecryption !== '' && vlessDecryption !== 'none';
  const isFallbackHost =
    !hasVlessDecryption &&
    (protocol === Protocols.VLESS || protocol === Protocols.TROJAN) &&
    network === 'tcp' &&
    (security === 'tls' || security === 'reality');

  const {
    genRealityKeypair,
    clearRealityKeypair,
    genMldsa65,
    clearMldsa65,
    scanRealityTarget,
    scanRealityCandidates,
    applyRealityScanResult,
    randomizeShortIds,
    randomizeSpiderX,
    getNewEchCert,
    clearEchCert,
    pinFromCert,
    pinFromRemote,
    setCertFromPanel,
    clearCertFiles,
    onSecurityChange,
  } = useSecurityActions({
    methods,
    setSaving,
    messageApi,
    modal,
    nodeId: typeof wNodeId === 'number' ? wNodeId : null,
    setScanResult,
    setScanning,
    open,
    sessionKey: formSession,
  });

  const toggleSockopt = (on: boolean) => {
    if (on) {
      setV('streamSettings.sockopt', newSockoptSettings());
    } else {
      setV('streamSettings.sockopt', undefined);
    }
  };
  const wgSecretKey = useWatch({ control, name: 'settings.secretKey' });
  const wgPubKey = deriveWireguardPublicKey(wgSecretKey);

  const regenInboundWg = () => {
    const kp = Wireguard.generateKeypair();
    setV('settings.secretKey', kp.privateKey);
  };

  // AmneziaWG uses the same Curve25519 keys as WireGuard, just nested under
  // settings.server instead of flat on settings — see amneziawg.ts. Unlike
  // WireGuard's Xray-native inbound (which re-derives its public key at
  // runtime and never stores one), AmneziaWG's server.publicKey is a real,
  // persisted field the Go backend reads directly, so it must be kept in
  // sync even when the user free-types a new private key instead of using
  // the regenerate button.
  const awgPrivateKey = useWatch({ control, name: 'settings.server.privateKey' });
  const awgPubKey = deriveWireguardPublicKey(awgPrivateKey);

  useEffect(() => {
    if (protocol === Protocols.AMNEZIAWG) {
      setV('settings.server.publicKey', awgPubKey);
    }
    /* eslint-disable-next-line react-hooks/exhaustive-deps */
  }, [awgPubKey, protocol]);

  const regenInboundAwg = () => {
    const kp = Wireguard.generateKeypair();
    setV('settings.server.privateKey', kp.privateKey);
    setV('settings.server.publicKey', kp.publicKey);
  };

  const matchesVlessAuth = (
    block: { id?: string; label?: string } | undefined | null,
    authId: string,
  ) => {
    if (block?.id === authId) return true;
    const label = (block?.label || '').toLowerCase().replace(/[-_\s]/g, '');
    if (authId === 'mlkem768')
      return label.includes('mlkem768') && !label.includes('xorpub') && !label.includes('random');
    if (authId === 'x25519')
      return label.includes('x25519') && !label.includes('xorpub') && !label.includes('random');
    if (authId === 'mlkem768_xorpub') return label.includes('mlkem768') && label.includes('xorpub');
    if (authId === 'mlkem768_random') return label.includes('mlkem768') && label.includes('random');
    if (authId === 'x25519_xorpub') return label.includes('x25519') && label.includes('xorpub');
    if (authId === 'x25519_random') return label.includes('x25519') && label.includes('random');
    return false;
  };

  const getNewVlessEnc = async (authId: string) => {
    if (!authId) return;
    setSaving(true);
    try {
      const msg = await HttpUtil.get('/panel/api/server/getNewVlessEnc');
      if (!msg?.success) return;
      const obj = msg.obj as {
        auths?: { decryption: string; encryption: string; label?: string; id?: string }[];
      };
      const block = (obj.auths || []).find((a) => matchesVlessAuth(a, authId));
      if (!block) return;
      setV('settings.decryption', block.decryption);
      setV('settings.encryption', block.encryption);
    } finally {
      setSaving(false);
    }
  };

  const clearVlessEnc = () => {
    setV('settings.decryption', 'none');
    setV('settings.encryption', 'none');
  };

  const vlessAuthKind = vlessEncryptionAuthKind(
    typeof vlessEncryption === 'string' ? vlessEncryption : '',
  );
  const selectedVlessAuth = (() => {
    const enc = typeof vlessEncryption === 'string' ? vlessEncryption : '';
    if (!enc || enc === 'none') return 'None';
    if (!vlessAuthKind) return t('pages.inbounds.vlessAuthCustom');
    return t(VLESS_AUTH_LABEL_KEYS[vlessAuthKind]);
  })();

  useEffect(() => {
    if (!open) return;
    const initial =
      mode === 'edit' && dbInbound
        ? withoutClients(rawInboundToFormValues(dbInbound))
        : buildAddModeValues();
    methods.reset(initial);
    setFormSession((n) => n + 1);
    realityWatchDraft.current = null;
    editedInboundId.current = mode === 'edit' && dbInbound ? dbInbound.id : null;
    savedInboundId.current = null;
    setScanning(false);
    setScanResult(null);
    setActiveTab('basic');
    const initialTag = (initial.tag ?? '') as string;
    autoTagRef.current = isAutoInboundTag(initialTag, {
      port: initial.port ?? 0,
      nodeId: initial.nodeId ?? null,
      protocol: initial.protocol,
      streamSettings: (initial.streamSettings ?? {}) as Record<string, unknown>,
      settings: (initial.settings ?? {}) as Record<string, unknown>,
    });
    lastWrittenTagRef.current = initialTag;
    if (
      mode === 'edit' &&
      dbInbound &&
      (dbInbound.protocol === Protocols.VLESS || dbInbound.protocol === Protocols.TROJAN)
    ) {
      loadFallbacks(dbInbound.id);
    } else {
      loadFallbacks(null);
    }

    /* eslint-disable-next-line react-hooks/exhaustive-deps */
  }, [open, mode, dbInbound, methods]);

  useEffect(() => {
    if (!open) return;
    // Read live: on open this runs before wTag has rendered the reset value (#7872).
    const currentTag = (getV('tag') as string | undefined) ?? '';
    if (currentTag === lastWrittenTagRef.current) return;
    // The operator edited the tag, so a later return to the recorded value is an edit too.
    lastWrittenTagRef.current = null;
    autoTagRef.current = isAutoInboundTag(currentTag, currentTagInput());
    /* eslint-disable-next-line react-hooks/exhaustive-deps */
  }, [open, wTag]);

  useEffect(() => {
    if (!open || !autoTagRef.current) return;
    const next = composeInboundTag(currentTagInput());
    if (next !== ((getV('tag') as string | undefined) ?? '')) {
      lastWrittenTagRef.current = next;
      setV('tag', next);
    }
    /* eslint-disable-next-line react-hooks/exhaustive-deps */
  }, [
    open,
    wPort,
    wNodeId,
    protocol,
    network,
    mixedUdpOn,
    wSsNetwork,
    wTunnelNetwork,
    alpnKey,
    wTsubasaTransport,
  ]);

  /*
   * Keep the strategy value inside the visible option set: when `node` isn't
   * offered (no node, or a protocol that can't deploy to one) fall back to
   * `listen`, which yields the same link for a local inbound. Mirrors how the
   * protocol reset drops a nodeId that no longer applies.
   * Only downgrade once the inputs this decision depends on are settled, so a
   * persisted `node` strategy is never clobbered by transient mount state (#5375).
   */
  useEffect(() => {
    if (!open) return;
    if (!protocol) return;
    const current = getV('shareAddrStrategy') as InboundFormValues['shareAddrStrategy'] | undefined;
    if (protocol === Protocols.MTPROTO) {
      if (current !== 'listen') setV('shareAddrStrategy', 'listen');
      if (getV('shareAddr')) setV('shareAddr', '');
      return;
    }
    if (!availableNodesFetched) return;
    if (!nodeShareOptionAvailable && (current ?? 'node') === 'node') {
      setV('shareAddrStrategy', 'listen');
    }
    /* eslint-disable-next-line react-hooks/exhaustive-deps */
  }, [open, availableNodesFetched, protocol, nodeShareOptionAvailable, shareAddrStrategy]);

  /*
   * Protocol picker reset cascades through the form — clearing the settings DU
   * branch and dropping a nodeId that no longer applies. Only a real user
   * change (type === 'change') triggers it; programmatic setValue (advanced
   * JSON edits, open reset) must not, matching the legacy onValuesChange.
   */
  useEffect(() => {
    if (mode === 'edit') return;
    /* eslint-disable-next-line react-hooks/incompatible-library */
    const sub = methods.watch((_value, { name, type }) => {
      if (name !== 'protocol' || type !== 'change') return;
      const next = getV('protocol') as string;
      const settings = createDefaultInboundSettings(next) ?? undefined;
      setV('settings', settings);
      if (!NODE_ELIGIBLE_PROTOCOLS[next]) {
        setV('nodeId', null);
      }
      if (next !== Protocols.VLESS) {
        setV('disableFlow', false);
      }
      if (next === Protocols.TSUBASA) {
        setV('streamSettings', undefined);
        setV('listen', '');
        setV('total', 0);
        setV('trafficReset', 'never');
        setV('preserveClientTraffic', false);
        setV('port', 15300);
        setV('enable', false);
      } else if (next === Protocols.HYSTERIA) {
        setV('streamSettings', {
          network: 'hysteria',
          security: 'tls',
          hysteriaSettings: HysteriaStreamSettingsSchema.parse({}),
          tlsSettings: createHysteriaTlsSettingsWithDefaultCert(),
          finalmask: {
            tcp: [],
            udp: [
              {
                type: 'salamander',
                settings: { password: RandomUtil.randomLowerAndNum(16) },
              },
            ],
          },
        });
      } else if (next === Protocols.MASQUE) {
        setV('streamSettings', {
          network: 'masque',
          security: 'tls',
          masqueSettings: { path: MASQUE_DEFAULT_PATH },
          tlsSettings: createMasqueTlsSettingsWithDefaultCert(),
        });
      } else if (next === Protocols.WIREGUARD || next === Protocols.TUNNEL) {
        setV('streamSettings', { security: 'none' });
      } else if (isProxyInbound(next)) {
        setV('streamSettings', { network: 'tcp', security: 'none', tcpSettings: {} });
      } else {
        const current = getV('streamSettings') as { network?: string } | undefined;
        if (current?.network === 'hysteria' || current?.network === 'masque' || !current?.network) {
          setV('streamSettings', { network: 'tcp', security: 'none', tcpSettings: {} });
        }
      }
    });
    return () => sub.unsubscribe();
    /* eslint-disable-next-line react-hooks/exhaustive-deps */
  }, [mode, methods]);

  const saveValues = async () => {
    if (isCurrentView?.() === false) return;
    // settings.fallbacks has no bound field; shouldUnregister=false keeps it from
    // the reset object. Only Tsubasa edits its client roster with the inbound.
    const values = methods.getValues() as InboundFormValues;
    const parsed = InboundFormSchema.safeParse(values);
    if (!parsed.success) {
      const issues = parsed.error.issues;
      setActiveTab(tabForValidationPath(issues[0].path));
      messageApi.error(formatInboundValidation(issues, values, t));
      console.error(
        '[InboundFormModal] schema validation failed:',
        issues.map((issue) => formatInboundIssue(issue, values, t)),
      );
      return;
    }
    if (saving) return;
    if (!fallbacksLoaded) {
      messageApi.error(t('pages.inbounds.fallbacks.saveFailed'));
      return;
    }
    if (!isFallbackHost && fallbacks.length > 0) {
      setActiveTab('protocol');
      messageApi.error(
        t(
          hasVlessDecryption
            ? 'pages.inbounds.fallbacks.decryptionConflict'
            : 'pages.inbounds.fallbacks.needsTls',
        ),
      );
      return;
    }
    if (
      parsed.data.protocol === Protocols.SHADOWSOCKS &&
      parsed.data.streamSettings?.security === 'reality' &&
      parsed.data.settings?.network !== 'tcp'
    ) {
      setActiveTab('protocol');
      messageApi.error(t('pages.inbounds.form.shadowsocksRealityTcpOnly'));
      return;
    }
    setSaving(true);
    try {
      const existingId = mode === 'edit' ? dbInbound?.id : savedInboundId.current;
      const payload = formValuesToWirePayload(parsed.data, { omitClients: !!existingId });
      if (parsed.data.protocol === Protocols.TSUBASA) {
        if (!allowTsubasa || (existingId && !dbInbound?.tsubasaRevision)) {
          messageApi.error(t('pages.inbounds.tsubasa.unavailable'));
          return;
        }
        if (existingId) payload.tsubasaRevision = dbInbound?.tsubasaRevision;
      }
      const clearFallbacks = !isFallbackHost && hasStoredFallbacks;
      const url = existingId
        ? `/panel/api/inbounds/update/${existingId}`
        : '/panel/api/inbounds/add';
      const msg =
        existingId && clearFallbacks
          ? await HttpUtil.post(url, payload, { params: { clearFallbacks: true } })
          : await HttpUtil.post(url, payload);
      if (isCurrentView?.() === false) return;
      if (msg?.success) {
        const obj = msg.obj as { id?: number; Id?: number } | null;
        const masterId = existingId ?? obj?.id ?? obj?.Id ?? 0;
        if (isFallbackHost && masterId) {
          savedInboundId.current = masterId;
          if (!(await saveFallbacks(masterId))) {
            messageApi.error(t('pages.inbounds.fallbacks.saveFailed'));
            return;
          }
        }
        const watch = realityWatchDraft.current;
        if (
          isCurrentView?.() !== false &&
          mode === 'add' &&
          masterId &&
          parsed.data.streamSettings?.security === 'reality' &&
          watch &&
          (watch.auto || watch.spares.length)
        ) {
          await HttpUtil.post(`/panel/api/realityWatch/save/${masterId}`, watch, {
            headers: { 'Content-Type': 'application/json' },
          });
        }
        onSaved();
        onClose();
      }
    } finally {
      setSaving(false);
    }
  };

  /*
   * Field errors render inline, but every tab is force-rendered, so an error on
   * a hidden tab looks like a dead Save button — jump to it and say what broke.
   */
  const submit = methods.handleSubmit(saveValues, (errors) => {
    const issue = firstRhfValidationIssue(errors);
    if (!issue) return;
    setActiveTab(tabForValidationPath(issue.path));
    messageApi.error(formatInboundIssue(issue, methods.getValues(), t));
  });

  const title =
    mode === 'edit' ? t('pages.inbounds.modifyInbound') : t('pages.inbounds.addInbound');

  const okText = mode === 'edit' ? t('pages.clients.submitEdit') : t('create');

  const basicTab = (
    <>
      {mode === 'add' && (
        <FormField name="enable" label={t('enable')} valueProp="checked">
          <Switch id="inbound-enable" />
        </FormField>
      )}

      <FormField name="remark" label={t('pages.inbounds.remark')}>
        <Input />
      </FormField>

      {selectableNodes.length > 0 && isNodeEligible && (
        <FormField name="nodeId" label={t('pages.inbounds.deployTo')}>
          <Select
            showSearch
            disabled={mode === 'edit'}
            placeholder={t('pages.inbounds.localPanel')}
            allowClear
            options={selectableNodes.map((n) => ({
              value: n.id,
              // Same rule as the clone target picker: only online is
              // deployable (`unknown` = no heartbeat yet).
              label: `${n.name}${n.status === 'online' ? '' : ` (${n.status || 'offline'})`}`,
              disabled: n.status !== 'online',
            }))}
          />
        </FormField>
      )}

      <FormField
        name="protocol"
        label={t('pages.inbounds.protocol')}
        tooltip={
          protocol === Protocols.TSUBASA
            ? `${t('pages.inbounds.tsubasa.warning')} ${t('pages.inbounds.tsubasa.limits')}`
            : undefined
        }
      >
        <NativeSelect
          id="protocol"
          disabled={mode === 'edit'}
          options={PROTOCOL_OPTIONS.filter(
            (option) => option.value !== Protocols.TSUBASA || allowTsubasa,
          )}
        />
      </FormField>

      {open && mode === 'edit' && dbInbound && (
        <>
          <FormField name="tag" label={t('pages.inbounds.changeIdLabel')}>
            <Input />
          </FormField>
          <InboundTagPreview inboundId={dbInbound.id} originalTag={dbInbound.tag} tag={wTag} />
        </>
      )}

      <FormField
        name="listen"
        label={t('pages.inbounds.address')}
        tooltip={t('pages.inbounds.form.listenHelp')}
      >
        <Input placeholder={t('pages.inbounds.monitorDesc')} />
      </FormField>

      {protocol !== Protocols.MTPROTO && (
        <>
          <FormField
            name="shareAddrStrategy"
            label={t('pages.inbounds.form.shareAddrStrategy')}
            tooltip={t('pages.inbounds.form.shareAddrStrategyHelp')}
          >
            <NativeSelect
              options={SHARE_ADDR_STRATEGIES.filter(
                (strategy) => strategy !== 'node' || nodeShareOptionAvailable,
              ).map((strategy) => ({
                value: strategy,
                label: t(`pages.inbounds.form.shareAddrStrategyOptions.${strategy}`),
              }))}
            />
          </FormField>

          {shareAddrStrategy === 'custom' && (
            <FormField
              name="shareAddr"
              label={t('pages.inbounds.form.shareAddr')}
              tooltip={t('pages.inbounds.form.shareAddrHelp')}
              rules={{
                validate: (value) =>
                  isValidShareAddrInput(String(value ?? '')) ||
                  t('pages.inbounds.form.shareAddrHelp'),
              }}
            >
              <Input placeholder="edge.example.com" />
            </FormField>
          )}
        </>
      )}

      <FormField
        name="subSortIndex"
        label={t('pages.inbounds.form.subSortIndex')}
        tooltip={t('pages.inbounds.form.subSortIndexHelp')}
      >
        <InputNumber />
      </FormField>

      <FormField
        name="excludeFromSub"
        valueProp="checked"
        label={t('pages.inbounds.form.excludeFromSub')}
        tooltip={t('pages.inbounds.form.excludeFromSubHelp')}
      >
        <Switch />
      </FormField>

      {protocol === Protocols.VLESS && (
        <FormField
          name="disableFlow"
          valueProp="checked"
          label={t('pages.inbounds.form.disableFlow')}
          tooltip={t('pages.inbounds.form.disableFlowHelp')}
        >
          <Switch />
        </FormField>
      )}

      <FormField
        name="port"
        label={t('pages.inbounds.port')}
        rules={{ validate: rhfZodValidate(InboundFormBaseSchema.shape.port) }}
      >
        <InputNumber min={isUdsListen ? 0 : 1} max={65535} />
      </FormField>
      {protocol === Protocols.TSUBASA && (
        <FormField
          name="settings.server.portEnd"
          label={t('pages.inbounds.tsubasa.portEnd')}
          tooltip={t('pages.inbounds.tsubasa.portEndHelp')}
          rules={{ validate: rhfZodValidate(TsubasaServerSettingsSchema.shape.portEnd) }}
        >
          <InputNumber min={1} max={65535} precision={0} placeholder={String(wPort ?? '')} />
        </FormField>
      )}

      {protocol === Protocols.TSUBASA && (
        <FormField
          name="total"
          label={t('pages.inbounds.tsubasa.inboundQuotaBytes')}
          tooltip={t('pages.inbounds.tsubasa.quotaBytesHelp')}
          rules={{ validate: rhfZodValidate(TsubasaQuotaBytesSchema) }}
          transform={{ input: (value) => value ?? 0, output: (value) => value ?? 0 }}
        >
          <InputNumber
            min={0}
            max={TSUBASA_MAX_QUOTA_BYTES}
            precision={0}
            style={{ width: '100%' }}
          />
        </FormField>
      )}
      {protocol !== Protocols.TSUBASA && (
        <>
          <Form.Item
            htmlFor={`${uid}-totalFlow`}
            label={t('pages.inbounds.totalFlow')}
            tooltip={t('pages.inbounds.meansNoLimit')}
          >
            <InputNumber
              id={`${uid}-totalFlow`}
              aria-describedby={`${uid}-totalFlow-hint`}
              value={wTotal ? Math.round((wTotal / SizeFormatter.ONE_GB) * 100) / 100 : 0}
              min={0}
              step={1}
              onChange={(v) => {
                const bytes = NumberFormatter.toFixed((Number(v) || 0) * SizeFormatter.ONE_GB, 0);
                setV('total', bytes);
              }}
            />
            <span id={`${uid}-totalFlow-hint`} hidden>
              {t('pages.inbounds.meansNoLimit')}
            </span>
          </Form.Item>

          <FormField name="trafficReset" label={t('pages.inbounds.periodicTrafficResetTitle')}>
            <NativeSelect
              options={TRAFFIC_RESETS.map((r) => ({
                value: r,
                label: t(`pages.inbounds.periodicTrafficReset.${r}`),
              }))}
            />
          </FormField>

          {trafficReset === 'monthly' && (
            <FormField
              name="trafficResetDay"
              label={t('pages.inbounds.periodicTrafficResetDay')}
              rules={{ validate: rhfZodValidate(InboundDbFieldsSchema.shape.trafficResetDay) }}
            >
              <InputNumber min={1} max={31} />
            </FormField>
          )}

          {trafficReset !== 'never' && (
            <FormField
              name="preserveClientTraffic"
              valueProp="checked"
              label={t('pages.inbounds.preserveClientTraffic')}
              tooltip={
                <span style={{ whiteSpace: 'pre-line' }}>
                  {t('pages.inbounds.preserveClientTrafficHelp')}
                </span>
              }
            >
              <Switch />
            </FormField>
          )}
        </>
      )}
      <Form.Item
        htmlFor={`${uid}-expiryTime`}
        label={t('pages.inbounds.expireDate')}
        tooltip={t('pages.inbounds.leaveBlankToNeverExpire')}
      >
        <DateTimePicker
          id={`${uid}-expiryTime`}
          aria-describedby={`${uid}-expiryTime-hint`}
          value={wExpiry > 0 ? dayjs(wExpiry) : null}
          onChange={(d) => setV('expiryTime', d ? d.valueOf() : 0)}
        />
        <span id={`${uid}-expiryTime-hint`} hidden>
          {t('pages.inbounds.leaveBlankToNeverExpire')}
        </span>
      </Form.Item>
    </>
  );

  const fallbacksCard = (
    <FallbacksCard
      canAdd={isFallbackHost && fallbacksLoaded}
      fallbacks={fallbacks}
      fallbackChildOptions={fallbackChildOptions}
      addFallback={addFallback}
      updateFallback={updateFallback}
      removeFallback={removeFallback}
      moveFallback={moveFallback}
      addAllFallbacks={addAllFallbacks}
    />
  );

  const protocolTab = (
    <>
      {protocol === Protocols.WIREGUARD && (
        <WireguardFields wgPubKey={wgPubKey} regenInboundWg={regenInboundWg} />
      )}

      {protocol === Protocols.AMNEZIAWG && (
        <AmneziawgFields
          awgPubKey={awgPubKey}
          regenInboundAwg={regenInboundAwg}
          editing={mode === 'edit'}
        />
      )}

      {protocol === Protocols.TUIC && <TuicFields key={formSession} />}
      {protocol === Protocols.TSUBASA && <TsubasaFields key={formSession} />}

      {protocol === Protocols.MASQUE && <MasqueSettingsFields />}

      {protocol === Protocols.TUN && <TunFields />}

      {protocol === Protocols.TUNNEL && <TunnelFields />}

      {protocol === Protocols.HTTP && <HttpFields />}
      {protocol === Protocols.MIXED && <MixedFields mixedUdpOn={mixedUdpOn} />}

      {protocol === Protocols.MTPROTO && <MtprotoFields />}

      {protocol === Protocols.SHADOWSOCKS && <ShadowsocksFields isSSWith2022={isSSWith2022} />}

      {protocol === Protocols.VLESS && (
        <VlessFields
          saving={saving}
          selectedVlessAuth={selectedVlessAuth}
          vlessAuthKind={vlessAuthKind}
          visionCapable={canEnableTlsFlow({
            protocol,
            settings: { decryption: vlessDecryption, encryption: vlessEncryption },
            streamSettings: { network, security },
          })}
          getNewVlessEnc={getNewVlessEnc}
          clearVlessEnc={clearVlessEnc}
        />
      )}

      {(isFallbackHost || fallbacks.length > 0) && fallbacksCard}
      {hasVlessDecryption && (
        <Alert
          className="mt-12"
          type="warning"
          showIcon
          title={t('pages.inbounds.fallbacks.decryptionConflict')}
        />
      )}
      {(protocol === Protocols.VLESS || protocol === Protocols.TROJAN) &&
        network === 'tcp' &&
        !hasVlessDecryption &&
        !isFallbackHost && (
          <Alert
            className="mt-12"
            type="info"
            showIcon
            title={t('pages.inbounds.fallbacks.needsTls')}
          />
        )}
    </>
  );

  /*
   * Switching `network` swaps which per-network key appears on the wire. Clear
   * the old network's blob and seed the new one with schema defaults, plus the
   * FinalMask mkcp-legacy UDP mask when moving to mKCP (removed otherwise).
   */
  const onNetworkChange = (next: string) => {
    const ALL = [
      'tcpSettings',
      'kcpSettings',
      'wsSettings',
      'grpcSettings',
      'httpupgradeSettings',
      'xhttpSettings',
      'xdriveSettings',
    ];
    const current = (getV('streamSettings') as Record<string, unknown>) ?? {};
    const cleaned: Record<string, unknown> = { ...current, network: next };
    for (const k of ALL) {
      if (k !== `${next}Settings`) delete cleaned[k];
    }
    const capability = {
      protocol,
      settings: { network: typeof wSsNetwork === 'string' ? wSsNetwork : undefined },
      streamSettings: { network: next },
    };
    /* On XDRIVE the core would read the inbound's TLS as the storage API's client TLS. */
    const keepsSecurity =
      (cleaned.security === 'tls' && canEnableTls(capability)) ||
      (cleaned.security === 'reality' && canEnableReality(capability));
    if (!keepsSecurity) {
      cleaned.security = 'none';
      delete cleaned.tlsSettings;
      delete cleaned.realitySettings;
    }
    if (next !== 'xdrive') {
      delete cleaned.address;
      delete cleaned.port;
    }
    cleaned[`${next}Settings`] = newStreamSlice(next);
    if (next === 'kcp') {
      const fm = (cleaned.finalmask as Record<string, unknown> | undefined) ?? {};
      const udp = Array.isArray(fm.udp) ? (fm.udp as unknown[]) : [];
      const hasMkcp = udp.some((m) => {
        const entry = m as { type?: string };
        return entry?.type === 'mkcp-legacy';
      });
      if (!hasMkcp) {
        cleaned.finalmask = {
          ...fm,
          udp: [...udp, { type: 'mkcp-legacy', settings: { header: '', value: '' } }],
        };
      }
    } else {
      const fm = cleaned.finalmask as Record<string, unknown> | undefined;
      if (fm && Array.isArray(fm.udp)) {
        const udp = (fm.udp as unknown[]).filter(
          (m) => (m as { type?: string })?.type !== 'mkcp-legacy',
        );
        cleaned.finalmask = { ...fm, udp };
      }
    }
    /* WebSocket needs HTTP/1.1 for its handshake; the TLS default
     * ALPN ['h2','http/1.1'] makes the server negotiate h2 (see #6782). */
    if (next === 'ws' && cleaned.security === 'tls') {
      const tls = (cleaned.tlsSettings as Record<string, unknown> | undefined) ?? {};
      cleaned.tlsSettings = { ...tls, alpn: ['http/1.1'] };
    }
    setV('streamSettings', cleaned);
  };

  const streamTab = (
    <>
      {hasSelectableTransport && (
        <Form.Item htmlFor={`${uid}-network`} label={t('transmission')}>
          <NativeSelect
            id={`${uid}-network`}
            style={{ width: '75%' }}
            value={network}
            onChange={onNetworkChange}
            options={[
              { value: 'tcp', label: 'RAW' },
              { value: 'kcp', label: 'mKCP' },
              { value: 'ws', label: 'WebSocket' },
              { value: 'grpc', label: 'gRPC' },
              { value: 'httpupgrade', label: 'HTTPUpgrade' },
              { value: 'xhttp', label: 'XHTTP' },
              ...(protocol === Protocols.VLESS ? [{ value: 'xdrive', label: 'XDRIVE' }] : []),
            ]}
          />
        </Form.Item>
      )}

      {/* Inbound Hysteria stream sub-form. The transport for hysteria
          isn't user-selectable (always 'hysteria'), so the network
          dropdown is hidden above. */}
      {protocol === Protocols.HYSTERIA && <HysteriaFields />}

      {protocol === Protocols.MASQUE && <MasqueStreamFields />}

      {hasSelectableTransport && (
        <>
          {network === 'tcp' && <RawForm />}

          {network === 'ws' && <WsForm />}

          {network === 'grpc' && <GrpcForm />}

          {network === 'xhttp' && <XhttpForm />}

          {network === 'httpupgrade' && <HttpUpgradeForm />}

          {network === 'kcp' && <KcpForm />}

          {network === 'xdrive' && <XDriveForm />}
        </>
      )}

      {/* The legacy externalProxy section is replaced by the Hosts page; the
          field is still parsed/rendered for backward compatibility but is no
          longer editable here. */}

      <SockoptForm toggleSockopt={toggleSockopt} network={network} />

      {/* Transport masks don't apply to tunnel (a transparent forwarder), so
          its stream tab is just sockopt + TProxy. No proxy client applies one either. */}
      {protocol !== Protocols.TUNNEL && !proxyInbound && (
        <FormField name={['streamSettings', 'finalmask']} noStyle>
          <FinalMaskField
            key={`${protocol}:${network}`}
            network={network}
            protocol={protocol}
            side="server"
            onKcpMtu={(mtu) => setV('streamSettings.kcpSettings.mtu', mtu)}
          />
        </FormField>
      )}
    </>
  );

  const tlsOk = proxyInbound || canEnableTls({ protocol, streamSettings: { network, security } });
  const realityOk =
    !proxyInbound &&
    canEnableReality({
      protocol,
      settings: { network: typeof wSsNetwork === 'string' ? wSsNetwork : undefined },
      streamSettings: { network, security },
    });
  const tlsOnly = protocol === Protocols.HYSTERIA || protocol === Protocols.MASQUE;

  const securityTab = (
    <>
      <Form.Item
        label={<span id={`${uid}-security-label`}>{t('pages.inbounds.securityTab')}</span>}
      >
        <Radio.Group
          aria-labelledby={`${uid}-security-label`}
          value={security}
          buttonStyle="solid"
          disabled={!tlsOk}
          onChange={(e) => onSecurityChange(e.target.value)}
        >
          {!tlsOnly && <Radio.Button value="none">{t('none')}</Radio.Button>}
          <Radio.Button value="tls">TLS</Radio.Button>
          {realityOk && <Radio.Button value="reality">Reality</Radio.Button>}
        </Radio.Group>
      </Form.Item>
      {protocol === Protocols.SHADOWSOCKS && security === 'reality' && wSsNetwork !== 'tcp' && (
        <Alert type="error" showIcon title={t('pages.inbounds.form.shadowsocksRealityTcpOnly')} />
      )}
      {protocol === Protocols.SHADOWSOCKS && security === 'reality' && wSsNetwork === 'tcp' && (
        <Alert type="info" showIcon title={t('pages.inbounds.form.shadowsocksRealityJsonOnly')} />
      )}

      {security === 'tls' && (
        <TlsForm
          saving={saving}
          setCertFromPanel={setCertFromPanel}
          clearCertFiles={clearCertFiles}
          pinFromCert={pinFromCert}
          pinFromRemote={pinFromRemote}
          getNewEchCert={getNewEchCert}
          clearEchCert={clearEchCert}
        />
      )}

      {security === 'reality' && (
        <RealityForm
          saving={saving}
          scanning={scanning}
          scanResult={scanResult}
          scanRealityTarget={scanRealityTarget}
          scanRealityCandidates={scanRealityCandidates}
          applyRealityScanResult={applyRealityScanResult}
          randomizeShortIds={randomizeShortIds}
          randomizeSpiderX={randomizeSpiderX}
          genRealityKeypair={genRealityKeypair}
          clearRealityKeypair={clearRealityKeypair}
          genMldsa65={genMldsa65}
          clearMldsa65={clearMldsa65}
          inboundId={mode === 'edit' && dbInbound ? dbInbound.id : null}
          onNode={typeof dbInbound?.nodeId === 'number'}
          messageApi={messageApi}
          onWatchDraftChange={(entry) => {
            realityWatchDraft.current = entry;
          }}
          onWatchSwitched={(target, serverNames) => {
            // A switch takes long enough to open another inbound before its reply arrives. The same
            // one opened again still needs the reply: its form holds the old target.
            if (dbInbound?.id !== editedInboundId.current) return;
            methods.setValue('streamSettings.realitySettings.target', target);
            methods.setValue('streamSettings.realitySettings.serverNames', serverNames);
            setScanResult(null);
          }}
        />
      )}
    </>
  );

  const advancedTab = (
    <div className="advanced-shell">
      <div className="advanced-panel">
        <div className="advanced-panel__header">
          <div>
            <div className="advanced-panel__title">{t('pages.inbounds.advanced.title')}</div>
            <div className="advanced-panel__subtitle">{t('pages.inbounds.advanced.subtitle')}</div>
          </div>
        </div>
        <Tabs
          className="advanced-inner-tabs"
          items={[
            {
              key: 'all',
              label: t('pages.inbounds.advanced.all'),
              children: (
                <>
                  <div className="advanced-editor-meta">{t('pages.inbounds.advanced.allHelp')}</div>
                  <AdvancedAllEditor
                    streamEnabled={streamEnabled}
                    sniffingEnabled={sniffingSupported}
                  />
                </>
              ),
            },
            {
              key: 'settings',
              label: t('pages.inbounds.advanced.settings'),
              children: (
                <>
                  <div className="advanced-editor-meta">
                    {t('pages.inbounds.advanced.settingsHelp')}{' '}
                    <code>{'{ settings: { ... } }'}</code>.
                  </div>
                  <AdvancedSliceEditor
                    path="settings"
                    wrapKey="settings"
                    minHeight="320px"
                    maxHeight="540px"
                  />
                </>
              ),
            },
            ...(streamEnabled
              ? [
                  {
                    key: 'stream',
                    label: t('pages.inbounds.advanced.stream'),
                    children: (
                      <>
                        <div className="advanced-editor-meta">
                          {t('pages.inbounds.advanced.streamHelp')}{' '}
                          <code>{'{ streamSettings: { ... } }'}</code>.
                        </div>
                        <AdvancedSliceEditor
                          path="streamSettings"
                          wrapKey="streamSettings"
                          minHeight="320px"
                          maxHeight="540px"
                        />
                      </>
                    ),
                  },
                ]
              : []),
            ...(sniffingSupported
              ? [
                  {
                    key: 'sniffing',
                    label: t('pages.inbounds.advanced.sniffing'),
                    children: (
                      <>
                        <div className="advanced-editor-meta">
                          {t('pages.inbounds.advanced.sniffingHelp')}{' '}
                          <code>{'{ sniffing: { ... } }'}</code>.
                        </div>
                        <AdvancedSliceEditor
                          path="sniffing"
                          wrapKey="sniffing"
                          minHeight="240px"
                          maxHeight="420px"
                        />
                      </>
                    ),
                  },
                ]
              : []),
          ]}
        />
      </div>
    </div>
  );

  const sniffingTab = <SniffingTab />;

  return (
    <ConfigProvider virtual={false} getPopupContainer={inboundPopupContainer}>
      {messageContextHolder}
      {modalContextHolder}
      <Modal
        open={open}
        title={title}
        okText={okText}
        cancelText={t('close')}
        confirmLoading={saving}
        mask={{ closable: false }}
        width={780}
        onOk={submit}
        onCancel={onClose}
        destroyOnHidden
        modalRender={(content) => (
          <div role="presentation" onKeyDown={loopInboundFocus}>
            {content}
          </div>
        )}
      >
        <FormProvider {...methods}>
          <Form
            colon={false}
            labelCol={{ sm: { span: 8 } }}
            wrapperCol={{ sm: { span: 14 } }}
            labelWrap
          >
            <Tabs
              className="inbound-form-tabs"
              activeKey={activeTab}
              onChange={setActiveTab}
              items={[
                {
                  key: 'basic',
                  label: t('pages.xray.basicTemplate'),
                  children: basicTab,
                  forceRender: true,
                },
                ...((
                  [
                    Protocols.VLESS,
                    Protocols.SHADOWSOCKS,
                    Protocols.HTTP,
                    Protocols.MIXED,
                    Protocols.TUNNEL,
                    Protocols.TUN,
                    Protocols.WIREGUARD,
                    Protocols.MTPROTO,
                    Protocols.AMNEZIAWG,
                    Protocols.TUIC,
                    Protocols.TSUBASA,
                    Protocols.MASQUE,
                  ] as string[]
                ).includes(protocol) ||
                isFallbackHost ||
                fallbacks.length > 0
                  ? [
                      {
                        key: 'protocol',
                        label: t('pages.inbounds.protocol'),
                        children: protocolTab,
                        forceRender: true,
                      },
                    ]
                  : []),
                ...(streamEnabled
                  ? [
                      {
                        key: 'stream',
                        label: t('pages.inbounds.streamTab'),
                        children: streamTab,
                        forceRender: true,
                      },
                      ...(protocol !== Protocols.WIREGUARD && protocol !== Protocols.TUNNEL
                        ? [
                            {
                              key: 'security',
                              label: t('pages.inbounds.securityTab'),
                              children: securityTab,
                              forceRender: true,
                            },
                          ]
                        : []),
                    ]
                  : []),
                ...(sniffingSupported
                  ? [
                      {
                        key: 'sniffing',
                        label: t('pages.inbounds.sniffingTab'),
                        children: sniffingTab,
                        forceRender: true,
                      },
                    ]
                  : []),
                ...(protocol !== Protocols.TSUBASA
                  ? [
                      {
                        key: 'advanced',
                        label: t('pages.xray.advancedTemplate'),
                        children: advancedTab,
                        forceRender: true,
                      },
                    ]
                  : []),
              ]}
            />
          </Form>
        </FormProvider>
      </Modal>
    </ConfigProvider>
  );
}
