import { upgradeLegacyUdpHop } from './udphop-mask';

// The `fm` parameter of the peer links the panel builds itself. Mirrors clientFinalMask,
// endpointFinalMask and marshalFinalMask in internal/sub; the share-link fixtures hold both to it.

type Raw = Record<string, unknown>;

const LAYERS = ['tcp', 'udp'] as const;
type Layer = (typeof LAYERS)[number];

const LINK_MASK_TYPES: Record<Layer, ReadonlySet<string>> = {
  tcp: new Set(['header-custom', 'fragment', 'sudoku', 'xmc', 'proxy-protocol']),
  udp: new Set([
    'salamander',
    'mkcp-legacy',
    'xdns',
    'xicmp',
    'noise',
    'header-custom',
    'realm',
    'udphop',
    'sudoku',
    'turn',
  ]),
};

function asRaw(value: unknown): Raw | undefined {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
    ? (value as Raw)
    : undefined;
}

function masksOf(finalmask: Raw, layer: Layer): unknown[] {
  const masks = finalmask[layer];
  return Array.isArray(masks) ? masks : [];
}

function lowerType(mask: unknown): string {
  const type = asRaw(mask)?.type;
  return typeof type === 'string' ? type.toLowerCase() : '';
}

function omit(source: Raw, key: string): Raw {
  const { [key]: _dropped, ...rest } = source;
  return rest;
}

// The listener's player whitelist names every other player, so no client gets it.
function withoutXmcAllowList(mask: unknown): unknown {
  const settings = asRaw(asRaw(mask)?.settings);
  const yggdrasil = asRaw(settings?.yggdrasil);
  if (lowerType(mask) !== 'xmc' || !yggdrasil) return mask;
  return {
    ...asRaw(mask),
    settings: { ...settings, yggdrasil: omit(yggdrasil, 'allow') },
  };
}

function withoutServerOnlyMasks(finalmask: Raw): Raw {
  const next = { ...finalmask };
  for (const layer of LAYERS) {
    next[layer] = masksOf(finalmask, layer)
      .filter((mask) => !['filter', 'proxy-protocol'].includes(lowerType(mask)))
      .map(withoutXmcAllowList);
  }
  return next;
}

function isBrutalRate(value: unknown): boolean {
  return typeof value === 'string' && Number(/^[\d.]*/.exec(value.trim())?.[0]) > 0;
}

// Each end sends at its brutalUp, so what the listener uploads is what its client downloads.
function dialerQuicParams(listener: Raw): Raw {
  const dialer: Raw = {};
  let congestionKey = '';
  for (const [key, value] of Object.entries(listener)) {
    const name = key.toLowerCase();
    if (name === 'brutalup') dialer.brutalDown = value;
    else if (name === 'brutaldown') dialer.brutalUp = value;
    else dialer[key] = value;
    if (name === 'congestion') congestionKey = key;
  }
  const forced = String(dialer[congestionKey] ?? '').toLowerCase() === 'force-brutal';
  // The core refuses a client that forces a rate it does not name.
  return forced && !isBrutalRate(dialer.brutalUp) ? omit(dialer, congestionKey) : dialer;
}

function lastRange(value: unknown): string | undefined {
  const last: unknown = Array.isArray(value) ? value.at(-1) : undefined;
  return typeof last === 'string' && last.trim() !== '' ? last : undefined;
}

// Cores before the lengths/delays lists read only the singular fields.
function withLegacyFragmentRanges(mask: Raw): Raw {
  const settings = asRaw(mask.settings);
  if (mask.type !== 'fragment' || !settings) return mask;
  const length = 'length' in settings ? undefined : lastRange(settings.lengths);
  const delay = 'delay' in settings ? undefined : lastRange(settings.delays);
  return {
    ...mask,
    settings: {
      ...settings,
      ...(length === undefined ? {} : { length }),
      ...(delay === undefined ? {} : { delay }),
    },
  };
}

function linkMasks(finalmask: Raw, layer: Layer): Raw[] {
  return masksOf(finalmask, layer).flatMap((entry) => {
    const mask = asRaw(entry);
    if (typeof mask?.type !== 'string' || !LINK_MASK_TYPES[layer].has(mask.type)) return [];
    const settings = asRaw(mask.settings);
    const hasSettings = settings !== undefined && Object.keys(settings).length > 0;
    return [
      withLegacyFragmentRanges(hasSettings ? { type: mask.type, settings } : { type: mask.type }),
    ];
  });
}

