import { z } from 'zod';

import { ClientFormSchema } from '@/schemas/client';
import { formatIPv6, parseIPv6 } from '@/lib/hosts/host-cidr';

const ipv4 = z.ipv4();

function ipv4Integer(address: string): number {
  return address.split('.').reduce((result, octet) => result * 256 + Number(octet), 0);
}

function tunnelSubnet(value: string) {
  const [host, prefix, ...extra] = value.split('/');
  if (extra.length || !ipv4.safeParse(host).success || !/^(1[6-9]|2[0-9]|30)$/.test(prefix))
    return null;
  if (!/^(10\.|172\.(1[6-9]|2\d|3[01])\.|192\.168\.)/.test(host)) return null;

  // The widest supported prefix is /16, so every address stays inside the private range.
  const block = 2 ** (32 - Number(prefix));
  const server = ipv4Integer(host);
  const network = Math.floor(server / block) * block;
  const broadcast = network + block - 1;
  if (server === network || server === broadcast) return null;
  return { network, broadcast, server };
}

const ipv6 = z.ipv6();

function strictIPv6(value: string): bigint | null {
  // The shared helper also accepts bracketed/trimmed addresses; the wire format does not.
  if (value !== value.trim() || !ipv6.safeParse(value).success) return null;
  return parseIPv6(value);
}

function tunnelSubnetV6(value: string) {
  const [host, prefix, ...extra] = value.split('/');
  if (extra.length || prefix !== '64') return null;
  const server = strictIPv6(host);
  if (server === null || server >> 120n !== 0xfdn) return null;
  const network = (server >> 64n) << 64n;
  if (server === network) return null;
  return { network, server };
}

export const TsubasaFixedV4Schema = z
  .string()
  .refine(
    (value) => ipv4.safeParse(value.replace(/\/32$/, '')).success,
    'pages.inbounds.tsubasa.fixedAddress',
  );

export const TsubasaFixedV6Schema = z
  .string()
  .refine(
    (value) => strictIPv6(value.replace(/\/128$/, '')) !== null,
    'pages.inbounds.tsubasa.fixedAddressV6',
  );

const allowedIPsSchema = z.preprocess(
  (value) =>
    Array.isArray(value) && value.length === 2 && value[1] === '' ? value.slice(0, 1) : value,
  z
    .array(z.string())
    .min(1, 'pages.inbounds.tsubasa.fixedAddress')
    .max(2, 'pages.inbounds.tsubasa.fixedAddressV6')
    .superRefine((addresses, ctx) => {
      if (!TsubasaFixedV4Schema.safeParse(addresses[0]).success)
        ctx.addIssue({ code: 'custom', path: [0], message: 'pages.inbounds.tsubasa.fixedAddress' });
      if (addresses.length === 2 && !TsubasaFixedV6Schema.safeParse(addresses[1]).success)
        ctx.addIssue({
          code: 'custom',
          path: [1],
          message: 'pages.inbounds.tsubasa.fixedAddressV6',
        });
    })
    .transform((addresses) => {
      if (addresses.length === 1) return addresses;
      const address = strictIPv6(addresses[1].replace(/\/128$/, ''));
      return address === null ? addresses : [addresses[0], formatIPv6(address)];
    }),
);

const tunnelAddressV6Schema = z.preprocess(
  (value) => (value === '' || value === null ? undefined : value),
  z
    .string()
    .refine(tunnelSubnetV6, 'pages.inbounds.tsubasa.tunnelAddressV6')
    .transform((value) => {
      const subnet = tunnelSubnetV6(value);
      return subnet ? `${formatIPv6(subnet.server)}/64` : value;
    })
    .optional(),
);
export const TsubasaClientSchema = z.object({
  email: ClientFormSchema.shape.email,
  password: z
    .string()
    .refine(
      (value) =>
        new TextEncoder().encode(value).length >= 16 &&
        /^[\p{L}\p{M}\p{N}\p{P}\p{S} ]+$/u.test(value),
      'pages.inbounds.tsubasa.password',
    ),
  allowedIPs: allowedIPsSchema,
  enable: z.boolean(),
  expiryTime: z.number().int().min(0, 'pages.inbounds.tsubasa.limits').default(0),
});
export type TsubasaClient = z.infer<typeof TsubasaClientSchema>;

