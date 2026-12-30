import { NativeSelect } from '@/components/form/NativeSelect';
import { useEffect, useId, useRef, useState } from 'react';
import {
  AutoComplete,
  Button,
  Divider,
  Form,
  Input,
  InputNumber,
  Select,
  Space,
  Switch,
  Typography,
} from 'antd';
import { DeleteOutlined, PlusOutlined, ReloadOutlined } from '@ant-design/icons';
import { useTranslation } from 'react-i18next';
import type { FormInstance } from 'antd/es/form';
import type { NamePath } from 'antd/es/form/interface';

import { selectTagRender } from '@/components/form/SelectTag';
import { RandomUtil } from '@/utils';
import { activateOnKey } from '@/utils/a11y';
import { OutboundProtocols } from '@/schemas/primitives';
import { isCertPinList } from '@/schemas/protocols/security/tls';
import { TCP_MASK_PRESETS } from '@/lib/xray/finalmask-presets';
import { upgradeLegacyUdpHop } from '@/lib/xray/udphop-mask';
import { upgradeLegacyXdnsMasks, XDNS_LEGACY_EDNS0 } from '@/lib/xray/xdns-mask';

export interface FinalMaskFormProps {
  name: NamePath;
  network: string;
  protocol: string;
  form: FormInstance;
  // When true, all sections (TCP / UDP / QUIC) are shown regardless of
  // network/protocol. Used by the global sub-JSON finalmask editor where
  // the masks apply to every stream rather than one specific transport.
  showAll?: boolean;
  // udphop and turn run only on the dialing side (the core refuses them on a listener), so a server
  // keeps its hop range in quicParams.udpHop; filter is the listener-only counterpart.
  side?: 'server' | 'client';
  // The mask wants a packet size that lives beside the finalmask, in kcpSettings.
  onKcpMtu?: (mtu: number) => void;
}

const TCP_NETWORKS = ['raw', 'tcp', 'httpupgrade', 'ws', 'grpc', 'xhttp', 'xdrive', 'masque'];
const XDNS_KCP_MTU = 900;

const UDP_MASK_LABELS = {
  salamander: 'Salamander',
  'mkcp-legacy': 'mKCP Legacy',
  xdns: 'xDNS',
  xicmp: 'xICMP',
  realm: 'Realm',
  'header-custom': 'Header Custom',
  noise: 'Noise',
  sudoku: 'Sudoku',
  udphop: 'UDP Hop',
  turn: 'TURN relay',
  filter: 'Filter (source IPs)',
} as const;
type UdpMask = keyof typeof UDP_MASK_LABELS;

interface UdpMaskChoice {
  types: UdpMask[];
  initial: UdpMask;
}

// What each carrier was seen to work with on core 26.12.22: QUIC packets overflow xDNS answers, a
// Shadowsocks listener takes noise for a client, and a storage API undoes no mask at all.
function udpMaskChoice(
  protocol: string,
  network: string,
  side: 'server' | 'client',
): UdpMaskChoice {
  const oneSided: UdpMask[] = side === 'client' ? ['udphop', 'turn'] : ['filter'];
  const all: UdpMask[] = [
    'salamander',
    'mkcp-legacy',
    'xdns',
    'xicmp',
    'realm',
    'header-custom',
    'noise',
    'sudoku',
    ...oneSided,
  ];
  const without = (...excluded: UdpMask[]) => all.filter((type) => !excluded.includes(type));
  switch (protocol) {
    case 'freedom':
      return { types: all, initial: 'turn' };
    case 'wireguard':
      return { types: all, initial: 'salamander' };
    case 'hysteria':
    case 'masque':
      return { types: without('xdns', 'xicmp'), initial: 'salamander' };
  }
  if (network === 'xdrive') return { types: ['noise'], initial: 'noise' };
  if (protocol === 'shadowsocks' && network !== 'kcp' && network !== 'xhttp') {
    return { types: without('xdns', 'xicmp', 'realm', 'noise'), initial: 'salamander' };
  }
  return { types: all, initial: 'mkcp-legacy' };
}

const DEFAULT_GECKO_PACKET_SIZE = { min: 512, max: 1200 };
// Xray-core caps the Gecko output packet size at its internal buffer (2048)
// and needs 1 <= min <= max; mirror those bounds so the panel rejects what
// core would reject at runtime (salamander/conn.go).
const GECKO_MIN_PACKET_SIZE = 1;
const GECKO_MAX_PACKET_SIZE = 2048;

export function parseGeckoPacketSize(value: unknown): { min: number; max: number } | null {
  const str = typeof value === 'string' ? value.trim() : String(value ?? '').trim();
  const match = /^(\d+)-(\d+)$/.exec(str);
  if (!match) return null;
  const min = Number(match[1]);
  const max = Number(match[2]);
  if (
    !Number.isSafeInteger(min) ||
    !Number.isSafeInteger(max) ||
    min < GECKO_MIN_PACKET_SIZE ||
    max < min ||
    max > GECKO_MAX_PACKET_SIZE
  ) {
    return null;
  }
  return { min, max };
}

function formatGeckoPacketSize(min: number, max: number): string {
  return `${min}-${max}`;
}

function splitGeckoPacketSize(value: unknown): { min: number | null; max: number | null } {
  const str = typeof value === 'string' ? value.trim() : String(value ?? '').trim();
  const [minRaw = '', maxRaw = ''] = str.split('-', 2);
  const min = /^\d+$/.test(minRaw) ? Number(minRaw) : null;
  const max = /^\d+$/.test(maxRaw) ? Number(maxRaw) : null;
  return { min, max };
}

function validateGeckoPacketSize(_rule: unknown, value: unknown): Promise<void> {
  if (parseGeckoPacketSize(value)) return Promise.resolve();
  return Promise.reject(
    new Error(
      `Use a range like 512-1200 (${GECKO_MIN_PACKET_SIZE}-${GECKO_MAX_PACKET_SIZE}, max ≥ min)`,
    ),
  );
}

// xray-core's salamander smPSKMinLen counts bytes; a shorter password loads, then the listener
// (stopping Xray) or the dial fails, so the backend refuses it at save too.
const SALAMANDER_MIN_PSK_BYTES = 4;

function validateSalamanderPassword(_rule: unknown, value: unknown): Promise<void> {
  const bytes = new TextEncoder().encode(typeof value === 'string' ? value : '').length;
  if (bytes >= SALAMANDER_MIN_PSK_BYTES) return Promise.resolve();
  return Promise.reject(
    new Error(
      `Use at least ${SALAMANDER_MIN_PSK_BYTES} bytes; xray-core refuses a shorter password`,
    ),
  );
}

function asPath(name: NamePath): (string | number)[] {
  return Array.isArray(name) ? [...name] : [name];
}

function defaultTcpMaskSettings(type: string): Record<string, unknown> {
  switch (type) {
    case 'fragment':
      // `lengths`/`delays` are per-segment range arrays (xray-core #6334);
      // a single length entry reproduces the legacy single-range behavior.
      return { packets: '1-3', lengths: ['100-200'], delays: [], maxSplit: '' };
    case 'sudoku':
      return defaultSudokuSettings();
    case 'header-custom':
      return { clients: [], servers: [] };
    case 'xmc':
      return {
        hostname: '',
        profiles: [defaultXmcProfile()],
        password: RandomUtil.randomLowerAndNum(16),
      };
    case 'proxy-protocol':
      return { version: 2 };
    default:
      return {};
  }
}

function defaultSudokuSettings(): Record<string, unknown> {
  return {
    password: '',
    ascii: '',
    customTable: '',
    customTables: [],
    paddingMin: 0,
    paddingMax: 0,
  };
}

function defaultXmcProfile(): Record<string, unknown> {
  return { username: '', uuid: '', texturesValue: '', texturesSignature: '' };
}

function defaultXmcPaddingTurn(): Record<string, unknown> {
  return { direction: 'c2s', length: '44' };
}

// xray-core #6487 replaced the xmc mask's `usernames` string list with
// `profiles` objects carrying a Mojang-signed session profile, and dropped the
// "default to Dream" fallback so at least one complete profile is now
// mandatory. The signature can only come from Mojang's session server, so a
// legacy username cannot be upgraded automatically — carry it into a profile
// stub instead, which keeps the operator's player names visible and leaves the
// per-field validators pointing at exactly what still has to be filled in.
export function migrateXmcSettings(settings: Record<string, unknown>): {
  next: Record<string, unknown>;
  changed: boolean;
} {
  const out: Record<string, unknown> = { ...settings };
  let changed = false;
  if (!Array.isArray(out.profiles) && Array.isArray(out.usernames)) {
    out.profiles = out.usernames
      .filter((name): name is string => typeof name === 'string' && name.trim() !== '')
      .map((name) => ({ ...defaultXmcProfile(), username: name }));
    changed = true;
  }
  if ('usernames' in out) {
    delete out.usernames;
    changed = true;
  }
  if (!Array.isArray(out.profiles) && out.yggdrasil == null) {
    out.profiles = [];
    changed = true;
  }
  // xray-core 26.12.22 reads an explicit empty list as "no padding" and an absent one as its
  // preset; the form drops an empty list, so keep the meaning in the switch.
  if (Array.isArray(out.paddings) && out.paddings.length === 0) {
    delete out.paddings;
    out.noPadding = true;
    changed = true;
  }
  return { next: out, changed };
}

// xray-core #6334 replaced a fragment mask's single `length`/`delay` ranges
// with `lengths`/`delays` arrays (the singular keys remain in core only as a
// fallback). Lift any legacy singular value into a one-element array so the
// list UI shows it, and drop the singular key so we never emit both.
function migrateFragmentSettings(settings: Record<string, unknown>): {
  next: Record<string, unknown>;
  changed: boolean;
} {
  const out: Record<string, unknown> = { ...settings };
  let changed = false;
  if (!Array.isArray(out.lengths) && typeof out.length === 'string' && out.length.trim() !== '') {
    out.lengths = [out.length];
    changed = true;
  }
  if ('length' in out) {
    delete out.length;
    changed = true;
  }
  if (!Array.isArray(out.delays) && typeof out.delay === 'string' && out.delay.trim() !== '') {
    out.delays = [out.delay];
    changed = true;
  }
  if ('delay' in out) {
    delete out.delay;
    changed = true;
  }
  return { next: out, changed };
}

function defaultUdpMaskSettings(type: string): Record<string, unknown> {
  switch (type) {
    case 'salamander':
      return { password: '' };
    case 'mkcp-legacy':
      return { header: '', value: '' };
    case 'xdns':
      return { domains: [] };
    case 'xicmp':
      return { dgram: false, ips: [] };
    case 'realm':
      return { url: '', stunServers: [] };
    case 'header-custom':
      return { client: [], server: [] };
    case 'noise':
      return { reset: 0, noise: [] };
    case 'sudoku':
      return defaultSudokuSettings();
    case 'udphop':
      return { mode: 'intervalRemote', interval: '5-10', remotePorts: '' };
    case 'turn':
      return { servers: [defaultTurnServer()] };
    default:
      return {};
  }
}

function defaultTurnServer(): Record<string, unknown> {
  return { server: '', username: '', password: '' };
}

function defaultClientServerItem(): Record<string, unknown> {
  return { delay: 0, rand: 0, randRange: '0-255', type: 'array', packet: [] };
}

function defaultUdpClientServerItem(): Record<string, unknown> {
  return { rand: 0, randRange: '0-255', type: 'array', packet: [] };
}

function defaultNoiseItem(): Record<string, unknown> {
  return {
    rand: '1-8192',
    randRange: '0-255',
    type: 'array',
    packet: [],
    delay: '10-20',
  };
}

function defaultQuicParams(): Record<string, unknown> {
  return {
    congestion: 'bbr',
    debug: false,
    maxIdleTimeout: 30,
    keepAlivePeriod: 10,
    disablePathMTUDiscovery: false,
    maxIncomingStreams: 1024,
    initStreamReceiveWindow: 8388608,
    maxStreamReceiveWindow: 8388608,
    initConnectionReceiveWindow: 20971520,
    maxConnectionReceiveWindow: 20971520,
  };
}