// The core takes one socket-dialing mask, last in the list; xicmp and turn outrank a hop range. The
// two together stay for the core to refuse: dropping the relay would send the traffic out directly.
function withSocketMaskLast(udp: unknown[]): unknown[] {
  const lastOf = (type: string) => udp.filter((mask) => lowerType(mask) === type).at(-1);
  const [xicmp, turn] = [lastOf('xicmp'), lastOf('turn')];
  const socketMask = xicmp ?? turn ?? lastOf('udphop');
  if (socketMask === undefined || (xicmp && turn)) return udp;
  return [
    ...udp.filter((mask) => !['xicmp', 'turn', 'udphop'].includes(lowerType(mask))),
    socketMask,
  ];
}

function hasContent(value: unknown): boolean {
  if (value == null) return false;
  if (typeof value === 'string') return value.length > 0;
  if (typeof value === 'object') return Object.values(value).some(hasContent);
  return true;
}

function linkFinalMask(finalmask: Raw): Raw | undefined {
  const known: Raw = {};
  for (const layer of LAYERS) {
    const masks = linkMasks(finalmask, layer);
    if (masks.length > 0) known[layer] = masks;
  }
  const quicParams = asRaw(finalmask.quicParams);
  if (quicParams && Object.keys(quicParams).length > 0) known.quicParams = quicParams;

  const { next } = upgradeLegacyUdpHop(known);
  const udp = withSocketMaskLast(masksOf(next, 'udp'));
  const link = udp.length > 0 ? { ...next, udp } : next;
  return hasContent(link) ? link : undefined;
}

function withoutInsecureTls(parent: Raw): Raw {
  const tlsConfig = asRaw(parent.tlsConfig);
  return tlsConfig?.allowInsecure === true
    ? { ...parent, tlsConfig: omit(tlsConfig, 'allowInsecure') }
    : parent;
}

function withoutBrutalResolver(resolver: Raw): Raw {
  const quicConfig = asRaw(resolver.quicConfig);
  return String(quicConfig?.congestion).toLowerCase() === 'brutal'
    ? { ...resolver, quicConfig: { ...quicConfig, congestion: 'bbr' } }
    : resolver;
}

// Mirrors streamcompat's replaceMaskValues: values of a Host's masks the core refuses to load.
function withoutRefusedValues(entry: unknown): unknown {
  const mask = asRaw(entry);
  const settings = asRaw(mask?.settings);
  if (!settings) return entry;
  switch (lowerType(mask)) {
    case 'realm':
      return { ...mask, settings: withoutInsecureTls(settings) };
    case 'xdns': {
      if (!Array.isArray(settings.resolvers)) return entry;
      const resolvers = settings.resolvers.map((resolver: unknown) => {
        const raw = asRaw(resolver);
        return raw ? withoutInsecureTls(withoutBrutalResolver(raw)) : resolver;
      });
      return { ...mask, settings: { ...settings, resolvers } };
    }
    default:
      return entry;
  }
}

function parseHostFinalMask(text: string | undefined): Raw | undefined {
  if (!text) return undefined;
  try {
    return asRaw(JSON.parse(text));
  } catch {
    return undefined;
  }
}

// Masks of a Host add up; its QUIC params, like its other fields, replace the inbound's.
function mergeHostFinalMask(own: Raw, hostMask: Raw): Raw {
  const host = upgradeLegacyUdpHop(hostMask).next;
  const quicParams = asRaw(host.quicParams);
  return {
    tcp: [...masksOf(own, 'tcp'), ...masksOf(host, 'tcp')],
    udp: [...masksOf(own, 'udp'), ...masksOf(host, 'udp')].map(withoutRefusedValues),
    quicParams: quicParams && Object.keys(quicParams).length > 0 ? quicParams : own.quicParams,
  };
}

/** The `fm` value of one endpoint's link, or '' when neither mask holds anything to share. */
export function clientFinalMaskParam(inboundMask: unknown, hostMask?: string): string {
  const stored = asRaw(inboundMask) ?? {};
  const quicParams = asRaw(stored.quicParams);
  const own = linkFinalMask({
    ...withoutServerOnlyMasks(stored),
    quicParams: quicParams && dialerQuicParams(quicParams),
  });
  const host = parseHostFinalMask(hostMask);
  const link = host ? linkFinalMask(mergeHostFinalMask(own ?? {}, host)) : own;
  return link ? JSON.stringify(link) : '';
}