const optionalCleared = <T extends z.ZodType>(schema: T) =>
  z.preprocess((value) => (value === null ? undefined : value), schema.optional());

export const TSUBASA_SERVER_LIMITS = {
  maxRateMbps: [1, 100000],
  connWindowMiB: [1, 256],
  mtu: [1280, 1452],
  idleSeconds: [1, 86400],
} as const;

const optionalServerInt = (key: keyof typeof TSUBASA_SERVER_LIMITS) => {
  const [min, max] = TSUBASA_SERVER_LIMITS[key];
  return optionalCleared(z.number().int().min(min).max(max));
};

export function validTsubasaPortRange(start: number, end: number | undefined): boolean {
  return (
    end === undefined ||
    (Number.isInteger(start) &&
      Number.isInteger(end) &&
      start >= 1 &&
      end >= start &&
      end <= 65535 &&
      end - start < 32)
  );
}

export const TsubasaServerSettingsSchema = z.strictObject({
  portEnd: optionalCleared(z.number().int().min(1).max(65535)),
  transport: optionalCleared(z.enum(['udp', 'faketcp', 'auto'])).transform((value) =>
    value === 'udp' ? undefined : value,
  ),
  maxRateMbps: optionalServerInt('maxRateMbps'),
  connWindowMiB: optionalServerInt('connWindowMiB'),
  tailRepair: optionalCleared(z.boolean()),
  mtu: optionalServerInt('mtu'),
  idleSeconds: optionalServerInt('idleSeconds'),
  reorder: optionalCleared(z.boolean()),
});

const OptionalServerSettingsSchema = TsubasaServerSettingsSchema.optional().transform((server) =>
  server && Object.values(server).some((value) => value !== undefined) ? server : undefined,
);
const forbiddenFallbackPrefixes: readonly [string, number][] = [
  ['0.0.0.0', 8],
  ['10.0.0.0', 8],
  ['100.64.0.0', 10],
  ['127.0.0.0', 8],
  ['169.254.0.0', 16],
  ['172.16.0.0', 12],
  ['192.0.0.0', 24],
  ['192.0.2.0', 24],
  ['192.31.196.0', 24],
  ['192.52.193.0', 24],
  ['192.88.99.0', 24],
  ['192.168.0.0', 16],
  ['192.175.48.0', 24],
  ['198.18.0.0', 15],
  ['198.51.100.0', 24],
  ['203.0.113.0', 24],
  ['224.0.0.0', 4],
  ['240.0.0.0', 4],
];

function publicFallbackIPv4(value: string): boolean {
  if (!ipv4.safeParse(value).success) return false;
  const address = ipv4Integer(value);
  return !forbiddenFallbackPrefixes.some(([prefix, bits]) => {
    const size = 2 ** (32 - bits);
    return Math.floor(address / size) === Math.floor(ipv4Integer(prefix) / size);
  });
}

const optionalLinkString = (schema: z.ZodString) =>
  z.preprocess((value) => (value === '' || value === null ? undefined : value), schema.optional());

export const TsubasaLinkSettingsSchema = z.strictObject({
  mode: z.preprocess(
    (value) => (value === '' || value === null ? undefined : value),
    z.enum(['obfs', 'quic']).optional(),
  ),
  hostname: optionalLinkString(
    z
      .string()
      .refine(
        (value) =>
          value.length <= 253 &&
          value.includes('.') &&
          !ipv4.safeParse(value).success &&
          /[a-z]/i.test(value.split('.').at(-1) ?? '') &&
          ![
            'localhost',
            'local',
            'internal',
            'home',
            'lan',
            'test',
            'invalid',
            'example',
            'onion',
            'arpa',
          ].includes(value.split('.').at(-1)?.toLowerCase() ?? '') &&
          value
            .split('.')
            .every((label) => /^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$/.test(label)),
        'pages.inbounds.tsubasa.hostname',
      ),
  ),
  fallbackIPv4: optionalLinkString(
    z.string().refine(publicFallbackIPv4, 'pages.inbounds.tsubasa.fallbackIPv4'),
  ),
});

