import { z } from 'zod';

import { ClientFormSchema } from '@/schemas/client';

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
  allowedIPs: z
    .array(
      z
        .string()
        .refine(
          (value) => ipv4.safeParse(value.replace(/\/32$/, '')).success,
          'pages.inbounds.tsubasa.fixedAddress',
        ),
    )
    .length(1, 'pages.inbounds.tsubasa.fixedAddress'),
  enable: z.boolean(),
  expiryTime: z.number().int().min(0, 'pages.inbounds.tsubasa.limits').default(0),
});
export type TsubasaClient = z.infer<typeof TsubasaClientSchema>;

export const TsubasaInboundSettingsSchema = z
  .object({
    tunnelAddress: z.string().refine(tunnelSubnet, 'pages.inbounds.tsubasa.tunnelAddress'),
    clients: z.array(TsubasaClientSchema).max(64),
  })
  .superRefine(({ tunnelAddress, clients }, ctx) => {
    const subnet = tunnelSubnet(tunnelAddress);
    if (!subnet) return;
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
      emails.add(client.email);
      passwords.add(client.password);
      addresses.add(address);
    });
  });
export type TsubasaInboundSettings = z.infer<typeof TsubasaInboundSettingsSchema>;