function defaultUdpHop(): Record<string, unknown> {
  return { ports: '20000-50000', interval: '5-10' };
}

export default function FinalMaskForm({
  name,
  network,
  protocol,
  form,
  showAll = false,
  side = 'client',
  onKcpMtu,
}: FinalMaskFormProps) {
  const uid = useId();
  const base = asPath(name);

  // Migrate legacy mask shapes once on mount so configs saved before #6334 (fragment
  // ranges), #6487 (xmc profiles) and #7090 (xdns names/addrs) render in the list UI.
  const migratedRef = useRef(false);
  useEffect(() => {
    if (migratedRef.current) return;
    migratedRef.current = true;
    const tcp = form.getFieldValue([...base, 'tcp']);
    if (Array.isArray(tcp)) {
      let anyChanged = false;
      const next = tcp.map((mask) => {
        if (!mask || typeof mask !== 'object') return mask;
        const m = mask as Record<string, unknown>;
        if (m.type !== 'fragment' && m.type !== 'xmc') return mask;
        if (!m.settings || typeof m.settings !== 'object') return mask;
        const settings = m.settings as Record<string, unknown>;
        const { next: migrated, changed } =
          m.type === 'fragment' ? migrateFragmentSettings(settings) : migrateXmcSettings(settings);
        if (!changed) return mask;
        anyChanged = true;
        return { ...m, settings: migrated };
      });
      if (anyChanged) form.setFieldValue([...base, 'tcp'], next);
    }
    const udp = form.getFieldValue([...base, 'udp']);
    if (Array.isArray(udp)) {
      const { next, changed } = upgradeLegacyXdnsMasks(udp);
      if (changed) form.setFieldValue([...base, 'udp'], next);
    }
    if (side === 'client') {
      const finalmask = form.getFieldValue(base) as Record<string, unknown> | undefined;
      if (finalmask && typeof finalmask === 'object') {
        const { next, changed } = upgradeLegacyUdpHop(finalmask);
        if (changed) form.setFieldValue(base, next);
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const isHysteria = protocol === OutboundProtocols.Hysteria || protocol === 'hysteria';
  // Wireguard carries no user-selectable transport (always a UDP listener/
  // dialer), so only the UDP mask section applies — TCP masks would never
  // wrap anything even though the leftover network value may be 'tcp'.
  const isWireguard = protocol === 'wireguard';
  // Freedom has no transport either: a network left from a protocol switch says nothing, and the
  // core runs both its TCP and its UDP sockets through the masks.
  const isFreedom = protocol === 'freedom';
  const showTcp = showAll || isFreedom || (!isWireguard && TCP_NETWORKS.includes(network));
  // These carry the stream over QUIC, always or once h3 is negotiated.
  const isQuic = isHysteria || (!isFreedom && ['xhttp', 'masque', 'xdrive'].includes(network));
  const showUdp =
    showAll ||
    isQuic ||
    isWireguard ||
    isFreedom ||
    network === 'kcp' ||
    // Its native UDP runs beside the stream transport, through the same masks.
    protocol === 'shadowsocks';
  const showQuic = showAll || isQuic;
  const quicParams = Form.useWatch([...base, 'quicParams'], { form, preserve: true });
  const hasQuicParams = quicParams != null;

  if (!showTcp && !showUdp && !showQuic) return null;

  return (
    <>
      {showTcp && <TcpMasksList base={base} form={form} side={side} />}
      {showUdp && (
        <UdpMasksList
          base={base}
          form={form}
          choice={udpMaskChoice(protocol, network, side)}
          warnLinkLoss={isHysteria && side === 'server'}
          onKcpMtu={network === 'kcp' ? onKcpMtu : undefined}
        />
      )}
      {showQuic && (
        <>
          <Form.Item label="QUIC Params" htmlFor={`${uid}-quic-params`}>
            <Switch
              id={`${uid}-quic-params`}
              checked={hasQuicParams}
              onChange={(v) => {
                form.setFieldValue([...base, 'quicParams'], v ? defaultQuicParams() : undefined);
              }}
            />
          </Form.Item>
          {hasQuicParams && (
            <QuicParamsForm
              base={[...base, 'quicParams']}
              form={form}
              showUdpHop={side === 'server' && network !== 'xdrive'}
              negotiatesRate={isHysteria || showAll}
              allowForceBrutal={network !== 'xdrive'}
            />
          )}
        </>
      )}
    </>
  );
}

function TcpMasksList({
  base,
  form,
  side,
}: {
  base: (string | number)[];
  form: FormInstance;
  side: 'server' | 'client';
}) {
  const { t } = useTranslation();
  const uid = useId();
  return (
    <Form.List name={[...base, 'tcp']}>
      {(fields, { add, remove }) => (
        <>
          <Form.Item label="TCP Masks">
            <Space>
              <Button
                type="primary"
                size="small"
                icon={<PlusOutlined aria-hidden />}
                aria-label={t('add')}
                onClick={() =>
                  add({ type: 'fragment', settings: defaultTcpMaskSettings('fragment') })
                }
              />
              {side === 'client' && (
                <NativeSelect
                  id={`${uid}-tcp-presets`}
                  size="small"
                  style={{ minWidth: 160 }}
                  aria-label={t('pages.inbounds.form.presets')}
                  placeholder={t('pages.inbounds.form.presets')}
                  value={null}
                  options={Object.keys(TCP_MASK_PRESETS).map((name) => ({
                    value: name,
                    label: name,
                  }))}
                  onChange={(name: string) =>
                    form.setFieldValue([...base, 'tcp'], structuredClone(TCP_MASK_PRESETS[name]))
                  }
                />
              )}
            </Space>
          </Form.Item>
          {fields.map((field, mIdx) => (
            <TcpMaskItem
              key={field.key}
              fieldName={field.name}
              displayIndex={mIdx + 1}
              form={form}
              listPath={[...base, 'tcp']}
              side={side}
              onRemove={() => remove(field.name)}
            />
          ))}
        </>
      )}
    </Form.List>
  );
}

function TcpMaskItem({
  fieldName,
  displayIndex,
  form,
  listPath,
  side,
  onRemove,
}: {
  fieldName: number;
  displayIndex: number;
  form: FormInstance;
  listPath: (string | number)[];
  side: 'server' | 'client';
  onRemove: () => void;
}) {
  // Absolute path for setFieldValue side effects (resetting settings on
  // type change). All Form.Item `name=` use RELATIVE paths within the
  // outer Form.List context.
  const absolutePath = [...listPath, fieldName];
  const { t } = useTranslation();

  return (
    <div>
      <Divider style={{ margin: 0 }}>
        TCP Mask {displayIndex}
        <DeleteOutlined
          className="danger-icon"
          role="button"
          tabIndex={0}
          aria-label={t('remove')}
          onClick={onRemove}
          onKeyDown={activateOnKey(onRemove)}
        />
      </Divider>

      <Form.Item label="Type" name={[fieldName, 'type']}>
        <NativeSelect
          onChange={(v) =>
            form.setFieldValue([...absolutePath, 'settings'], defaultTcpMaskSettings(v))
          }
          options={[
            { value: 'fragment', label: 'Fragment' },
            { value: 'header-custom', label: 'Header Custom' },
            { value: 'sudoku', label: 'Sudoku' },
            { value: 'xmc', label: 'XMC (Minecraft)' },
            { value: 'proxy-protocol', label: 'PROXY Protocol' },
            ...(side === 'server' ? [FILTER_MASK_OPTION] : []),
          ]}
        />
      </Form.Item>

      <Form.Item
        noStyle
        shouldUpdate={(prev, curr) => {
          const a = getDeep(prev, [...absolutePath, 'type']);
          const b = getDeep(curr, [...absolutePath, 'type']);
          return a !== b;
        }}
      >
        {({ getFieldValue }) => {
          const type = getFieldValue([...absolutePath, 'type']) as string | undefined;
          if (type === 'fragment') {
            return (
              <>
                <Form.Item
                  label="Packets"
                  name={[fieldName, 'settings', 'packets']}
                  rules={[{ validator: validateFragmentPackets }]}
                >
                  <AutoComplete
                    options={[
                      { value: 'tlshello', label: 'tlshello' },
                      { value: '1-3', label: '1-3' },
                      { value: '1-5', label: '1-5' },
                    ]}
                    placeholder="tlshello or n-m, e.g. 1-3"
                  />
                </Form.Item>
                <FragmentRangeList
                  listName={[fieldName, 'settings', 'lengths']}
                  label="Lengths"
                  placeholder="e.g. 100-200"
                  minItems={1}
                  validator={validateFragmentLength}
                />
                <FragmentRangeList
                  listName={[fieldName, 'settings', 'delays']}
                  label="Delays"
                  placeholder="e.g. 10-20 or 0"
                  validator={validateFragmentDelayEntry}
                />
                <Form.Item label="Max Split" name={[fieldName, 'settings', 'maxSplit']}>
                  <Input />
                </Form.Item>
              </>
            );
          }
          if (type === 'sudoku') return <SudokuSettings fieldName={fieldName} />;
          if (type === 'filter') return <FilterMaskSettings fieldName={fieldName} />;
          if (type === 'proxy-protocol') return <ProxyProtocolSettings fieldName={fieldName} />;
          if (type === 'header-custom') {
            return (
              <HeaderCustomGroups
                tcpFieldName={fieldName}
                form={form}
                absoluteSettingsPath={[...absolutePath, 'settings']}
              />
            );
          }
          if (type === 'xmc') {
            return (
              <XmcSettings
                tcpFieldName={fieldName}
                form={form}
                absoluteSettingsPath={[...absolutePath, 'settings']}
                side={side}
              />
            );
          }
          return null;
        }}
      </Form.Item>
    </div>
  );
}

const XMC_CHANNEL_PATTERN = /^[a-z0-9_.-]+:[a-z0-9/._-]+$/;
const XMC_YGGDRASIL_HINT =
  'Players log in through a third-party Yggdrasil API; the profiles and the password are not used';
const XMC_ACCOUNT_HINT =
  'Only a client logs in with it; on an inbound it is sent to the clients in their links';
const XMC_ALLOW_HINT =
  'Only these players may connect; empty allows everyone the API verifies. Links leave it out';
const XMC_PADDING_HINT = 'Both ends should use the same schedule; it replaces the built-in one';
const XMC_CHANNEL_HINT = 'Both ends must use the same pair of channels';
const XMC_VERSION_HINT =
  'Minecraft protocol number, e.g. 775 for 26.1. A server refuses every other version; empty means the newest on a server and automatic on a client';

// "minecraft" is the game's own namespace, which xray-core refuses for both channels.
function validateXmcChannel(_rule: unknown, value: unknown): Promise<void> {
  const id = typeof value === 'string' ? value : '';
  if (id === '' || (XMC_CHANNEL_PATTERN.test(id) && !id.startsWith('minecraft:'))) {
    return Promise.resolve();
  }
  return Promise.reject(new Error('Use namespace:path in lowercase, not minecraft:'));
}

// xray-core reads both ends of a padding turn as an inclusive "min-max" string or one number.
function validateXmcRange(_rule: unknown, value: unknown): Promise<void> {
  const text = typeof value === 'string' ? value.trim() : '';
  const [min, max = min] = text.split('-').map(Number);
  if (text === '' || (/^\d+(-\d+)?$/.test(text) && min <= max)) return Promise.resolve();
  return Promise.reject(new Error('Use a number or a range like 50-150'));
}

// Every key needs a registered field because the finalmask watch drops keys without one; hiding
// the profiles and the password in Yggdrasil mode therefore also takes them off the wire.
function XmcSettings({
  tcpFieldName,
  form,
  absoluteSettingsPath,
  side,
}: {
  tcpFieldName: number;
  form: FormInstance;
  absoluteSettingsPath: (string | number)[];
  side: 'server' | 'client';
}) {
  const { t } = useTranslation();
  const uid = useId();
  const yggdrasilPath = [...absoluteSettingsPath, 'yggdrasil'];
  const hasYggdrasil = Form.useWatch(yggdrasilPath, { form, preserve: true }) != null;
  const name = (...keys: (string | number)[]) => [tcpFieldName, 'settings', ...keys];

  return (
    <>
      <Form.Item label="Hostname" name={name('hostname')}>
        <Input placeholder="Server address mimicked in the handshake" />
      </Form.Item>
      <Form.Item label="Yggdrasil Login" htmlFor={`${uid}-yggdrasil`} tooltip={XMC_YGGDRASIL_HINT}>
        <Switch
          id={`${uid}-yggdrasil`}
          aria-describedby={`${uid}-yggdrasil-hint`}
          checked={hasYggdrasil}
          onChange={(on) => form.setFieldValue(yggdrasilPath, on ? { api: '' } : undefined)}
        />
        <span id={`${uid}-yggdrasil-hint`} hidden>
          {XMC_YGGDRASIL_HINT}
        </span>
      </Form.Item>
      {hasYggdrasil ? (
        <>
          <Form.Item
            label="Yggdrasil API"
            name={name('yggdrasil', 'api')}
            rules={[{ required: true, message: 'API URL is required' }]}
          >
            <Input placeholder="https://skin.example.com/api/yggdrasil" />
          </Form.Item>
          <Form.Item
            label="Account Username"
            name={name('yggdrasil', 'username')}
            tooltip={XMC_ACCOUNT_HINT}
          >
            <Input aria-describedby={`${uid}-account-hint`} />
          </Form.Item>
          <span id={`${uid}-account-hint`} hidden>
            {XMC_ACCOUNT_HINT}
          </span>
          <Form.Item label="Account Password" name={name('yggdrasil', 'password')}>
            <Input />
          </Form.Item>
          <Form.Item label="Player" name={name('yggdrasil', 'player')}>
            <Input placeholder="Needed when the account owns several players" />
          </Form.Item>
          {side === 'server' && <XmcAllowList listName={name('yggdrasil', 'allow')} />}
        </>
      ) : (
        <>
          <XmcProfilesList tcpFieldName={tcpFieldName} />
          <Form.Item label="Password" required>
            <Space.Compact block>
              <Form.Item
                name={name('password')}
                noStyle
                rules={[{ required: true, message: 'Password is required' }]}
              >
                <Input
                  aria-label="Password"
                  placeholder="Obfuscation password"
                  style={{ width: 'calc(100% - 32px)' }}
                />
              </Form.Item>
              <Button
                icon={<ReloadOutlined aria-hidden />}
                aria-label={t('regenerate')}
                onClick={() =>
                  form.setFieldValue(
                    [...absoluteSettingsPath, 'password'],
                    RandomUtil.randomLowerAndNum(16),
                  )
                }
              />
            </Space.Compact>
          </Form.Item>
        </>
      )}
      <XmcPaddings
        tcpFieldName={tcpFieldName}
        form={form}
        absoluteSettingsPath={absoluteSettingsPath}
      />
      <Form.Item
        label="Data Channel"
        name={name('dataChannel')}
        tooltip={XMC_CHANNEL_HINT}
        rules={[{ validator: validateXmcChannel }]}
      >
        <Input aria-describedby={`${uid}-channel-hint`} placeholder="xmc:data" />
      </Form.Item>
      <Form.Item
        label="Padding Channel"
        name={name('paddingChannel')}
        tooltip={XMC_CHANNEL_HINT}
        rules={[{ validator: validateXmcChannel }]}
      >
        <Input aria-describedby={`${uid}-channel-hint`} placeholder="xmc:pad" />
      </Form.Item>
      <span id={`${uid}-channel-hint`} hidden>
        {XMC_CHANNEL_HINT}
      </span>
      <Form.Item label="Protocol Version" name={name('protocolVersion')} tooltip={XMC_VERSION_HINT}>
        <InputNumber
          aria-describedby={`${uid}-version-hint`}
          min={0}
          precision={0}
          placeholder="auto"
        />
      </Form.Item>
      <span id={`${uid}-version-hint`} hidden>
        {XMC_VERSION_HINT}
      </span>
    </>
  );
}

function XmcAllowList({ listName }: { listName: (string | number)[] }) {
  const { t } = useTranslation();
  const uid = useId();
  return (
    <Form.List name={listName}>
      {(players, { add, remove }) => (
        <>
          <Form.Item label="Allowed Players" tooltip={XMC_ALLOW_HINT}>
            <Button
              type="primary"
              size="small"
              icon={<PlusOutlined aria-hidden />}
              aria-label={t('add')}
              aria-describedby={`${uid}-hint`}
              onClick={() => add({ uuid: '', name: '' })}
            />
            <span id={`${uid}-hint`} hidden>
              {XMC_ALLOW_HINT}
            </span>
          </Form.Item>
          {players.map((player, idx) => (
            <div key={player.key}>
              <Divider style={{ margin: 0 }}>
                Player {idx + 1}
                <DeleteOutlined
                  className="danger-icon"
                  role="button"
                  tabIndex={0}
                  aria-label={t('remove')}
                  onClick={() => remove(player.name)}
                  onKeyDown={activateOnKey(() => remove(player.name))}
                />
              </Divider>
              <Form.Item
                label="UUID"
                name={[player.name, 'uuid']}
                rules={[{ validator: validateXmcUuid }]}
              >
                <Input placeholder="069a79f4-44e9-4726-a5be-fca90e38aaf5" />
              </Form.Item>
              <Form.Item label="Name" name={[player.name, 'name']}>
                <Input placeholder="Shown in the log only" />
              </Form.Item>
            </div>
          ))}
        </>
      )}
    </Form.List>
  );
}

function XmcPaddings({
  tcpFieldName,
  form,
  absoluteSettingsPath,
}: {
  tcpFieldName: number;
  form: FormInstance;
  absoluteSettingsPath: (string | number)[];
}) {
  const { t } = useTranslation();
  const uid = useId();
  const paddingsPath = [...absoluteSettingsPath, 'paddings'];
  const noPaddingPath = [...absoluteSettingsPath, 'noPadding'];
  const paddings = Form.useWatch(paddingsPath, { form, preserve: true }) as unknown;
  const noPadding = Form.useWatch(noPaddingPath, { form, preserve: true }) as unknown;
  const hasTurns = Array.isArray(paddings) && paddings.length > 0;
  const mode = hasTurns ? 'custom' : noPadding === true ? 'off' : 'preset';

  return (
    <>
      <Form.Item label="Startup Padding" htmlFor={`${uid}-mode`} tooltip={XMC_PADDING_HINT}>
        <NativeSelect
          id={`${uid}-mode`}
          aria-describedby={`${uid}-hint`}
          value={mode}
          onChange={(next) => {
            form.setFieldValue(noPaddingPath, next === 'off' ? true : undefined);
            form.setFieldValue(
              paddingsPath,
              next === 'custom' ? [defaultXmcPaddingTurn()] : undefined,
            );
          }}
          options={[
            { value: 'preset', label: 'Built-in (recorded login)' },
            { value: 'custom', label: 'Custom schedule' },
            { value: 'off', label: 'Off' },
          ]}
        />
        <span id={`${uid}-hint`} hidden>
          {XMC_PADDING_HINT}
        </span>
      </Form.Item>
      <Form.Item name={[tcpFieldName, 'settings', 'noPadding']} hidden>
        <Switch aria-label="No Padding" />
      </Form.Item>
      {hasTurns && (
        <Form.List name={[tcpFieldName, 'settings', 'paddings']}>
          {(turns, { add, remove }) => (
            <>
              <Form.Item label="Turns">
                <Button
                  type="primary"
                  size="small"
                  icon={<PlusOutlined aria-hidden />}
                  aria-label={t('add')}
                  onClick={() => add(defaultXmcPaddingTurn())}
                />
              </Form.Item>
              {turns.map((turn, idx) => (
                <div key={turn.key}>
                  <Divider style={{ margin: 0 }}>
                    Turn {idx + 1}
                    {turns.length > 1 && (
                      <DeleteOutlined
                        className="danger-icon"
                        role="button"
                        tabIndex={0}
                        aria-label={t('remove')}
                        onClick={() => remove(turn.name)}
                        onKeyDown={activateOnKey(() => remove(turn.name))}
                      />
                    )}
                  </Divider>
                  <Form.Item label="Direction" name={[turn.name, 'direction']}>
                    <NativeSelect
                      options={[
                        { value: 'c2s', label: 'Client to server' },
                        { value: 's2c', label: 'Server to client' },
                      ]}
                    />
                  </Form.Item>
                  <Form.Item
                    label="Length (bytes)"
                    name={[turn.name, 'length']}
                    rules={[
                      { required: true, message: 'Length is required' },
                      { validator: validateXmcRange },
                    ]}
                  >
                    <Input placeholder="64-128" />
                  </Form.Item>
                  <Form.Item
                    label="Delay Before (ms)"
                    name={[turn.name, 'delay']}
                    rules={[{ validator: validateXmcRange }]}
                  >
                    <Input placeholder="50-150" />
                  </Form.Item>
                </div>
              ))}
            </>
          )}
        </Form.List>
      )}
    </>
  );
}

const FILTER_MASK_OPTION = { value: 'filter', label: UDP_MASK_LABELS.filter };
const FILTER_ALLOWED_HINT = 'Only these sources may connect; empty allows every source';
const FILTER_BLOCKED_HINT = 'These sources are dropped before any other mask runs';

// xray-core 26.10.21 (#7206) screens a listener's source IPs; a blocked match wins over an allowed
// one, and an empty list leaves that side open. Links and JSON subscriptions drop it.
function FilterMaskSettings({ fieldName }: { fieldName: number }) {
  const uid = useId();
  return (
    <>
      <Form.Item
        label="Allowed Source IPs"
        name={[fieldName, 'settings', 'allowedSourceIPs']}
        tooltip={FILTER_ALLOWED_HINT}
      >
        <Select
          aria-describedby={`${uid}-allowed-hint`}
          mode="tags"
          tagRender={selectTagRender}
          style={{ width: '100%' }}
          tokenSeparators={[',', ' ']}
          placeholder="10.0.0.0/8, geoip:ir"
        />
      </Form.Item>
      <span id={`${uid}-allowed-hint`} hidden>
        {FILTER_ALLOWED_HINT}
      </span>
      <Form.Item
        label="Blocked Source IPs"
        name={[fieldName, 'settings', 'blockedSourceIPs']}
        tooltip={FILTER_BLOCKED_HINT}
      >
        <Select
          aria-describedby={`${uid}-blocked-hint`}
          mode="tags"
          tagRender={selectTagRender}
          style={{ width: '100%' }}
          tokenSeparators={[',', ' ']}
          placeholder="203.0.113.7, geoip:cn"
        />
      </Form.Item>
      <span id={`${uid}-blocked-hint`} hidden>
        {FILTER_BLOCKED_HINT}
      </span>
    </>
  );
}

const PROXY_PROTOCOL_HINT =
  'Keep it last in the list: only then is the header the first thing on the wire. A listener refuses connections without one';

// xray-core 26.12.22 (#7281): a dialer writes the PROXY header, a listener requires it.
function ProxyProtocolSettings({ fieldName }: { fieldName: number }) {
  const uid = useId();
  return (
    <>
      <Form.Item
        label="Version"
        name={[fieldName, 'settings', 'version']}
        tooltip={PROXY_PROTOCOL_HINT}
      >
        <NativeSelect
          aria-describedby={`${uid}-hint`}
          options={[
            { value: 1, label: 'v1' },
            { value: 2, label: 'v2' },
          ]}
        />
      </Form.Item>
      <span id={`${uid}-hint`} hidden>
        {PROXY_PROTOCOL_HINT}
      </span>
    </>
  );
}

function SudokuSettings({ fieldName }: { fieldName: number }) {
  return (
    <>
      <Form.Item label="Password" name={[fieldName, 'settings', 'password']}>
        <Input />
      </Form.Item>
      <Form.Item
        label="ASCII"
        name={[fieldName, 'settings', 'ascii']}
        getValueProps={(value) => ({
          value: /^(prefer_)?ascii$/i.test(value ?? '') ? 'prefer_ascii' : '',
        })}
      >
        <NativeSelect
          options={[
            { value: '', label: 'Prefer entropy' },
            { value: 'prefer_ascii', label: 'Prefer ASCII' },
          ]}
        />
      </Form.Item>
      <Form.Item label="Custom Table" name={[fieldName, 'settings', 'customTable']}>
        <Input />
      </Form.Item>
      <Form.Item label="Custom Tables" name={[fieldName, 'settings', 'customTables']}>
        <Select
          mode="tags"
          tagRender={selectTagRender}
          style={{ width: '100%' }}
          tokenSeparators={[',']}
        />
      </Form.Item>
      <Form.Item label="Padding Min" name={[fieldName, 'settings', 'paddingMin']}>
        <InputNumber min={0} />
      </Form.Item>
      <Form.Item label="Padding Max" name={[fieldName, 'settings', 'paddingMax']}>
        <InputNumber min={0} />
      </Form.Item>
    </>
  );
}

// xray's fragment `packets` accepts "tlshello" or an arbitrary packet-number
// range like "1-3" (#5075 — presets only covered the common cases).
function validateFragmentPackets(_rule: unknown, value: unknown): Promise<void> {
  const str = typeof value === 'string' ? value.trim() : String(value ?? '').trim();
  // Packets count from 1, and the core takes a lone number as a range of one.
  const [from, to = from] = str.split('-').map(Number);
  if (str === '' || str === 'tlshello' || (/^\d+(-\d+)?$/.test(str) && Math.min(from, to) > 0)) {
    return Promise.resolve();
  }
  return Promise.reject(new Error('Use "tlshello" or a packet range like 1-3'));
}

// xray refuses only a 0 minimum in the LAST lengths entry; an earlier 0 is an
// empty segment, which PattN's tlshello-0-len preset relies on.
function validateFragmentLength(_rule: unknown, value: unknown, isLast: boolean): Promise<void> {
  const str = typeof value === 'string' ? value.trim() : String(value ?? '').trim();
  if (str.length === 0) {
    return Promise.reject(new Error('Length is required — remove the row if you do not need it'));
  }
  const min = Number(str.split('-')[0]);
  if (!Number.isFinite(min) || min < 0 || (isLast && min === 0)) {
    return Promise.reject(new Error('Length minimum must be greater than 0 (e.g. 100-200)'));
  }
  return Promise.resolve();
}

// A delay segment is a millisecond value or range; 0 is allowed (no delay),
// but an empty row would serialize as "" and break xray's Int32Range parse,
// so require a value and let the user remove the row instead.
function validateFragmentDelayEntry(_rule: unknown, value: unknown): Promise<void> {
  const str = typeof value === 'string' ? value.trim() : String(value ?? '').trim();
  if (str.length === 0) {
    return Promise.reject(
      new Error("Delay is required — remove the row if you don't want a delay"),
    );
  }
  if (!/^\d+(?:-\d+)?$/.test(str)) {
    return Promise.reject(new Error('Use a delay in ms, e.g. 10 or 10-20'));
  }
  return Promise.resolve();
}

// Per-segment range list for a fragment mask's `lengths`/`delays` (xray-core
// #6334): an editable list of dash-range strings. xray applies entry N to
// fragment segment N, clamping to the last entry. `minItems` keeps at least
// one length row so the config never collapses to an empty (rejected) list.
function FragmentRangeList({
  listName,
  label,
  placeholder,
  validator,
  minItems = 0,
}: {
  listName: (string | number)[];
  label: string;
  placeholder: string;
  validator?: (rule: unknown, value: unknown, isLast: boolean) => Promise<void>;
  minItems?: number;
}) {
  const { t } = useTranslation();
  return (
    <Form.List name={listName}>
      {(fields, { add, remove }) => (
        <>
          <Form.Item label={label}>
            <Button
              type="primary"
              size="small"
              icon={<PlusOutlined aria-hidden />}
              aria-label={t('add')}
              onClick={() => add('')}
            />
          </Form.Item>
          {fields.map((field, idx) => (
            <Form.Item
              key={field.key}
              label={`#${idx + 1}`}
              name={field.name}
              rules={
                validator
                  ? [{ validator: (r, v) => validator(r, v, idx === fields.length - 1) }]
                  : undefined
              }
            >
              <Input
                placeholder={placeholder}
                suffix={
                  fields.length > minItems ? (
                    <DeleteOutlined
                      className="danger-icon"
                      role="button"
                      tabIndex={0}
                      aria-label={t('remove')}
                      onClick={() => remove(field.name)}
                      onKeyDown={activateOnKey(() => remove(field.name))}
                    />
                  ) : null
                }
              />
            </Form.Item>
          ))}
        </>
      )}
    </Form.List>
  );
}

// randRange bytes must sit in 0-255 — xray rejects the whole config with
// "invalid randRange" otherwise (reversed ranges like "200-100" are fine,
// xray reorders them).
function validateRandRange(_rule: unknown, value: unknown): Promise<void> {
  const str = typeof value === 'string' ? value.trim() : String(value ?? '').trim();
  if (str.length === 0) return Promise.resolve();
  const m = /^(\d{1,3})(?:-(\d{1,3}))?$/.exec(str);
  if (!m) return Promise.reject(new Error('Use a byte value or range like 0-255'));
  const from = Number(m[1]);
  const to = m[2] !== undefined ? Number(m[2]) : from;
  if (from > 255 || to > 255) {
    return Promise.reject(new Error('randRange bytes must be within 0-255'));
  }
  return Promise.resolve();
}

function getDeep(obj: unknown, path: (string | number)[]): unknown {
  let cur: unknown = obj;
  for (const key of path) {
    if (cur == null || typeof cur !== 'object') return undefined;
    cur = (cur as Record<string | number, unknown>)[key];
  }
  return cur;
}

// Mojang hands the profile UUID back undashed from the session server and
// dashed from most other endpoints; xray-core parses either, so accept both
// rather than forcing the operator to reformat what they pasted.
const XMC_UUID_PATTERN =
  /^(?:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[0-9a-fA-F]{32})$/;
const XMC_USERNAME_PATTERN = /^[A-Za-z0-9_]{3,16}$/;

function validateXmcUsername(_rule: unknown, value: unknown): Promise<void> {
  if (typeof value === 'string' && XMC_USERNAME_PATTERN.test(value)) return Promise.resolve();
  return Promise.reject(new Error('3-16 characters, letters/digits/underscore only'));
}

function validateXmcUuid(_rule: unknown, value: unknown): Promise<void> {
  if (typeof value === 'string' && XMC_UUID_PATTERN.test(value.trim())) return Promise.resolve();
  return Promise.reject(new Error('Enter the profile UUID (dashed or 32 hex characters)'));
}

// Each mask needs at least one fully signed profile since xray-core #6487 —
// an empty or partial list makes the core reject the whole config, so the
// panel blocks the save here rather than letting the backend drop the mask.
function XmcProfilesList({ tcpFieldName }: { tcpFieldName: number }) {
  const { t } = useTranslation();
  return (
    <Form.List name={[tcpFieldName, 'settings', 'profiles']}>
      {(profiles, { add, remove }) => (
        <>
          <Form.Item
            label="Profiles"
            extra="Signed Minecraft session profiles; resolve the UUID by username, then fetch the profile with unsigned=false."
          >
            <Button
              type="primary"
              size="small"
              icon={<PlusOutlined aria-hidden />}
              aria-label={t('add')}
              onClick={() => add(defaultXmcProfile())}
            />
          </Form.Item>
          {profiles.map((profile, idx) => (
            <div key={profile.key}>
              <Divider style={{ margin: 0 }}>
                Profile {idx + 1}
                <DeleteOutlined
                  className="danger-icon"
                  role="button"
                  tabIndex={0}
                  aria-label={t('remove')}
                  onClick={() => remove(profile.name)}
                  onKeyDown={activateOnKey(() => remove(profile.name))}
                />
              </Divider>
              <Form.Item
                label="Username"
                name={[profile.name, 'username']}
                rules={[{ validator: validateXmcUsername }]}
              >
                <Input placeholder="Notch" />
              </Form.Item>
              <Form.Item
                label="UUID"
                name={[profile.name, 'uuid']}
                rules={[{ validator: validateXmcUuid }]}
              >
                <Input placeholder="069a79f4-44e9-4726-a5be-fca90e38aaf5" />
              </Form.Item>
              <Form.Item
                label="Textures Value"
                name={[profile.name, 'texturesValue']}
                rules={[{ required: true, message: 'Textures value is required' }]}
              >
                <Input.TextArea
                  autoSize={{ minRows: 2, maxRows: 4 }}
                  placeholder="Base64 value from the session profile"
                />
              </Form.Item>
              <Form.Item
                label="Textures Signature"
                name={[profile.name, 'texturesSignature']}
                rules={[{ required: true, message: 'Textures signature is required' }]}
              >
                <Input.TextArea
                  autoSize={{ minRows: 2, maxRows: 4 }}
                  placeholder="Base64 signature from the session profile"
                />
              </Form.Item>
            </div>
          ))}
        </>
      )}
    </Form.List>
  );
}

const HEADER_CUSTOM_TCP_GROUPS = [
  { key: 'clients', label: 'Clients', tooltip: undefined },
  { key: 'servers', label: 'Servers', tooltip: undefined },
  {
    key: 'errors',
    label: 'Errors',
    tooltip: 'Sent instead when the matching client group fails to match, e.g. an HTTP 400',
  },
] as const;

const UDP_MODE_HINT =
  'Prefix puts the header on every packet; Standalone exchanges it as separate handshake packets first';
const NOISE_RESET_HINT = 'Seconds before the noise is sent to a destination again; 0 sends it once';
const NOISE_SCRIPT_HINT =
  'A Lua file xray-core runs to build the noise, found beside the xray binary; replaces the noise list';
const DOH_TLS_HINT =
  'tlsSettings for the https:// addresses, e.g. a serverName to front the domain';
const DOH_QUIC_HINT = 'QUIC parameters for an https:// address reached over h3';
const REUSE_HINT = 'Writes the bytes an earlier item captured under this name';
const TRANSFORM_HINT =
  'An expression tree, e.g. {"op": "concat", "args": [{"type": "str", "bytes": "OK "}, {"reuse": "nonce"}]}';
const CAPTURE_HINT = 'Saves the bytes this item writes or reads under a name later items can reuse';
const UDP_HOP_HINT =
  'Advertised to clients as a hop range; the server listens on its own port only';

function HeaderCustomGroups({
  tcpFieldName,
  form,
  absoluteSettingsPath,
}: {
  tcpFieldName: number;
  form: FormInstance;
  absoluteSettingsPath: (string | number)[];
}) {
  const { t } = useTranslation();
  const uid = useId();
  return (
    <>
      {HEADER_CUSTOM_TCP_GROUPS.map(({ key: groupKey, label, tooltip }) => (
        <Form.List key={groupKey} name={[tcpFieldName, 'settings', groupKey]}>
          {(groups, { add: addGroup, remove: removeGroup }) => (
            <>
              <Form.Item label={label} tooltip={tooltip}>
                <Button
                  type="primary"
                  size="small"
                  icon={<PlusOutlined aria-hidden />}
                  aria-label={t('add')}
                  aria-describedby={`${uid}-${groupKey}-hint`}
                  onClick={() => addGroup([defaultClientServerItem()])}
                />
                <span id={`${uid}-${groupKey}-hint`} hidden>
                  {tooltip}
                </span>
              </Form.Item>
              {groups.map((group, gi) => (
                <div key={group.key}>
                  <Divider style={{ margin: 0 }}>
                    {label} Group {gi + 1}
                    <DeleteOutlined
                      className="danger-icon"
                      role="button"
                      tabIndex={0}
                      aria-label={t('remove')}
                      onClick={() => removeGroup(group.name)}
                      onKeyDown={activateOnKey(() => removeGroup(group.name))}
                    />
                  </Divider>
                  <Form.List name={[group.name]}>
                    {(items, { add: addItem, remove: removeItem }) => (
                      <>
                        <Form.Item label="Items">
                          <Button
                            size="small"
                            icon={<PlusOutlined aria-hidden />}
                            aria-label={t('add')}
                            onClick={() => addItem(defaultClientServerItem())}
                          />
                        </Form.Item>
                        {items.map((item, ii) => (
                          <div key={item.key}>
                            <Divider style={{ margin: 0 }}>
                              Item {ii + 1}
                              <DeleteOutlined
                                className="danger-icon"
                                role="button"
                                tabIndex={0}
                                aria-label={t('remove')}
                                onClick={() => removeItem(item.name)}
                                onKeyDown={activateOnKey(() => removeItem(item.name))}
                              />
                            </Divider>
                            <ItemEditor
                              fieldName={item.name}
                              form={form}
                              absoluteItemPath={[
                                ...absoluteSettingsPath,
                                groupKey,
                                group.name,
                                item.name,
                              ]}
                              showDelay
                              allowVariables
                            />
                          </div>
                        ))}
                      </>
                    )}
                  </Form.List>
                </div>
              ))}
            </>
          )}
        </Form.List>
      ))}
    </>
  );
}

function UdpMasksList({
  base,
  form,
  choice,
  warnLinkLoss,
  onKcpMtu,
}: {
  base: (string | number)[];
  form: FormInstance;
  choice: UdpMaskChoice;
  warnLinkLoss: boolean;
  onKcpMtu?: (mtu: number) => void;
}) {
  const { t } = useTranslation();
  return (
    <Form.List name={[...base, 'udp']}>
      {(fields, { add, remove }) => (
        <>
          <Form.Item label="UDP Masks">
            <Button
              type="primary"
              size="small"
              icon={<PlusOutlined aria-hidden />}
              aria-label={t('add')}
              onClick={() =>
                add({ type: choice.initial, settings: defaultUdpMaskSettings(choice.initial) })
              }
            />
          </Form.Item>
          {fields.map((field, mIdx) => (
            <UdpMaskItem
              key={field.key}
              fieldName={field.name}
              displayIndex={mIdx + 1}
              form={form}
              listPath={[...base, 'udp']}
              types={choice.types}
              warnLinkLoss={warnLinkLoss}
              onKcpMtu={onKcpMtu}
              onRemove={() => remove(field.name)}
            />
          ))}
        </>
      )}
    </Form.List>
  );
}

// A hysteria2:// link names no mask but Salamander; the server runs noise and filter alone.
const HYSTERIA_LINK_MASKS = ['salamander', 'noise', 'filter'];
const LINK_LOSS_HINT =
  'hysteria2:// links and Clash cannot name this mask; only a JSON subscription carries it to the client';

function UdpMaskItem({
  fieldName,
  displayIndex,
  form,
  listPath,
  types,
  warnLinkLoss,
  onKcpMtu,
  onRemove,
}: {
  fieldName: number;
  displayIndex: number;
  form: FormInstance;
  listPath: (string | number)[];
  types: UdpMask[];
  warnLinkLoss: boolean;
  onKcpMtu?: (mtu: number) => void;
  onRemove: () => void;
}) {
  const absolutePath = [...listPath, fieldName];
  const { t } = useTranslation();
  const maskType = Form.useWatch([...absolutePath, 'type'], form) as string | undefined;
  const linkLosesMask =
    warnLinkLoss && maskType !== undefined && !HYSTERIA_LINK_MASKS.includes(maskType);

  const onTypeChange = (v: UdpMask) => {
    form.setFieldValue([...absolutePath, 'settings'], defaultUdpMaskSettings(v));
    if (v === 'xdns') onKcpMtu?.(XDNS_KCP_MTU);
  };

  return (
    <div>
      <Divider style={{ margin: 0 }}>
        UDP Mask {displayIndex}
        <DeleteOutlined
          className="danger-icon"
          role="button"
          tabIndex={0}
          aria-label={t('remove')}
          onClick={onRemove}
          onKeyDown={activateOnKey(onRemove)}
        />
      </Divider>

      <Form.Item
        label="Type"
        name={[fieldName, 'type']}
        extra={linkLosesMask && <Typography.Text type="warning">{LINK_LOSS_HINT}</Typography.Text>}
      >
        <NativeSelect
          onChange={onTypeChange}
          options={types.map((value) => ({ value, label: UDP_MASK_LABELS[value] }))}
        />
      </Form.Item>

      <Form.Item
        noStyle
        shouldUpdate={(prev, curr) =>
          getDeep(prev, [...absolutePath, 'type']) !== getDeep(curr, [...absolutePath, 'type'])
        }
      >
        {({ getFieldValue }) => {
          const type = getFieldValue([...absolutePath, 'type']) as string | undefined;
          if (type === 'salamander') {
            return (
              <SalamanderUdpMaskSettings
                fieldName={fieldName}
                form={form}
                absolutePath={absolutePath}
              />
            );
          }
          if (type === 'mkcp-legacy') {
            return (
              <>
                <Form.Item label="Header" name={[fieldName, 'settings', 'header']}>
                  <NativeSelect
                    options={[
                      { value: '', label: 'Original / AES-128-GCM' },
                      { value: 'dns', label: 'DNS' },
                      { value: 'dtls', label: 'DTLS 1.2' },
                      { value: 'srtp', label: 'SRTP' },
                      { value: 'utp', label: 'uTP' },
                      { value: 'wechat', label: 'WeChat Video' },
                      { value: 'wireguard', label: 'WireGuard' },
                    ]}
                  />
                </Form.Item>
                <Form.Item label="Value" name={[fieldName, 'settings', 'value']}>
                  <Input placeholder="password (AES-128-GCM) or domain (DNS header)" />
                </Form.Item>
              </>
            );
          }
          if (type === 'xdns') {
            return <XdnsSettings udpFieldName={fieldName} />;
          }
          if (type === 'udphop') {
            return <UdpHopSettings udpFieldName={fieldName} />;
          }
          if (type === 'turn') return <TurnSettings udpFieldName={fieldName} />;
          if (type === 'filter') return <FilterMaskSettings fieldName={fieldName} />;
          if (type === 'xicmp') {
            return (
              <>
                <Form.Item
                  label="Dgram"
                  name={[fieldName, 'settings', 'dgram']}
                  valuePropName="checked"
                >
                  <Switch />
                </Form.Item>
                <Form.Item label="IPs" name={[fieldName, 'settings', 'ips']}>
                  <Select
                    mode="tags"
                    tagRender={selectTagRender}
                    style={{ width: '100%' }}
                    tokenSeparators={[',']}
                  />
                </Form.Item>
              </>
            );
          }
          if (type === 'realm') {
            return (
              <>
                <Form.Item label="URL" name={[fieldName, 'settings', 'url']}>
                  <Input placeholder="realm://token@host:port/id" />
                </Form.Item>
                <Form.Item label="STUN Servers" name={[fieldName, 'settings', 'stunServers']}>
                  <Select
                    mode="tags"
                    tagRender={selectTagRender}
                    style={{ width: '100%' }}
                    tokenSeparators={[',']}
                    placeholder="host:port"
                  />
                </Form.Item>
                <Form.Item label="IP Mode" name={[fieldName, 'settings', 'ipMode']}>
                  <Select
                    allowClear
                    placeholder="dual"
                    options={[
                      { value: 'dual', label: 'Dual' },
                      { value: 'v4', label: 'IPv4' },
                      { value: 'v6', label: 'IPv6' },
                    ]}
                  />
                </Form.Item>
                <Form.Item
                  label="Port Mapping (UPnP / NAT-PMP)"
                  name={[fieldName, 'settings', 'portMapping', 'enabled']}
                  valuePropName="checked"
                >
                  <Switch />
                </Form.Item>
                <Form.Item
                  label="Mapping Timeout (s)"
                  name={[fieldName, 'settings', 'portMapping', 'timeout']}
                >
                  <InputNumber min={0} placeholder="10 = default" />
                </Form.Item>
                <Form.Item
                  label="Mapping Lifetime (s)"
                  name={[fieldName, 'settings', 'portMapping', 'lifetime']}
                >
                  <InputNumber min={0} placeholder="600 = default" />
                </Form.Item>
                <Divider plain style={{ margin: '8px 0' }}>
                  TLS (optional)
                </Divider>
                <Form.Item noStyle name={[fieldName, 'settings', 'tlsConfig']}>
                  <RealmTlsInput />
                </Form.Item>
              </>
            );
          }
          if (type === 'header-custom') {
            return (
              <UdpHeaderCustom
                udpFieldName={fieldName}
                form={form}
                absoluteSettingsPath={[...absolutePath, 'settings']}
              />
            );
          }
          if (type === 'sudoku') return <SudokuSettings fieldName={fieldName} />;
          if (type === 'noise') {
            return (
              <NoiseItems
                udpFieldName={fieldName}
                form={form}
                absoluteSettingsPath={[...absolutePath, 'settings']}
              />
            );
          }
          return null;
        }}
      </Form.Item>
    </div>
  );
}

// tlsConfig is a whole tlsSettings object. It is edited as one value, so the keys without an input
// here stay; there is none for a fingerprint, which this plain TLS client never reads.
function RealmTlsInput({
  value,
  onChange,
}: {
  value?: Record<string, unknown>;
  onChange?: (next: Record<string, unknown> | undefined) => void;
}) {
  const uid = useId();
  const set = (key: string, next: string | string[]) => {
    const { [key]: _previous, ...rest } = value ?? {};
    const tls = next.length > 0 ? { ...rest, [key]: next } : rest;
    onChange?.(Object.keys(tls).length > 0 ? tls : undefined);
  };
  const text = (key: string) => {
    const stored = value?.[key];
    return typeof stored === 'string' ? stored : '';
  };
  const pinsValid = isCertPinList(text('pinnedPeerCertSha256'));
  return (
    <>
      <Form.Item label="Server Name" htmlFor={`${uid}-sni`}>
        <Input
          id={`${uid}-sni`}
          value={text('serverName')}
          onChange={(e) => set('serverName', e.target.value)}
          placeholder="SNI for the realm server; empty uses its host"
        />
      </Form.Item>
      <Form.Item label="ALPN" htmlFor={`${uid}-alpn`}>
        <Select
          id={`${uid}-alpn`}
          mode="multiple"
          tagRender={selectTagRender}
          style={{ width: '100%' }}
          value={Array.isArray(value?.alpn) ? (value.alpn as string[]) : []}
          onChange={(next: string[]) => set('alpn', next)}
          options={[
            { value: 'h3', label: 'h3' },
            { value: 'h2', label: 'h2' },
            { value: 'http/1.1', label: 'http/1.1' },
          ]}
        />
      </Form.Item>
      <Form.Item
        label="Pinned Cert SHA-256"
        htmlFor={`${uid}-pins`}
        validateStatus={pinsValid ? undefined : 'error'}
        help={pinsValid ? undefined : 'Use 64 hex digits per pin, separated by commas'}
      >
        <Input
          id={`${uid}-pins`}
          value={text('pinnedPeerCertSha256')}
          onChange={(e) => set('pinnedPeerCertSha256', e.target.value)}
          placeholder="Trusts a self-signed realm server"
        />
      </Form.Item>
      <Form.Item label="Verify Cert by Name" htmlFor={`${uid}-vcn`}>
        <Input
          id={`${uid}-vcn`}
          value={text('verifyPeerCertByName')}
          onChange={(e) => set('verifyPeerCertByName', e.target.value)}
          placeholder="example.com"
        />
      </Form.Item>
    </>
  );
}

function SalamanderUdpMaskSettings({
  fieldName,
  form,
  absolutePath,
}: {
  fieldName: number;
  form: FormInstance;
  absolutePath: (string | number)[];
}) {
  const { t } = useTranslation();
  const uid = useId();
  const packetSizePath = [...absolutePath, 'settings', 'packetSize'];
  const packetSize = Form.useWatch(packetSizePath, { form, preserve: true });
  const mode = typeof packetSize === 'string' && packetSize.trim() !== '' ? 'gecko' : 'salamander';

  return (
    <>
      <Form.Item
        htmlFor={`${uid}-salamander-mode`}
        label="Mode"
        extra={
          mode === 'gecko'
            ? 'Salamander plus Gecko: splits each packet into random-padded fragments sized within the range below, defeating packet-length fingerprinting. Stored as Salamander with packetSize.'
            : 'Scrambles each packet into random-looking bytes.'
        }
      >
        <NativeSelect
          id={`${uid}-salamander-mode`}
          value={mode}
          onChange={(next) => {
            if (next === 'gecko') {
              const current = form.getFieldValue(packetSizePath);
              form.setFieldValue(
                packetSizePath,
                parseGeckoPacketSize(current)
                  ? current
                  : formatGeckoPacketSize(
                      DEFAULT_GECKO_PACKET_SIZE.min,
                      DEFAULT_GECKO_PACKET_SIZE.max,
                    ),
              );
            } else {
              form.setFieldValue(packetSizePath, undefined);
            }
          }}
          options={[
            { value: 'salamander', label: 'Salamander' },
            { value: 'gecko', label: 'Gecko experimental' },
          ]}
        />
      </Form.Item>

      <Form.Item label="Password">
        <Space.Compact block>
          <Form.Item
            name={[fieldName, 'settings', 'password']}
            noStyle
            rules={[{ validator: validateSalamanderPassword }]}
          >
            <Input
              aria-label="Password"
              placeholder="Obfuscation password"
              style={{ width: 'calc(100% - 32px)' }}
            />
          </Form.Item>
          <Button
            icon={<ReloadOutlined aria-hidden />}
            aria-label={t('regenerate')}
            onClick={() =>
              form.setFieldValue(
                [...absolutePath, 'settings', 'password'],
                RandomUtil.randomLowerAndNum(16),
              )
            }
          />
        </Space.Compact>
      </Form.Item>

      {mode === 'gecko' && (
        <Form.Item
          label="Packet size"
          name={[fieldName, 'settings', 'packetSize']}
          rules={[{ validator: validateGeckoPacketSize }]}
          extra="Serialized as a string range, for example 512-1200."
        >
          <GeckoPacketSizeInput />
        </Form.Item>
      )}
    </>
  );
}

function GeckoPacketSizeInput({
  id,
  value,
  onChange,
}: {
  id?: string;
  value?: string;
  onChange?: (value: string) => void;
}) {
  const { min, max } = splitGeckoPacketSize(value);

  return (
    <Space.Compact block>
      <InputNumber
        id={id}
        prefix="Min"
        min={GECKO_MIN_PACKET_SIZE}
        max={GECKO_MAX_PACKET_SIZE}
        precision={0}
        value={min}
        placeholder={String(DEFAULT_GECKO_PACKET_SIZE.min)}
        onChange={(next) => onChange?.(`${next ?? ''}-${max ?? ''}`)}
        style={{ width: '50%' }}
      />
      <InputNumber
        aria-label="Packet size max"
        prefix="Max"
        min={GECKO_MIN_PACKET_SIZE}
        max={GECKO_MAX_PACKET_SIZE}
        precision={0}
        value={max}
        placeholder={String(DEFAULT_GECKO_PACKET_SIZE.max)}
        onChange={(next) => onChange?.(`${min ?? ''}-${next ?? ''}`)}
        style={{ width: '50%' }}
      />
    </Space.Compact>
  );
}

function UdpHeaderCustom({
  udpFieldName,
  form,
  absoluteSettingsPath,
}: {
  udpFieldName: number;
  form: FormInstance;
  absoluteSettingsPath: (string | number)[];
}) {
  const { t } = useTranslation();
  const uid = useId();
  return (
    <>
      <Form.Item label="Mode" name={[udpFieldName, 'settings', 'mode']} tooltip={UDP_MODE_HINT}>
        <Select
          aria-describedby={`${uid}-mode-hint`}
          allowClear
          placeholder="Prefix"
          options={[
            { value: 'prefix', label: 'Prefix' },
            { value: 'standalone', label: 'Standalone' },
          ]}
        />
      </Form.Item>
      <span id={`${uid}-mode-hint`} hidden>
        {UDP_MODE_HINT}
      </span>
      {(['client', 'server'] as const).map((groupKey) => (
        <Form.List key={groupKey} name={[udpFieldName, 'settings', groupKey]}>
          {(items, { add, remove }) => (
            <>
              <Form.Item label={groupKey === 'client' ? 'Client' : 'Server'}>
                <Button
                  type="primary"
                  size="small"
                  icon={<PlusOutlined aria-hidden />}
                  aria-label={t('add')}
                  onClick={() => add(defaultUdpClientServerItem())}
                />
              </Form.Item>
              {items.map((item, ci) => (
                <div key={item.key}>
                  <Divider style={{ margin: 0 }}>
                    {groupKey === 'client' ? 'Client' : 'Server'} {ci + 1}
                    <DeleteOutlined
                      className="danger-icon"
                      role="button"
                      tabIndex={0}
                      aria-label={t('remove')}
                      onClick={() => remove(item.name)}
                      onKeyDown={activateOnKey(() => remove(item.name))}
                    />
                  </Divider>
                  <ItemEditor
                    fieldName={item.name}
                    form={form}
                    absoluteItemPath={[...absoluteSettingsPath, groupKey, item.name]}
                    allowVariables
                  />
                </div>
              ))}
            </>
          )}
        </Form.List>
      ))}
    </>
  );
}

const XDNS_RECORD_TYPE_OPTIONS = [
  { value: 16, label: 'TXT' },
  { value: 1, label: 'A' },
  { value: 28, label: 'AAAA' },
  { value: 5, label: 'CNAME' },
];

// Every xdns key needs a registered field: the finalmask watch drops keys without one.
// Resolvers and extraPoll are read by clients only; a server keeps them for the share link.
const XDNS_ALPHABET_HINT =
  'The 32 characters that carry the data in the queried names; both ends must use the same ones';

// xray-core 26.12.22 (#7457) lowercases the alphabet, then refuses a repeated character.
function validateXdnsAlphabet(_rule: unknown, value: unknown): Promise<void> {
  const text = typeof value === 'string' ? value.toLowerCase() : '';
  if (text === '' || (/^[a-z0-9]{32}$/.test(text) && new Set(text).size === 32)) {
    return Promise.resolve();
  }
  return Promise.reject(new Error('Use 32 different letters or digits'));
}

function XdnsSettings({ udpFieldName }: { udpFieldName: number }) {
  const { t } = useTranslation();
  const uid = useId();
  return (
    <>
      <Form.List name={[udpFieldName, 'settings', 'domains']}>
        {(domains, { add, remove }) => (
          <>
            <Form.Item label="Domains">
              <Button
                type="primary"
                size="small"
                icon={<PlusOutlined aria-hidden />}
                aria-label={t('add')}
                onClick={() => add({ names: [], edns0: XDNS_LEGACY_EDNS0 })}
              />
            </Form.Item>
            {domains.map((domain, di) => (
              <div key={domain.key}>
                <Divider style={{ margin: 0 }}>
                  Domain {di + 1}
                  <DeleteOutlined
                    className="danger-icon"
                    role="button"
                    tabIndex={0}
                    aria-label={t('remove')}
                    onClick={() => remove(domain.name)}
                    onKeyDown={activateOnKey(() => remove(domain.name))}
                  />
                </Divider>
                <Form.Item label="Names" name={[domain.name, 'names']}>
                  <Select
                    mode="tags"
                    tagRender={selectTagRender}
                    style={{ width: '100%' }}
                    tokenSeparators={[',']}
                    placeholder="t.example.com"
                  />
                </Form.Item>
                <Form.Item label="Record Types" name={[domain.name, 'types']}>
                  <Select
                    mode="multiple"
                    tagRender={selectTagRender}
                    options={XDNS_RECORD_TYPE_OPTIONS}
                    placeholder="TXT (client), all (server)"
                  />
                </Form.Item>
                <Form.Item label="EDNS0" name={[domain.name, 'edns0']}>
                  <InputNumber min={512} max={4096} placeholder="off" />
                </Form.Item>
                <Form.Item label="Length Limit" name={[domain.name, 'lenLimit']}>
                  <InputNumber min={0} max={255} placeholder="255" />
                </Form.Item>
                <Form.Item label="Label Limit" name={[domain.name, 'labelLimit']}>
                  <InputNumber min={0} max={63} placeholder="63" />
                </Form.Item>
                <Form.Item
                  label="Alphabet"
                  name={[domain.name, 'alphabet']}
                  tooltip={XDNS_ALPHABET_HINT}
                  rules={[{ validator: validateXdnsAlphabet }]}
                >
                  <Input
                    aria-describedby={`${uid}-alphabet-hint-${di}`}
                    placeholder="abcdefghijklmnopqrstuvwxyz234567"
                  />
                </Form.Item>
                <span id={`${uid}-alphabet-hint-${di}`} hidden>
                  {XDNS_ALPHABET_HINT}
                </span>
              </div>
            ))}
          </>
        )}
      </Form.List>
      <Form.List name={[udpFieldName, 'settings', 'resolvers']}>
        {(resolvers, { add, remove }) => (
          <>
            <Form.Item label="Resolvers (client)">
              <Button
                type="primary"
                size="small"
                icon={<PlusOutlined aria-hidden />}
                aria-label={t('add')}
                onClick={() => add({ addrs: [] })}
              />
            </Form.Item>
            {resolvers.map((resolver, ri) => (
              <div key={resolver.key}>
                <Divider style={{ margin: 0 }}>
                  Resolver {ri + 1}
                  <DeleteOutlined
                    className="danger-icon"
                    role="button"
                    tabIndex={0}
                    aria-label={t('remove')}
                    onClick={() => remove(resolver.name)}
                    onKeyDown={activateOnKey(() => remove(resolver.name))}
                  />
                </Divider>
                <Form.Item label="Addresses" name={[resolver.name, 'addrs']}>
                  <Select
                    mode="tags"
                    tagRender={selectTagRender}
                    style={{ width: '100%' }}
                    tokenSeparators={[',', ' ']}
                    placeholder="udp://8.8.8.8:53, https://dns.google/dns-query"
                  />
                </Form.Item>
                <Form.Item label="Workers" name={[resolver.name, 'worker']}>
                  <InputNumber min={1} placeholder="32" />
                </Form.Item>
                <Form.Item
                  label="DoH TLS"
                  name={[resolver.name, 'tlsConfig']}
                  tooltip={DOH_TLS_HINT}
                >
                  <JsonObjectInput
                    aria-describedby={`${uid}-doh-tls-hint-${ri}`}
                    placeholder='{"serverName": "dns.google", "fingerprint": "chrome"}'
                  />
                </Form.Item>
                <span id={`${uid}-doh-tls-hint-${ri}`} hidden>
                  {DOH_TLS_HINT}
                </span>
                <Form.Item
                  label="DoH QUIC"
                  name={[resolver.name, 'quicConfig']}
                  tooltip={DOH_QUIC_HINT}
                >
                  <JsonObjectInput
                    aria-describedby={`${uid}-doh-quic-hint-${ri}`}
                    placeholder='{"congestion": "bbr"}'
                  />
                </Form.Item>
                <span id={`${uid}-doh-quic-hint-${ri}`} hidden>
                  {DOH_QUIC_HINT}
                </span>
              </div>
            ))}
          </>
        )}
      </Form.List>
      <Form.Item label="Extra Poll (client)" name={[udpFieldName, 'settings', 'extraPoll']}>
        <InputNumber min={0} max={3} placeholder="0" />
      </Form.Item>
    </>
  );
}

const UDP_HOP_MODES = [
  { value: 'intervalRemote', label: 'Rotate server port (interval)' },
  { value: 'perConnRemote', label: 'Random server port per connection' },
  { value: 'intervalLocal', label: 'Rotate local port (interval)' },
];

// xray-core lowercases each comma-separated mode, so a lowercase one (from an mport
// import) still maps onto its option here.
function udpHopModesFromWire(value: unknown): string[] {
  if (typeof value !== 'string') return [];
  return value
    .split(',')
    .map((mode) => mode.trim())
    .filter(Boolean)
    .map(
      (mode) =>
        UDP_HOP_MODES.find((m) => m.value.toLowerCase() === mode.toLowerCase())?.value ?? mode,
    );
}

function validateUdpHopInterval(_: unknown, value: unknown) {
  if (value == null || value === '') return Promise.resolve();
  const bounds = String(value)
    .split('-')
    .map((v) => Number(v.trim()));
  const valid = bounds.length <= 2 && bounds.every((v) => Number.isInteger(v) && v >= 5);
  return valid ? Promise.resolve() : Promise.reject(new Error('seconds ≥ 5, e.g. 30 or 5-10'));
}

// Client-only hopping (xray-core 26.9.9); every key needs a registered field because the
// finalmask watch drops keys without one.
function UdpHopSettings({ udpFieldName }: { udpFieldName: number }) {
  return (
    <>
      <Form.Item
        label="Mode"
        name={[udpFieldName, 'settings', 'mode']}
        getValueProps={(value) => ({ value: udpHopModesFromWire(value) })}
        normalize={(value: string[]) => value.join(',')}
        rules={[{ required: true, message: 'pick at least one mode' }]}
      >
        <Select mode="multiple" tagRender={selectTagRender} options={UDP_HOP_MODES} />
      </Form.Item>
      <Form.Item
        label="Interval (s)"
        name={[udpFieldName, 'settings', 'interval']}
        rules={[{ validator: validateUdpHopInterval }]}
      >
        <Input placeholder="30 or 5-10" />
      </Form.Item>
      <Form.Item label="Remote Ports" name={[udpFieldName, 'settings', 'remotePorts']}>
        <Input placeholder="20000-50000" />
      </Form.Item>
      <Form.Item label="Remote IPs" name={[udpFieldName, 'settings', 'remoteIPs']}>
        <Select
          mode="tags"
          tagRender={selectTagRender}
          style={{ width: '100%' }}
          tokenSeparators={[',', ' ']}
        />
      </Form.Item>
    </>
  );
}

const TURN_SERVERS_HINT =
  "Relays that carry this outbound's UDP, tried in order; a server without a port uses 3478";

// xray-core 26.12.22 (#7532) needs at least one relay and credentials on each. Every key needs a
// registered field because the finalmask watch drops keys without one.
function TurnSettings({ udpFieldName }: { udpFieldName: number }) {
  const { t } = useTranslation();
  const uid = useId();
  return (
    <>
      <Form.List name={[udpFieldName, 'settings', 'servers']}>
        {(servers, { add, remove }) => (
          <>
            <Form.Item label="TURN Servers" tooltip={TURN_SERVERS_HINT}>
              <Button
                type="primary"
                size="small"
                icon={<PlusOutlined aria-hidden />}
                aria-label={t('add')}
                aria-describedby={`${uid}-servers-hint`}
                onClick={() => add(defaultTurnServer())}
              />
              <span id={`${uid}-servers-hint`} hidden>
                {TURN_SERVERS_HINT}
              </span>
            </Form.Item>
            {servers.map((server, si) => (
              <div key={server.key}>
                <Divider style={{ margin: 0 }}>
                  Server {si + 1}
                  {servers.length > 1 && (
                    <DeleteOutlined
                      className="danger-icon"
                      role="button"
                      tabIndex={0}
                      aria-label={t('remove')}
                      onClick={() => remove(server.name)}
                      onKeyDown={activateOnKey(() => remove(server.name))}
                    />
                  )}
                </Divider>
                <Form.Item
                  label="Address"
                  name={[server.name, 'server']}
                  rules={[{ required: true, message: 'Address is required' }]}
                >
                  <Input placeholder="turn.example.com:3478" />
                </Form.Item>
                <Form.Item
                  label="Username"
                  name={[server.name, 'username']}
                  rules={[{ required: true, message: 'Username is required' }]}
                >
                  <Input />
                </Form.Item>
                <Form.Item
                  label="Password"
                  name={[server.name, 'password']}
                  rules={[{ required: true, message: 'Password is required' }]}
                >
                  <Input />
                </Form.Item>
              </div>
            ))}
          </>
        )}
      </Form.List>
      <Form.Item label="Request Timeout (ms)" name={[udpFieldName, 'settings', 'timeout']}>
        <InputNumber min={500} max={30000} placeholder="5000" />
      </Form.Item>
      <Form.Item label="Allocation Lifetime (s)" name={[udpFieldName, 'settings', 'lifetime']}>
        <InputNumber min={60} max={3600} placeholder="600" />
      </Form.Item>
      <Form.Item label="Idle Timeout (s)" name={[udpFieldName, 'settings', 'idle']}>
        <InputNumber min={1} placeholder="300" />
      </Form.Item>
      <Form.Item
        label="Disable Channel Bind"
        name={[udpFieldName, 'settings', 'noChannelBind']}
        valuePropName="checked"
      >
        <Switch />
      </Form.Item>
    </>
  );
}

// xray-core reads reset as an Int32Range: a plain number or a "min-max" string.
function validateNoiseReset(_: unknown, value: unknown) {
  if (value == null || value === '') return Promise.resolve();
  const bounds = String(value)
    .split('-')
    .map((v) => Number(v.trim()));
  const valid =
    bounds.length <= 2 &&
    bounds.every((v) => Number.isInteger(v) && v >= 0) &&
    bounds[0] <= bounds[bounds.length - 1];
  return valid ? Promise.resolve() : Promise.reject(new Error('seconds, e.g. 0 or 60-120'));
}

// xray-core 26.10.17 (#7124) refuses a noise script beside noise items, so a script replaces the list.
function NoiseItems({
  udpFieldName,
  form,
  absoluteSettingsPath,
}: {
  udpFieldName: number;
  form: FormInstance;
  absoluteSettingsPath: (string | number)[];
}) {
  const uid = useId();
  const script = Form.useWatch([...absoluteSettingsPath, 'script'], form) as string | undefined;
  return (
    <>
      <Form.Item
        label="Reset"
        name={[udpFieldName, 'settings', 'reset']}
        tooltip={NOISE_RESET_HINT}
        rules={[{ validator: validateNoiseReset }]}
      >
        <Input placeholder="0 or 60-120" aria-describedby={`${uid}-reset-hint`} />
      </Form.Item>
      <span id={`${uid}-reset-hint`} hidden>
        {NOISE_RESET_HINT}
      </span>
      <Form.Item
        label="Script"
        name={[udpFieldName, 'settings', 'script']}
        tooltip={NOISE_SCRIPT_HINT}
        normalize={(value: string) => value || undefined}
      >
        <Input allowClear placeholder="noise.lua" aria-describedby={`${uid}-script-hint`} />
      </Form.Item>
      <span id={`${uid}-script-hint`} hidden>
        {NOISE_SCRIPT_HINT}
      </span>
      {!script && (
        <NoiseItemList
          udpFieldName={udpFieldName}
          form={form}
          absoluteSettingsPath={absoluteSettingsPath}
        />
      )}
    </>
  );
}

function NoiseItemList({
  udpFieldName,
  form,
  absoluteSettingsPath,
}: {
  udpFieldName: number;
  form: FormInstance;
  absoluteSettingsPath: (string | number)[];
}) {
  const { t } = useTranslation();
  return (
    <>
      <Form.List name={[udpFieldName, 'settings', 'noise']}>
        {(items, { add, remove }) => (
          <>
            <Form.Item label="Noise">
              <Button
                type="primary"
                size="small"
                icon={<PlusOutlined aria-hidden />}
                aria-label={t('add')}
                onClick={() => add(defaultNoiseItem())}
              />
            </Form.Item>
            {items.map((item, ni) => (
              <div key={item.key}>
                <Divider style={{ margin: 0 }}>
                  Noise {ni + 1}
                  <DeleteOutlined
                    className="danger-icon"
                    role="button"
                    tabIndex={0}
                    aria-label={t('remove')}
                    onClick={() => remove(item.name)}
                    onKeyDown={activateOnKey(() => remove(item.name))}
                  />
                </Divider>
                <ItemEditor
                  fieldName={item.name}
                  form={form}
                  absoluteItemPath={[...absoluteSettingsPath, 'noise', item.name]}
                  showDelay
                  isNoise
                />
              </div>
            ))}
          </>
        )}
      </Form.List>
    </>
  );
}

// xray-core 26.6 header-custom: an item is exactly one of raw bytes, a reused variable
// or a transform ("exactly one item kind must be set"); capture works with any of them.
type ItemKind = 'bytes' | 'reuse' | 'transform';

const ITEM_KIND_OPTIONS: { value: ItemKind; label: string }[] = [
  { value: 'bytes', label: 'Bytes' },
  { value: 'reuse', label: 'Reuse variable' },
  { value: 'transform', label: 'Transform' },
];

function itemKindOf(item: unknown): ItemKind {
  const fields = (item ?? {}) as Record<string, unknown>;
  if (typeof fields.reuse === 'string') return 'reuse';
  if (fields.transform != null) return 'transform';
  return 'bytes';
}

function validateCustomVarName(_: unknown, value: unknown) {
  if (value == null || value === '') return Promise.resolve();
  return /^[A-Za-z_][A-Za-z0-9_]*$/.test(String(value))
    ? Promise.resolve()
    : Promise.reject(new Error('letters, digits and _, not starting with a digit'));
}

// Hands the form only a parsed JSON object, so half-typed text never reaches the config.
function JsonObjectInput({
  id,
  'aria-describedby': ariaDescribedBy,
  value,
  onChange,
  placeholder,
}: {
  id?: string;
  'aria-describedby'?: string;
  value?: Record<string, unknown>;
  onChange?: (next: Record<string, unknown> | undefined) => void;
  placeholder?: string;
}) {
  const [text, setText] = useState(() => (value ? JSON.stringify(value) : ''));
  const [invalid, setInvalid] = useState(false);
  return (
    <>
      <Input.TextArea
        id={id}
        aria-describedby={ariaDescribedBy}
        value={text}
        autoSize={{ minRows: 2, maxRows: 8 }}
        placeholder={placeholder}
        onChange={(e) => {
          const next = e.target.value;
          setText(next);
          if (next.trim() === '') {
            setInvalid(false);
            onChange?.(undefined);
            return;
          }
          try {
            const parsed: unknown = JSON.parse(next);
            const isObject = !!parsed && typeof parsed === 'object' && !Array.isArray(parsed);
            setInvalid(!isObject);
            if (isObject) onChange?.(parsed as Record<string, unknown>);
          } catch {
            setInvalid(true);
          }
        }}
      />
      {invalid && <Typography.Text type="danger">Must be a JSON object</Typography.Text>}
    </>
  );
}

function ItemEditor({
  fieldName,
  form,
  absoluteItemPath,
  showDelay = false,
  isNoise = false,
  allowVariables = false,
}: {
  fieldName: number;
  form: FormInstance;
  absoluteItemPath: (string | number)[];
  showDelay?: boolean;
  isNoise?: boolean;
  allowVariables?: boolean;
}) {
  const { t } = useTranslation();
  const uid = useId();
  const [kind, setKind] = useState<ItemKind>(() =>
    allowVariables ? itemKindOf(form.getFieldValue(absoluteItemPath)) : 'bytes',
  );
  const onKindChange = (next: ItemKind) => {
    setKind(next);
    for (const key of ['type', 'packet', 'rand', 'randRange', 'reuse', 'transform']) {
      form.setFieldValue([...absoluteItemPath, key], undefined);
    }
    if (next === 'bytes') {
      form.setFieldValue([...absoluteItemPath, 'type'], 'array');
      form.setFieldValue([...absoluteItemPath, 'rand'], 0);
    }
  };
  /**
   * Switching to `array` clears the packet instead of emptying it to `[]`:
   * that branch is rand-driven, and xray-core counts even an empty array as a
   * packet, rejecting an item that carries both a packet and a rand. That
   * error fails the whole config, so one such item keeps every inbound offline.
   */
  const onTypeChange = (v: string) => {
    if (v === 'base64') {
      form.setFieldValue([...absoluteItemPath, 'packet'], RandomUtil.randomBase64());
    } else if (v === 'array') {
      form.setFieldValue([...absoluteItemPath, 'rand'], isNoise ? '1-8192' : 0);
      form.setFieldValue([...absoluteItemPath, 'packet'], undefined);
    } else {
      form.setFieldValue([...absoluteItemPath, 'packet'], '');
    }
  };

  return (
    <>
      {allowVariables && (
        <Form.Item label="Kind" htmlFor={`${uid}-kind`}>
          <NativeSelect
            id={`${uid}-kind`}
            value={kind}
            onChange={onKindChange}
            options={ITEM_KIND_OPTIONS}
          />
        </Form.Item>
      )}
      {kind === 'bytes' && (
        <Form.Item
          label="Type"
          name={[fieldName, 'type']}
          getValueProps={(value) => ({ value: value || 'array' })}
        >
          <NativeSelect
            onChange={onTypeChange}
            options={[
              { value: 'array', label: 'Array' },
              { value: 'str', label: 'String' },
              { value: 'hex', label: 'Hex' },
              { value: 'base64', label: 'Base64' },
              // Only the noise mask parses tag expressions (xray-core 26.9.30, #6862).
              ...(isNoise ? [{ value: 'exp', label: 'Expression' }] : []),
            ]}
          />
        </Form.Item>
      )}

      {showDelay && (
        <Form.Item label="Delay (ms)" name={[fieldName, 'delay']}>
          <Input placeholder="10-20" />
        </Form.Item>
      )}

      {kind === 'reuse' && (
        <>
          <Form.Item
            label="Reuse"
            name={[fieldName, 'reuse']}
            tooltip={REUSE_HINT}
            rules={[
              { required: true, message: 'name the captured variable' },
              { validator: validateCustomVarName },
            ]}
          >
            <Input placeholder="variable name" aria-describedby={`${uid}-reuse-hint`} />
          </Form.Item>
          <span id={`${uid}-reuse-hint`} hidden>
            {REUSE_HINT}
          </span>
        </>
      )}
      {kind === 'transform' && (
        <>
          <Form.Item
            label="Transform"
            name={[fieldName, 'transform']}
            tooltip={TRANSFORM_HINT}
            rules={[{ required: true, message: 'enter the transform expression' }]}
          >
            <JsonObjectInput
              aria-describedby={`${uid}-transform-hint`}
              placeholder='{"op": "concat", "args": [{"reuse": "nonce"}]}'
            />
          </Form.Item>
          <span id={`${uid}-transform-hint`} hidden>
            {TRANSFORM_HINT}
          </span>
        </>
      )}

      <Form.Item
        noStyle
        shouldUpdate={(prev, curr) =>
          getDeep(prev, [...absoluteItemPath, 'type']) !==
          getDeep(curr, [...absoluteItemPath, 'type'])
        }
      >
        {({ getFieldValue }) => {
          if (kind !== 'bytes') return null;
          const type = getFieldValue([...absoluteItemPath, 'type']) as string | undefined;
          if (!type || type === 'array') {
            const packet: unknown = getFieldValue([...absoluteItemPath, 'packet']);
            if (Array.isArray(packet) && packet.length > 0) {
              return (
                <Form.Item
                  label="Packet"
                  name={[fieldName, 'packet']}
                  getValueProps={(bytes) => ({ value: JSON.stringify(bytes) })}
                >
                  <Input readOnly />
                </Form.Item>
              );
            }
            return (
              <>
                <Form.Item label="Rand" name={[fieldName, 'rand']}>
                  {isNoise ? <Input placeholder="0 or 1-8192" /> : <InputNumber min={0} />}
                </Form.Item>
                {/* Cleared must become undefined, not '': xray parses an
                    explicit "" as the range 0-0 (all-zero fill bytes), while
                    an omitted randRange falls back to the 0-255 default. */}
                <Form.Item
                  label="Rand Range"
                  name={[fieldName, 'randRange']}
                  normalize={(v) => (v === '' ? undefined : v)}
                  rules={[{ validator: validateRandRange }]}
                >
                  <Input placeholder="0-255" />
                </Form.Item>
              </>
            );
          }
          if (type === 'base64') {
            return (
              <Form.Item label="Packet">
                <Space.Compact block>
                  <Form.Item name={[fieldName, 'packet']} noStyle>
                    <Input
                      aria-label="Packet"
                      placeholder="binary data"
                      style={{ width: 'calc(100% - 32px)' }}
                    />
                  </Form.Item>
                  <Button
                    icon={<ReloadOutlined aria-hidden />}
                    aria-label={t('regenerate')}
                    onClick={() =>
                      form.setFieldValue([...absoluteItemPath, 'packet'], RandomUtil.randomBase64())
                    }
                  />
                </Space.Compact>
              </Form.Item>
            );
          }
          return (
            <Form.Item label="Packet" name={[fieldName, 'packet']}>
              <Input placeholder={type === 'exp' ? '<b 0d0a0d0a><t><rc 20-40>' : 'binary data'} />
            </Form.Item>
          );
        }}
      </Form.Item>

      {allowVariables && (
        <>
          <Form.Item
            label="Capture"
            name={[fieldName, 'capture']}
            tooltip={CAPTURE_HINT}
            normalize={(v) => (v === '' ? undefined : v)}
            rules={[{ validator: validateCustomVarName }]}
          >
            <Input placeholder="variable name" aria-describedby={`${uid}-capture-hint`} />
          </Form.Item>
          <span id={`${uid}-capture-hint`} hidden>
            {CAPTURE_HINT}
          </span>
        </>
      )}
    </>
  );
}

function QuicParamsForm({
  base,
  form,
  showUdpHop,
  negotiatesRate,
  allowForceBrutal,
}: {
  base: (string | number)[];
  form: FormInstance;
  showUdpHop: boolean;
  negotiatesRate: boolean;
  allowForceBrutal: boolean;
}) {
  const uid = useId();
  const congestion = Form.useWatch([...base, 'congestion'], form) as string | undefined;
  const udpHop = Form.useWatch([...base, 'udpHop'], { form, preserve: true }) as
    | Record<string, unknown>
    | undefined;
  const hasUdpHop = udpHop != null;
  const usesBbr = congestion !== 'reno' && congestion !== 'force-brutal';
  // Hysteria negotiates a rate unless reno or bbr is named, and runs BBR when it gets none.
  const usesRate =
    congestion === 'force-brutal' || (negotiatesRate && usesBbr && congestion !== 'bbr');

  return (
    <>
      <Form.Item
        label="Congestion"
        name={[...base, 'congestion']}
        getValueProps={(value) => ({ value: value ?? '' })}
        normalize={(value) => value || undefined}
      >
        <NativeSelect
          options={[
            { value: '', label: 'Auto' },
            { value: 'reno', label: 'Reno' },
            { value: 'bbr', label: 'BBR' },
            // xray-core 26.12.22 (#7564) refuses it on XHTTP, where no rate is negotiated.
            ...(negotiatesRate ? [{ value: 'brutal', label: 'Brutal' }] : []),
            ...(allowForceBrutal ? [{ value: 'force-brutal', label: 'Force Brutal' }] : []),
          ]}
        />
      </Form.Item>
      {usesBbr && (
        <Form.Item label="BBR Profile" name={[...base, 'bbrProfile']}>
          <Select
            allowClear
            placeholder="standard"
            options={[
              { value: 'conservative', label: 'Conservative' },
              { value: 'standard', label: 'Standard' },
              { value: 'aggressive', label: 'Aggressive' },
            ]}
          />
        </Form.Item>
      )}
      <Form.Item label="Debug" name={[...base, 'debug']} valuePropName="checked">
        <Switch />
      </Form.Item>

      {usesRate && (
        <Form.Item label="Brutal Up" name={[...base, 'brutalUp']}>
          <Input placeholder="e.g. 60 mbps" />
        </Form.Item>
      )}
      {/* Hysteria announces it to the other end whatever runs on this one. */}
      {(usesRate || negotiatesRate) && (
        <Form.Item label="Brutal Down" name={[...base, 'brutalDown']}>
          <Input placeholder="e.g. 100 mbps" />
        </Form.Item>
      )}
      {usesRate && (
        <Form.Item
          label="Brutal Disable Loss Comp"
          name={[...base, 'brutalDisableLossCompensation']}
          valuePropName="checked"
        >
          <Switch />
        </Form.Item>
      )}

      {/* Advertised to clients (link mport, JSON-subscription udphop mask); the server
          itself listens on its own port. */}
      {showUdpHop && (
        <>
          <Form.Item htmlFor={`${uid}-udp-hop`} label="UDP Hop" tooltip={UDP_HOP_HINT}>
            <Switch
              id={`${uid}-udp-hop`}
              aria-describedby={`${uid}-udp-hop-hint`}
              checked={hasUdpHop}
              onChange={(v) => {
                form.setFieldValue([...base, 'udpHop'], v ? defaultUdpHop() : undefined);
              }}
            />
            <span id={`${uid}-udp-hop-hint`} hidden>
              {UDP_HOP_HINT}
            </span>
          </Form.Item>
          {hasUdpHop && (
            <>
              <Form.Item label="Hop Ports" name={[...base, 'udpHop', 'ports']}>
                <Input placeholder="e.g. 20000-50000" />
              </Form.Item>
              <Form.Item label="Hop Interval (s)" name={[...base, 'udpHop', 'interval']}>
                <Input placeholder="e.g. 5-10" />
              </Form.Item>
            </>
          )}
        </>
      )}

      <Form.Item label="Max Idle Timeout (s)" name={[...base, 'maxIdleTimeout']}>
        <InputNumber min={4} max={120} />
      </Form.Item>
      <Form.Item label="Keep Alive Period (s)" name={[...base, 'keepAlivePeriod']}>
        <InputNumber min={2} max={60} />
      </Form.Item>
      <Form.Item
        label="Disable Path MTU Dis"
        name={[...base, 'disablePathMTUDiscovery']}
        valuePropName="checked"
      >
        <Switch />
      </Form.Item>
      <Form.Item
        label="Disable Chrome Parrot"
        name={[...base, 'disableChromeParrot']}
        valuePropName="checked"
      >
        <Switch />
      </Form.Item>
      <Form.Item label="Disable GSO" name={[...base, 'disableGSO']} valuePropName="checked">
        <Switch />
      </Form.Item>
      <Form.Item
        label="Disable Stateless Reset"
        name={[...base, 'disableStatelessReset']}
        valuePropName="checked"
      >
        <Switch />
      </Form.Item>

      <Form.Item label="Max Incoming Streams" name={[...base, 'maxIncomingStreams']}>
        <InputNumber min={8} placeholder="1024 = default" />
      </Form.Item>
      <Form.Item label="Init Stream Window" name={[...base, 'initStreamReceiveWindow']}>
        <InputNumber min={16384} placeholder="8388608 = default" />
      </Form.Item>
      <Form.Item label="Max Stream Window" name={[...base, 'maxStreamReceiveWindow']}>
        <InputNumber min={16384} placeholder="8388608 = default" />
      </Form.Item>
      <Form.Item label="Init Conn Window" name={[...base, 'initConnectionReceiveWindow']}>
        <InputNumber min={16384} placeholder="20971520 = default" />
      </Form.Item>
      <Form.Item label="Max Conn Window" name={[...base, 'maxConnectionReceiveWindow']}>
        <InputNumber min={16384} placeholder="20971520 = default" />
      </Form.Item>
    </>
  );
}
