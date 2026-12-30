import { describe, it, expect, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import { keys } from '@/api/queryKeys';
import ClientFormModal from '@/pages/clients/ClientFormModal';
import type { ClientRecord, ExternalLink, InboundOption } from '@/hooks/useClients';
import { RandomUtil } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

const INBOUND = {
  id: 4,
  port: 10443,
  protocol: 'vless',
  tag: 'in-10443-tcp',
  tlsFlowCapable: true,
  enable: true,
} as InboundOption;

const SOURCE = {
  email: 'alice',
  flow: 'xtls-rprx-vision',
  uuid: '11111111-1111-1111-1111-111111111111',
  subId: 'subid-alice',
  password: 'secret-pass',
  auth: 'source-auth',
  tgId: 424242,
  totalGB: 11_505_016_832,
  expiryTime: 946684800000,
  limitIp: 3,
  limitHwid: 4,
  reset: 7,
  resetDay: 4,
  resetWeekday: 2,
  resetMax: 2,
  trafficReset: 'monthly',
  trafficResetDay: 6,
  traffic: { up: 100, down: 200 },
  group: 'team-a',
  comment: 'office',
  enable: false,
  clientHostRuleIds: [21, 999, 21, 0, -2, 1.5],
  reverse: { tag: 'source-reverse' },
} as unknown as ClientRecord;

const EXTERNAL_LINKS = [
  { kind: 'subscription', value: 'https://example.test/customer-token' },
] as ExternalLink[];

function renderClone(
  source = SOURCE,
  inbounds = [INBOUND],
  hostRules: { id: number; inboundId: number; isDisabled?: boolean }[] = [],
) {
  const queryClient = makeTestQueryClient();
  queryClient.setQueryDefaults(keys.hosts.raw(), { staleTime: Infinity });
  queryClient.setQueryData(keys.hosts.raw(), hostRules);
  const save = vi.fn().mockResolvedValue({ success: true });
  renderWithProviders(
    <ClientFormModal
      open
      mode="add"
      client={null}
      cloneOf={source}
      inbounds={inbounds}
      attachedIds={inbounds.map((inbound) => inbound.id)}
      attachedExternalLinks={EXTERNAL_LINKS}
      tunnelAllowedIPs={{ 4: '10.0.0.2/32' }}
      save={save}
      onOpenChange={() => {}}
    />,
    { queryClient },
  );
  return save;
}

async function createClone(save: ReturnType<typeof renderClone>) {
  fireEvent.click(await screen.findByRole('button', { name: 'Create' }));
  await waitFor(() => expect(save).toHaveBeenCalledOnce());
  const [payload, meta] = save.mock.calls[0] as [
    { client: Record<string, unknown>; inboundIds: number[] },
    { isEdit: boolean; externalLinks: ExternalLink[] },
  ];
  expect(meta.isEdit).toBe(false);
  expect(meta.externalLinks).toEqual([]);
  return payload;
}

describe('ClientFormModal clone', () => {
  it('preserves exact quota, absolute expiry, disabled state, and host bindings with fresh identity', async () => {
    const save = renderClone(SOURCE, [INBOUND], [{ id: 21, inboundId: 4, isDisabled: true }]);
    const payload = await createClone(save);

    expect(payload.inboundIds).toEqual([4]);
    expect(payload.client).toMatchObject({
      flow: 'xtls-rprx-vision',
      totalGB: SOURCE.totalGB,
      expiryTime: SOURCE.expiryTime,
      limitIp: 3,
      limitHwid: 4,
      reset: 7,
      resetDay: 4,
      resetWeekday: 2,
      resetMax: 2,
      trafficReset: 'monthly',
      trafficResetDay: 6,
      group: 'team-a',
      comment: 'office',
      enable: false,
      clientHostRuleIds: [21, 999],
      tgId: 0,
      reverse: null,
    });
    expect(payload.client).not.toHaveProperty('traffic');
    for (const key of ['email', 'uuid', 'subId', 'password', 'auth'] as const) {
      expect(payload.client[key]).toEqual(expect.any(String));
      expect(payload.client[key]).not.toBe('');
      expect(payload.client[key]).not.toBe(SOURCE[key]);
    }
  });

  it.each([-21_600_000, -12_345_679])(
    'keeps a fractional delayed-start expiry of %i ms when cloned',
    async (expiryTime) => {
      const save = renderClone({ ...SOURCE, expiryTime });
      const payload = await createClone(save);
      expect(payload.client.expiryTime).toBe(expiryTime);
    },
  );

  it('converts an edited quota and prunes only bindings for an explicitly removed inbound', async () => {
    const secondary = { ...INBOUND, id: 5, tag: 'removed-inbound' };
    const save = renderClone(
      { ...SOURCE, clientHostRuleIds: [21, 22, 999], expiryTime: -14 * 86400000 },
      [INBOUND, secondary],
      [
        { id: 21, inboundId: 4, isDisabled: true },
        { id: 22, inboundId: 5 },
      ],
    );
    fireEvent.change(await screen.findByRole('spinbutton', { name: 'Traffic Limit (GB)' }), {
      target: { value: '20' },
    });
    fireEvent.click(screen.getByRole('button', { name: /remove.*removed-inbound/i }));

    expect(await createClone(save)).toMatchObject({
      inboundIds: [4],
      client: { totalGB: 20 * 1024 ** 3, expiryTime: -14 * 86400000, clientHostRuleIds: [21, 999] },
    });
  });

  it.each([
    { protocol: 'wireguard', keepAlive: 0 },
    { protocol: 'amneziawg', keepAlive: '15-30' },
  ])(
    'generates fresh $protocol keys and transfers only tunnel policy',
    async ({ protocol, keepAlive }) => {
      const source = {
        ...SOURCE,
        keepAlive,
        wgDeviceLimit: 3,
        privateKey: 'source-private',
        publicKey: 'source-public',
        preSharedKey: 'source-psk',
        allowedIPs: '10.0.0.2/32',
        forwardedPorts: '8080',
        wireguardDevices: [{}, {}, {}],
      };
      const save = renderClone(source, [{ ...INBOUND, protocol, tlsFlowCapable: false }]);
      const { client } = await createClone(save);
      expect(client.keepAlive).toBe(keepAlive);
      expect(client.privateKey).toMatch(/^[a-zA-Z0-9+/]{43}=$/);
      expect(client.publicKey).toMatch(/^[a-zA-Z0-9+/]{43}=$/);
      expect(client.privateKey).not.toBe(source.privateKey);
      expect(client.publicKey).not.toBe(source.publicKey);
      expect(client).not.toHaveProperty('preSharedKey');
      expect(client).not.toHaveProperty('allowedIPs');
      expect(client).not.toHaveProperty('allowedIPsByInbound');
      expect(client).not.toHaveProperty('wireguardDevices');
      if (protocol === 'wireguard') expect(client.wgDeviceLimit).toBe(3);
      else expect(client.forwardedPorts).toBe('');
    },
  );

  it('preserves a valid MTProto ad tag while generating a new secret', async () => {
    const source = { ...SOURCE, secret: 'dd' + 'a'.repeat(32), adTag: 'b'.repeat(32) };
    const save = renderClone(source, [{ ...INBOUND, protocol: 'mtproto', tlsFlowCapable: false }]);
    const { client } = await createClone(save);
    expect(client.adTag).toBe(source.adTag);
    expect(client.secret).toMatch(/^[0-9a-f]+$/i);
    expect(client.secret).not.toBe(source.secret);
  });

  it('generates a new password in the Shadowsocks 2022 format', async () => {
    const ssMethod = '2022-blake3-aes-256-gcm';
    const source = { ...SOURCE, password: 'A'.repeat(43) + '=' };
    const save = renderClone(source, [
      { ...INBOUND, protocol: 'shadowsocks', ssMethod, tlsFlowCapable: false },
    ]);
    const { client } = await createClone(save);
    expect(RandomUtil.isShadowsocks2022Password(String(client.password), ssMethod)).toBe(true);
    expect(client.password).not.toBe(source.password);
  });
});