const OptionalLinkSettingsSchema = TsubasaLinkSettingsSchema.optional()
  .superRefine((link, ctx) => {
    if (link?.mode === 'quic') {
      if (!link.hostname)
        ctx.addIssue({
          code: 'custom',
          path: ['hostname'],
          message: 'pages.inbounds.tsubasa.hostname',
        });
      if (!link.fallbackIPv4)
        ctx.addIssue({
          code: 'custom',
          path: ['fallbackIPv4'],
          message: 'pages.inbounds.tsubasa.fallbackIPv4',
        });
    } else if (link?.hostname || link?.fallbackIPv4) {
      ctx.addIssue({
        code: 'custom',
        path: ['mode'],
        message: 'pages.inbounds.tsubasa.quicRequired',
      });
    }
  })
  .transform((link) => (link?.mode === 'quic' ? link : undefined));
export const TsubasaInboundSettingsSchema = z
  .object({
    tunnelAddress: z.string().refine(tunnelSubnet, 'pages.inbounds.tsubasa.tunnelAddress'),
    tunnelAddressV6: tunnelAddressV6Schema,
    clients: z.array(TsubasaClientSchema).max(64),
    server: OptionalServerSettingsSchema,
    link: OptionalLinkSettingsSchema,
  })
  .superRefine(({ tunnelAddress, tunnelAddressV6, clients, server, link }, ctx) => {
    if (server?.transport === 'faketcp' && link?.mode === 'quic') {
      ctx.addIssue({
        code: 'custom',
        path: ['link', 'mode'],
        message: 'pages.inbounds.tsubasa.quicIncompatible',
      });
    }
    const subnet = tunnelSubnet(tunnelAddress);
    if (!subnet) return;
    const subnetV6 = tunnelAddressV6 ? tunnelSubnetV6(tunnelAddressV6) : null;
    const addressesV6 = new Set<bigint>();
    const emails = new Set<string>();
    const addresses = new Set<number>();
    const passwords = new Set<string>();
    clients.forEach((client, index) => {
      const address = ipv4Integer((client.allowedIPs[0] ?? '').replace(/\/32$/, ''));
      if (emails.has(client.email))
        ctx.addIssue({
          code: 'custom',
          path: ['clients', index, 'email'],
          message: 'pages.inbounds.tsubasa.duplicateEmail',
        });
      if (passwords.has(client.password))
        ctx.addIssue({
          code: 'custom',
          path: ['clients', index, 'password'],
          message: 'pages.inbounds.tsubasa.password',
        });
      if (
        address <= subnet.network ||
        address >= subnet.broadcast ||
        subnet.server === address ||
        addresses.has(address)
      ) {
        ctx.addIssue({
          code: 'custom',
          path: ['clients', index, 'allowedIPs', 0],
          message: 'pages.inbounds.tsubasa.fixedAddress',
        });
      }
      // All stored peers participate, even disabled/expired peers; a hidden collision must not
      // become active merely because a peer is re-enabled later.
      const addressV6 = client.allowedIPs[1] ? strictIPv6(client.allowedIPs[1]) : null;
      if (subnetV6) {
        if (
          addressV6 === null ||
          (addressV6 >> 64n) << 64n !== subnetV6.network ||
          addressV6 === subnetV6.network ||
          addressV6 === subnetV6.server ||
          addressesV6.has(addressV6)
        ) {
          ctx.addIssue({
            code: 'custom',
            path: ['clients', index, 'allowedIPs', 1],
            message: 'pages.inbounds.tsubasa.fixedAddressV6',
          });
        } else {
          addressesV6.add(addressV6);
        }
      } else if (client.allowedIPs.length > 1) {
        ctx.addIssue({
          code: 'custom',
          path: ['clients', index, 'allowedIPs', 1],
          message: 'pages.inbounds.tsubasa.ipv6Required',
        });
      }
      emails.add(client.email);
      passwords.add(client.password);
      addresses.add(address);
    });
  });
export type TsubasaInboundSettings = z.infer<typeof TsubasaInboundSettingsSchema>;
