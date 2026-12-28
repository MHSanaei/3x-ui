import { describe, expect, it, vi } from 'vitest';
import '@testing-library/jest-dom/vitest';
import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ConfigProvider } from 'antd';
import InboundFormModal from '@/pages/inbounds/form/InboundFormModal';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil } from '@/utils';
import {
  TSUBASA_SERVER_LIMITS,
  TsubasaInboundSettingsSchema,
} from '@/schemas/protocols/inbound/tsubasa';
import { createDefaultInboundSettings } from '@/lib/xray/inbound-defaults';
import { formValuesToWirePayload, rawInboundToFormValues } from '@/lib/xray/inbound-form-adapter';
import { InboundFormSchema } from '@/schemas/forms/inbound-form';
import { buildRowActionsMenu } from '@/pages/inbounds/list/RowActions';
import { parseLinkParts } from '@/lib/xray/link-label';
import { composeInboundTag } from '@/lib/xray/inbound-tag';
import { inboundPortLabel, tsubasaTransportLabel } from '@/pages/inbounds/list/helpers';
import { renderWithProviders } from './test-utils';
const client = {
  email: 'alice',
  password: 'test-password-1234',
  allowedIPs: ['10.253.0.2/32'],
  enable: false,
  expiryTime: 1_800_000_000_000,
};
const settings = { tunnelAddress: '10.253.0.1/24', clients: [client] };
describe('Tsubasa inbound', () => {
  it('requires a usable private IPv4 tunnel and unique peer addresses/passwords', () => {
    expect(TsubasaInboundSettingsSchema.parse(createDefaultInboundSettings('tsubasa'))).toEqual({
      tunnelAddress: '10.253.0.1/24',
      clients: [],
    });
    expect(TsubasaInboundSettingsSchema.parse(settings)).toEqual(settings);
    for (const tunnelAddress of ['8.8.8.1/24', '10.253.0.0/24', '10.253.0.1/32'])
      expect(TsubasaInboundSettingsSchema.safeParse({ ...settings, tunnelAddress }).success).toBe(
        false,
      );
    for (const allowedIPs of [
      ['10.253.0.1/32'],
      ['10.253.1.2'],
      ['10.253.0.2/24'],
      ['10.253.0.2', '10.253.0.3'],
    ])
      expect(
        TsubasaInboundSettingsSchema.safeParse({
          ...settings,
          clients: [{ ...client, allowedIPs }],
        }).success,
      ).toBe(false);
    expect(
      TsubasaInboundSettingsSchema.safeParse({
        ...settings,
        clients: [client, { ...client, email: 'other' }],
      }).success,
    ).toBe(false);
  });
  it('keeps the roster on wire and clears Xray-only settings', () => {
    const row = rawInboundToFormValues({
      protocol: 'tsubasa',
      port: 15300,
      listen: '0.0.0.0',
      settings,
    });
    const wire = formValuesToWirePayload(InboundFormSchema.parse(row));
    expect(JSON.parse(wire.settings)).toEqual(settings);
    expect(wire.enable).toBe(false);
    expect(wire).not.toHaveProperty('tsubasaRevision');
    expect(wire.streamSettings).toBe('');
    expect(wire.sniffing).toBe('');
    expect(composeInboundTag({ protocol: 'tsubasa', port: 15300, nodeId: null })).toBe(
      'in-15300-udp',
    );
  });
  it('rejects duplicate credentials or fixed addresses and unsupported settings', () => {
    const secondClient = {
      ...client,
      email: 'bob',
      password: 'test-password-5678',
      allowedIPs: ['10.253.0.3'],
    };
    const pair = (overrides: Partial<typeof client>) =>
      TsubasaInboundSettingsSchema.safeParse({
        ...settings,
        clients: [client, { ...secondClient, ...overrides }],
      }).success;
    expect(pair({})).toBe(true);
    expect(pair({ email: ' alice ' })).toBe(false);
    expect(pair({ password: client.password })).toBe(false);
    expect(pair({ password: 'short' })).toBe(false);
    expect(pair({ password: 'printable-password\n' })).toBe(false);
    expect(pair({ allowedIPs: ['10.253.0.2'] })).toBe(false);
    expect(pair({ allowedIPs: ['10.253.0.255'] })).toBe(false);
    expect(pair({ expiryTime: -1 })).toBe(false);
    const row = rawInboundToFormValues({ protocol: 'tsubasa', port: 15300, settings });
    for (const overrides of [
      { nodeId: 42 },
      { expiryTime: -1 },
      { trafficReset: 'daily' },
      { port: 0 },
      { listen: '@socket' },
    ]) {
      expect(InboundFormSchema.safeParse({ ...row, ...overrides }).success).toBe(false);
    }
  });
  it('offers backend exports and targeted reset without clone, move or attach controls', () => {
    const record = new DBInbound({ protocol: 'tsubasa', id: 41 });
    const menu = buildRowActionsMenu({
      record,
      hasClients: true,
      canMove: true,
      subEnable: true,
      t: (key) => key,
    });
    expect(menu?.map((item) => item?.key).filter(Boolean)).toEqual([
      'export',
      'subs',
      'clipboard',
      'resetTraffic',
      'delete',
    ]);
    const link =
      'tsubasa://test-password-1234@example.test:15300?ip=10.253.0.2%2F24&obfs=tls#Lab-alice';
    expect(parseLinkParts(link)).toEqual({
      protocol: 'Tsubasa',
      network: 'UDP',
      security: '',
      port: '15300',
      remark: 'Lab-alice',
    });
  });
  it.each([
    { available: false, existing: false },
    { available: true, existing: true },
  ])(
    'offers no new Tsubasa inbound when unavailable or already configured (%o)',
    ({ available, existing }) => {
      renderWithProviders(
        <InboundFormModal
          open
          mode="add"
          dbInbound={null}
          dbInbounds={existing ? [new DBInbound({ protocol: 'tsubasa' })] : []}
          tsubasaAvailable={available}
          onClose={() => {}}
          onSaved={() => {}}
        />,
      );
      expect(screen.queryByRole('option', { name: 'tsubasa' })).toBeNull();
    },
  );
  it('saves a disabled local inbound with distinct client credentials and no Xray settings', async () => {
    const post = vi.mocked(HttpUtil.post).mockClear();
    const user = userEvent.setup();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="add"
          dbInbound={null}
          dbInbounds={[]}
          tsubasaAvailable
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.selectOptions(modal.getByRole('combobox', { name: 'Protocol' }), 'tsubasa');
    expect(modal.getByRole('switch', { name: 'Enabled' })).not.toBeChecked();
    expect(modal.queryByRole('tab', { name: 'Stream' })).toBeNull();
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    for (const [index, email] of ['alice', 'bob'].entries()) {
      await user.click(modal.getByRole('button', { name: 'Add Client' }));
      await user.type(modal.getAllByLabelText('Email')[index], email);
      await user.type(
        modal.getAllByPlaceholderText('10.253.0.2/32')[index],
        '10.253.0.' + (index + 2),
      );
    }
    await user.click(modal.getByRole('button', { name: 'Create' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith(
        '/panel/api/inbounds/add',
        expect.objectContaining({
          enable: false,
          port: 15300,
          protocol: 'tsubasa',
          streamSettings: '',
          sniffing: '',
          total: 0,
          trafficReset: 'never',
        }),
      ),
    );
    const body = post.mock.calls.find(([url]) => url === '/panel/api/inbounds/add')?.[1] as Record<
      string,
      unknown
    >;
    expect(body).not.toHaveProperty('nodeId');
    expect(body).not.toHaveProperty('tsubasaRevision');
    const { clients } = TsubasaInboundSettingsSchema.parse(JSON.parse(String(body.settings)));
    expect(clients.map((c) => c.email)).toEqual(['alice', 'bob']);
    expect(clients[0].password).not.toBe(clients[1].password);
  });
  it('edits the roster through the inbound modal', async () => {
    const inbound = new DBInbound({
      id: 41,
      protocol: 'tsubasa',
      tsubasaRevision: 'revision1',
      enable: false,
      port: 15300,
      settings,
      listen: '0.0.0.0',
    });
    const post = vi.mocked(HttpUtil.post).mockClear();
    const user = userEvent.setup();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="edit"
          dbInbound={inbound}
          dbInbounds={[]}
          availableNodes={[]}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const protocol = screen.getByRole('combobox', { name: 'Protocol' });
    expect(protocol).toHaveAccessibleDescription(/Server requirements: Linux/);
    expect(protocol).toHaveAccessibleDescription(
      /Compatible clients can connect from Windows, macOS/,
    );
    expect(protocol).toHaveAccessibleDescription(/Client-side TUN is not required in proxy mode/);
    expect(protocol).toHaveAccessibleDescription(/remote nodes are not supported/);
    expect(protocol).toHaveAccessibleDescription(/change server routes and NAT/);
    expect(protocol).toHaveAccessibleDescription(/IP limits, recurring resets/);
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    await user.click(screen.getByRole('tab', { name: 'Protocol' }));
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).getByDisplayValue('alice')).toBeVisible();
    const ip = within(dialog).getByDisplayValue('10.253.0.2/32');
    await user.clear(ip);
    await user.type(ip, '10.253.0.3/32');
    await user.click(within(dialog).getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/update/41',
    )?.[1] as Record<string, unknown>;
    expect(payload.tsubasaRevision).toBe('revision1');
    expect(JSON.parse(String(payload.settings))).toEqual({
      ...settings,
      clients: [{ ...client, allowedIPs: ['10.253.0.3/32'] }],
    });
  });
});

describe('Tsubasa advanced server options', () => {
  it('retains legacy JSON and omits empty or cleared settings', () => {
    for (const server of [undefined, {}, { maxRateMbps: null, tailRepair: null }]) {
      const row = rawInboundToFormValues({
        protocol: 'tsubasa',
        port: 15300,
        settings: { ...settings, server },
      });
      const payload = formValuesToWirePayload(InboundFormSchema.parse(row));
      expect(JSON.parse(payload.settings)).toEqual(settings);
    }
  });

  it('validates every numeric boundary and keeps explicit false', () => {
    const parse = (server: unknown) =>
      TsubasaInboundSettingsSchema.safeParse({ ...settings, server });
    for (const [key, [min, max]] of Object.entries(TSUBASA_SERVER_LIMITS)) {
      expect(parse({ [key]: min }).success).toBe(true);
      expect(parse({ [key]: max }).success).toBe(true);
      for (const value of [min - 1, max + 1, min + 0.5, String(min), true])
        expect(parse({ [key]: value }).success).toBe(false);
    }
    const server = {
      maxRateMbps: 50,
      connWindowMiB: 16,
      tailRepair: false,
      mtu: 1400,
      idleSeconds: 7200,
      reorder: true,
    };
    expect(TsubasaInboundSettingsSchema.parse({ ...settings, server }).server).toEqual(server);
    expect(parse({ tailRepair: 'false' }).success).toBe(false);
    expect(parse({ reorder: 1 }).success).toBe(false);
    expect(parse({ rawToml: 'gateway = false' }).success).toBe(false);
    expect(parse({ workers: 2 }).success).toBe(false);
  });

  it('normalizes redundant feature modes and rejects incompatible explicit tuning', () => {
    const parse = (server: unknown) =>
      TsubasaInboundSettingsSchema.safeParse({ ...settings, server });
    expect(
      TsubasaInboundSettingsSchema.parse({
        ...settings,
        server: { gateway: true, streams: true, clientToClient: false },
      }),
    ).toEqual(settings);
    const modes = { gateway: false, streams: false, clientToClient: true };
    expect(TsubasaInboundSettingsSchema.parse({ ...settings, server: modes }).server).toEqual(
      modes,
    );
    for (const tuning of [{ maxRateMbps: 1 }, { connWindowMiB: 1 }, { tailRepair: false }]) {
      expect(parse({ streams: false, ...tuning }).success).toBe(false);
    }
    for (const tuning of [{ reorderHoldMs: 1 }, { reorderDepth: 16 }]) {
      expect(parse({ reorder: false, ...tuning }).success).toBe(false);
      expect(parse({ reorder: true, ...tuning }).success).toBe(true);
    }
    for (const reorderDepth of [17, 1023, 4095])
      expect(parse({ reorderDepth }).success).toBe(false);
    expect(parse({ mtu: 1280, tunMtu: 1380 }).success).toBe(true);
    for (const key of ['gateway', 'streams', 'clientToClient']) {
      expect(parse({ [key]: 'false' }).success).toBe(false);
    }
  });

  it('retains conflicting controls until an operator clears them in the modal', async () => {
    const inbound = new DBInbound({
      id: 41,
      protocol: 'tsubasa',
      tsubasaRevision: 'revision1',
      enable: false,
      port: 15300,
      settings: { ...settings, server: { maxRateMbps: 50, tailRepair: false, reorderDepth: 64 } },
    });
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="edit"
          dbInbound={inbound}
          dbInbounds={[]}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    await user.click(modal.getByRole('button', { name: 'Advanced server options' }));
    const gateway = modal.getByRole('combobox', { name: 'Routed gateway' });
    expect(gateway).toHaveAccessibleDescription(/streams can still open outbound/);
    await user.selectOptions(gateway, 'Disabled');
    await user.selectOptions(
      modal.getByRole('combobox', { name: 'Client-to-client access' }),
      'Enabled',
    );
    await user.selectOptions(modal.getByRole('combobox', { name: 'Stream mode' }), 'Disabled');
    await user.selectOptions(
      modal.getByRole('combobox', { name: 'Packet reordering' }),
      'Disabled',
    );
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(modal.getByRole('spinbutton', { name: 'Outgoing stream rate (Mbps)' })).toHaveValue(
        '50',
      ),
    );
    expect(post).not.toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything());
    await user.clear(modal.getByRole('spinbutton', { name: 'Outgoing stream rate (Mbps)' }));
    await user.selectOptions(modal.getByRole('combobox', { name: 'Tail repair' }), 'Core default');
    const depth = modal.getByRole('spinbutton', { name: 'Reorder depth' });
    expect(depth).toHaveValue('64');
    await user.clear(depth);
    await user.type(modal.getByRole('spinbutton', { name: 'TUN MTU (bytes)' }), '1380');
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/update/41',
    )?.[1] as Record<string, unknown>;
    expect(JSON.parse(String(payload.settings))).toEqual({
      ...settings,
      server: {
        gateway: false,
        streams: false,
        clientToClient: true,
        reorder: false,
        tunMtu: 1380,
      },
    });
  });
  it('edits advanced options and distinguishes default from disabled on the wire', async () => {
    const inbound = new DBInbound({
      id: 41,
      protocol: 'tsubasa',
      tsubasaRevision: 'revision1',
      enable: false,
      port: 15300,
      settings: {
        ...settings,
        server: { maxRateMbps: 50, tailRepair: false, reorder: true },
      },
    });
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="edit"
          dbInbound={inbound}
          dbInbounds={[]}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    await user.click(modal.getByRole('button', { name: 'Advanced server options' }));
    const rate = modal.getByRole('spinbutton', { name: 'Outgoing stream rate (Mbps)' });
    expect(rate).toHaveValue('50');
    expect(rate).toHaveAccessibleDescription(/not total traffic or a per-client quota/);
    await user.clear(rate);
    const repair = modal.getByRole('combobox', { name: 'Tail repair' });
    expect(repair).toHaveDisplayValue('Disabled');
    const reorder = modal.getByRole('combobox', { name: 'Packet reordering' });
    expect(reorder).toHaveDisplayValue('Enabled');
    await user.selectOptions(reorder, 'Core default');
    const mtu = modal.getByRole('spinbutton', { name: 'UDP payload ceiling (bytes)' });
    await user.type(mtu, '1400');
    expect(mtu).toHaveAccessibleDescription(/not the TUN MTU/);
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/update/41',
    )?.[1] as Record<string, unknown>;
    expect(payload.tsubasaRevision).toBe('revision1');
    expect(JSON.parse(String(payload.settings))).toEqual({
      ...settings,
      server: { tailRepair: false, mtu: 1400 },
    });
  });
});

describe('Tsubasa transport and link settings', () => {
  const link = { mode: 'quic', hostname: 'operator.example.com', fallbackIPv4: '1.2.3.4' };
  const parse = (server: unknown, opts: unknown) =>
    TsubasaInboundSettingsSchema.safeParse({ ...settings, server, link: opts });

  it('keeps omitted defaults and rejects unsafe or incompatible QUIC settings', () => {
    expect(parse({ transport: 'udp' }, { mode: 'obfs' }).success).toBe(true);
    const row = rawInboundToFormValues({
      protocol: 'tsubasa',
      port: 15300,
      settings: { ...settings, server: { transport: 'udp' }, link: { mode: 'obfs' } },
    });
    expect(JSON.parse(formValuesToWirePayload(InboundFormSchema.parse(row)).settings)).toEqual(
      settings,
    );
    expect(parse(undefined, link).success).toBe(true);
    expect(parse({ transport: 'auto' }, link).success).toBe(true);
    expect(parse({ transport: 'faketcp' }, link).success).toBe(false);
    expect(parse({ transport: 'bogus' }, link).success).toBe(false);
    expect(parse(undefined, { mode: 'obfs', hostname: link.hostname }).success).toBe(false);
    expect(parse(undefined, { ...link, fallbackIPv4: undefined }).success).toBe(false);
    for (const host of [
      '',
      'localhost',
      '127.0.0.1',
      'https://example.com',
      'example.com:443',
      'foo.local',
      'foo.internal',
      'foo.123',
      'test.example',
      'foo.onion',
    ])
      expect(parse(undefined, { ...link, hostname: host }).success).toBe(false);
    for (const ip of [
      '0.1.2.3',
      '10.0.0.2',
      '100.64.1.2',
      '127.0.0.1',
      '169.254.1.2',
      '172.16.0.1',
      '192.0.0.9',
      '192.0.2.1',
      '192.31.196.1',
      '192.52.193.1',
      '192.175.48.1',
      '192.168.1.2',
      '198.18.1.2',
      '198.51.100.2',
      '203.0.113.2',
      '224.0.0.1',
      '255.255.255.255',
      '1.2.3.4:443',
    ])
      expect(parse(undefined, { ...link, fallbackIPv4: ip }).success).toBe(false);
  });

  it('accepts only distinct public numeric alternate endpoints, independent of link mode', () => {
    const also = ['1.2.3.4', '5.6.7.8:15300', '2607:F8B0:0000:0000::1', '[2600:1234::2]:443'];
    const canonical = ['1.2.3.4', '5.6.7.8:15300', '2607:f8b0::1', '[2600:1234::2]:443'];
    for (const profile of [{ mode: 'obfs' }, link]) {
      const row = rawInboundToFormValues({
        protocol: 'tsubasa',
        port: 15300,
        settings: {
          ...settings,
          link: { ...profile, also },
        },
      });
      const expected = profile.mode === 'quic' ? { ...link, also: canonical } : { also: canonical };
      expect(JSON.parse(formValuesToWirePayload(InboundFormSchema.parse(row)).settings)).toEqual({
        ...settings,
        link: expected,
      });
      expect(parse({ transport: 'auto' }, { ...profile, also }).success).toBe(true);
      expect(parse({ transport: 'faketcp' }, { ...profile, also }).success).toBe(false);
    }
    expect(TsubasaInboundSettingsSchema.parse({ ...settings, link: { also: [] } })).toEqual(
      settings,
    );
    for (const value of [
      'localhost',
      '1.2.3.4:0',
      '1.2.3.4:65536',
      '10.1.2.3',
      '100.64.0.1',
      '192.0.2.1',
      '127.0.0.1',
      '169.254.1.1',
      '::1',
      'fd12::1',
      'fe80::1',
      '::ffff:1.2.3.4',
      '2001:db8::1',
      '2001:2::1',
      '2001:20::1',
      '2001::1',
      '2001:10::1',
      '2002::1',
      '3fff::1',
      '2600::1%eth0',
      '[2600::1]',
      '[1.2.3.4]:443',
      '1.2.3.4:443\n',
      '1.2.3.4,5.6.7.8',
    ])
      expect(parse(undefined, { also: [value] }).success).toBe(false);
    expect(parse(undefined, { also: ['2607:f8b0::1', '2607:F8B0:0:0:0:0:0:1'] }).success).toBe(
      false,
    );
    expect(parse(undefined, { also: ['1.2.3.4:443', '1.2.3.4:0443'] }).success).toBe(false);
    expect(parse(undefined, { also: [...also, '9.10.11.12'] }).success).toBe(false);
  });

  it('edits alternate endpoint lines on default links without enabling QUIC', async () => {
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="add"
          dbInbound={null}
          dbInbounds={[]}
          tsubasaAvailable
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.selectOptions(modal.getByRole('combobox', { name: 'Protocol' }), 'tsubasa');
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    await user.click(modal.getByRole('button', { name: 'Advanced server options' }));
    const field = modal.getByRole('textbox', { name: 'Alternate UDP endpoints (optional)' });
    await user.type(field, '1.2.3.4{Enter}[[2607:F8B0::1]:443');
    expect(field).toHaveValue('1.2.3.4\n[2607:F8B0::1]:443');
    await user.click(modal.getByRole('button', { name: 'Create' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/add', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/add',
    )?.[1] as Record<string, unknown>;
    expect(JSON.parse(String(payload.settings))).toEqual({
      tunnelAddress: settings.tunnelAddress,
      clients: [],
      link: { also: ['1.2.3.4', '[2607:f8b0::1]:443'] },
    });
  });
  it('distinguishes explicit no-obfuscation from FakeTCP TLS browser look', () => {
    const tls = { ...link, mode: 'tls' };
    expect(parse({ transport: 'faketcp' }, tls).success).toBe(true);
    expect(parse({ transport: 'faketcp' }, { ...tls, also: ['1.2.3.4'] }).success).toBe(false);
    expect(parse({ transport: 'faketcp' }, { ...tls, hostname: undefined }).success).toBe(false);
    expect(parse({ transport: 'faketcp' }, { ...tls, fallbackIPv4: '127.0.0.1' }).success).toBe(
      false,
    );
    for (const transport of [undefined, 'udp', 'auto'])
      expect(parse({ transport }, tls).success).toBe(false);
    for (const transport of ['udp', 'auto', 'faketcp']) {
      const row = rawInboundToFormValues({
        protocol: 'tsubasa',
        port: 15300,
        settings: {
          ...settings,
          server: { transport },
          link: { mode: 'none' },
        },
      });
      expect(
        JSON.parse(formValuesToWirePayload(InboundFormSchema.parse(row)).settings).link,
      ).toEqual({ mode: 'none' });
      expect(parse({ transport }, { mode: 'none', hostname: link.hostname }).success).toBe(false);
    }
    expect(parse(undefined, { mode: 'none', also: ['1.2.3.4'] }).success).toBe(true);
    expect(parse({ transport: 'faketcp' }, { mode: 'none', also: ['1.2.3.4'] }).success).toBe(
      false,
    );
  });

  it('retains browser-look destination between QUIC and TLS in the modal', async () => {
    const inbound = new DBInbound({
      id: 41,
      protocol: 'tsubasa',
      port: 15300,
      enable: false,
      tsubasaRevision: 'revision1',
      settings: { ...settings, link },
    });
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="edit"
          dbInbound={inbound}
          dbInbounds={[]}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    await user.click(modal.getByRole('button', { name: 'Advanced server options' }));
    await user.selectOptions(
      modal.getByRole('combobox', { name: 'Share link mode' }),
      'TLS browser look (FakeTCP)',
    );
    expect(modal.getByLabelText('Operator-controlled hostname')).toHaveValue(link.hostname);
    expect(modal.getByLabelText('Pinned public IPv4')).toHaveValue(link.fallbackIPv4);
    await user.selectOptions(modal.getByRole('combobox', { name: 'Server transport' }), 'FakeTCP');
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/update/41',
    )?.[1] as Record<string, unknown>;
    expect(JSON.parse(String(payload.settings))).toEqual({
      ...settings,
      server: { transport: 'faketcp' },
      link: { ...link, mode: 'tls' },
    });
  });
  it('uses configured transport for tags and share link labels without claiming runtime readiness', () => {
    const base = { protocol: 'tsubasa', port: 15300, nodeId: null };
    expect(composeInboundTag(base)).toBe('in-15300-udp');
    expect(composeInboundTag({ ...base, settings: { server: { transport: 'faketcp' } } })).toBe(
      'in-15300-tcp',
    );
    expect(composeInboundTag({ ...base, settings: { server: { transport: 'auto' } } })).toBe(
      'in-15300-tcpudp',
    );
    expect(composeInboundTag({ ...base, settings: { server: { transport: 'bogus' } } })).toBe(
      'in-15300-tcpudp',
    );
    expect(tsubasaTransportLabel({ server: { transport: 'faketcp' } })).toBe('FakeTCP');
    expect(tsubasaTransportLabel({ network: 'auto' })).toBe('Auto (UDP / FakeTCP)');
    const uri = 'tsubasa://secret@example.com:15300?ip=10.253.0.2%2F24';
    expect(parseLinkParts(uri)?.network).toBe('UDP');
    expect(parseLinkParts(uri + '&transport=faketcp')?.network).toBe('FAKETCP');
    expect(parseLinkParts(uri + '&transport=faketcp-auto')?.network).toBe('FAKETCP-AUTO');
  });

  it('edits transport and QUIC settings through the actual modal', async () => {
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="add"
          dbInbound={null}
          dbInbounds={[]}
          tsubasaAvailable
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.selectOptions(modal.getByRole('combobox', { name: 'Protocol' }), 'tsubasa');
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    await user.click(modal.getByRole('button', { name: 'Advanced server options' }));
    const transport = modal.getByRole('combobox', { name: 'Server transport' });
    expect(transport).toHaveDisplayValue('UDP');
    await user.selectOptions(transport, 'Auto (UDP / FakeTCP)');
    await user.selectOptions(modal.getByRole('combobox', { name: 'Share link mode' }), 'QUIC');
    await user.type(modal.getByLabelText('Operator-controlled hostname'), link.hostname);
    await user.type(modal.getByLabelText('Pinned public IPv4'), link.fallbackIPv4);
    await user.click(modal.getByRole('button', { name: 'Create' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/add', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/add',
    )?.[1] as Record<string, unknown>;
    expect(payload.tag).toBe('in-15300-tcpudp');
    expect(JSON.parse(String(payload.settings))).toEqual({
      tunnelAddress: '10.253.0.1/24',
      clients: [],
      server: { transport: 'auto' },
      link,
    });
  });
});

describe('Tsubasa port range', () => {
  it.each([undefined, 'faketcp', 'auto'] as const)(
    'accepts inclusive range of up to 32 ports, independent of transport (%s)',
    (transport) => {
      const form = (port: number, portEnd: unknown) =>
        rawInboundToFormValues({
          protocol: 'tsubasa',
          port,
          settings: { ...settings, server: { transport, portEnd } },
        });
      for (const end of [undefined, null, 15300, 15301, 15331])
        expect(InboundFormSchema.safeParse(form(15300, end)).success, String(end)).toBe(true);
      for (const end of [0, 15299, 15332, 65536, 15300.5, '15301'])
        expect(InboundFormSchema.safeParse(form(15300, end)).success, String(end)).toBe(false);
      expect(InboundFormSchema.safeParse(form(65504, 65535)).success).toBe(true);
      expect(InboundFormSchema.safeParse(form(65503, 65535)).success).toBe(false);
      for (const end of [undefined, null, 15300]) {
        const wire = formValuesToWirePayload(InboundFormSchema.parse(form(15300, end)));
        const expected = transport ? { ...settings, server: { transport } } : settings;
        expect(JSON.parse(wire.settings)).toEqual(expected);
      }
      const wire = formValuesToWirePayload(InboundFormSchema.parse(form(15300, 15331)));
      expect(JSON.parse(wire.settings)).toEqual({
        ...settings,
        server: transport ? { transport, portEnd: 15331 } : { portEnd: 15331 },
      });
    },
  );

  it('displays the valid full range but retains the first port for the tag and ordinary inbounds', () => {
    const base = { protocol: 'tsubasa', port: 15300, settings: {} };
    expect(inboundPortLabel(base)).toBe('15300');
    expect(inboundPortLabel({ ...base, settings: { server: { portEnd: 15331 } } })).toBe(
      '15300–15331',
    );
    expect(inboundPortLabel({ ...base, tsubasaPortEnd: 15331 })).toBe('15300–15331');
    expect(inboundPortLabel({ ...base, tsubasaPortEnd: 65535 })).toBe('15300');
    expect(inboundPortLabel({ ...base, protocol: 'vless', tsubasaPortEnd: 15331 })).toBe('15300');
    expect(
      composeInboundTag({ ...base, settings: { server: { portEnd: 15331 } }, nodeId: null }),
    ).toBe('in-15300-udp');
  });

  it('checks the range on actual modal submission and sends only the configured end port', async () => {
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="add"
          dbInbound={null}
          dbInbounds={[]}
          tsubasaAvailable
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.selectOptions(modal.getByRole('combobox', { name: 'Protocol' }), 'tsubasa');
    const portEnd = modal.getByRole('spinbutton', { name: 'End port (optional)' });
    expect(portEnd).toHaveAccessibleDescription(/first port is shared/);
    await user.type(portEnd, '15332');
    await user.click(modal.getByRole('button', { name: 'Create' }));
    await waitFor(() =>
      expect(screen.getByText(/End port must be at least the start port/)).toBeVisible(),
    );
    expect(post.mock.calls.some(([url]) => url === '/panel/api/inbounds/add')).toBe(false);
    await user.clear(portEnd);
    await user.type(portEnd, '15331');
    await user.click(modal.getByRole('button', { name: 'Create' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/add', expect.anything()),
    );
    const body = post.mock.calls.find(([url]) => url === '/panel/api/inbounds/add')?.[1] as Record<
      string,
      unknown
    >;
    expect(body.port).toBe(15300);
    expect(body.tag).toBe('in-15300-udp');
    expect(JSON.parse(String(body.settings))).toEqual({
      tunnelAddress: '10.253.0.1/24',
      clients: [],
      server: { portEnd: 15331 },
    });
  });
});

describe('Tsubasa fixed IPv6 peers', () => {
  const tunnelAddressV6 = 'FD12:3456:789A:0:0:0:0:1/64';
  const alice = { ...client, allowedIPs: ['10.253.0.2/32', 'FD12:3456:789A:0::2/128'] };
  const bob = {
    ...client,
    email: 'bob',
    password: 'test-password-5678',
    allowedIPs: ['10.253.0.3', 'fd12:3456:789a::3'],
  };
  const parse = (server: unknown, clients: unknown[]) =>
    TsubasaInboundSettingsSchema.safeParse({ ...settings, tunnelAddressV6: server, clients });

  it('preserves legacy IPv4-only settings and canonicalizes fixed IPv6 after IPv4', () => {
    expect(JSON.parse(JSON.stringify(TsubasaInboundSettingsSchema.parse(settings)))).toEqual(
      settings,
    );
    const values = TsubasaInboundSettingsSchema.parse({
      ...settings,
      tunnelAddressV6,
      clients: [alice, bob],
    });
    expect(values.tunnelAddressV6).toBe('fd12:3456:789a::1/64');
    expect(values.clients.map((peer) => peer.allowedIPs)).toEqual([
      ['10.253.0.2/32', 'fd12:3456:789a::2'],
      ['10.253.0.3', 'fd12:3456:789a::3'],
    ]);
    const form = rawInboundToFormValues({ protocol: 'tsubasa', port: 15300, settings: values });
    expect(JSON.parse(formValuesToWirePayload(InboundFormSchema.parse(form)).settings)).toEqual(
      values,
    );
  });

  it('rejects unsafe prefixes, missing or reordered IPs and duplicate aliases even for disabled clients', () => {
    expect(parse(tunnelAddressV6, [alice, bob]).success).toBe(true);
    for (const subnet of [
      'fc00::1/64',
      '2001:db8::1/64',
      'fe80::1/64',
      'fd12:3456:789a::/64',
      'fd12:3456:789a::1/63',
      'fd12:3456:789a::1/65',
      'fd12:3456:789a::1',
      '[fd12:3456:789a::1]/64',
    ])
      expect(parse(subnet, [alice]).success, subnet).toBe(false);
    for (const ip of [
      'fd12:3456:789a::1',
      'fd12:3456:789a::',
      'fd12:3456:789b::2',
      'fd12:3456:789a::2/64',
      'fd12:3456:789a::2%eth0',
      'fe80::2',
      '10.253.0.2',
      'fd12:3456:789a:0:0:0:0:2/128',
    ])
      expect(
        parse(tunnelAddressV6, [alice, { ...bob, allowedIPs: [bob.allowedIPs[0], ip] }]).success,
        ip,
      ).toBe(false);
    expect(parse(tunnelAddressV6, [client]).success).toBe(false);
    expect(parse(undefined, [alice]).success).toBe(false);
    expect(
      parse(tunnelAddressV6, [{ ...alice, allowedIPs: [...alice.allowedIPs].reverse() }]).success,
    ).toBe(false);
    expect(
      parse(tunnelAddressV6, [{ ...alice, allowedIPs: [...alice.allowedIPs, 'fd12:3456:789a::5'] }])
        .success,
    ).toBe(false);
  });

  it('requires explicit removal when changing a dual-stack draft back to IPv4-only', async () => {
    const inbound = new DBInbound({
      id: 41,
      protocol: 'tsubasa',
      tsubasaRevision: 'revision1',
      enable: false,
      port: 15300,
      settings: { ...settings, tunnelAddressV6, clients: [alice, bob] },
    });
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="edit"
          dbInbound={inbound}
          dbInbounds={[]}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    const ipv6 = modal.getByLabelText('Private tunnel IPv6 (/64, optional)');
    expect(ipv6).toHaveAccessibleDescription(
      /actual server route and forwarding; it is not guaranteed/,
    );
    await user.clear(ipv6);
    expect(modal.getAllByLabelText('Fixed IPv6 address')).toHaveLength(2);
    expect(modal.getByDisplayValue(alice.allowedIPs[1])).toBeVisible();
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(screen.getByText(/Set a private server IPv6 \/64 or explicitly remove/)).toBeVisible(),
    );
    expect(post.mock.calls.some(([url]) => url === '/panel/api/inbounds/update/41')).toBe(false);
    await user.click(modal.getByRole('button', { name: 'Clear IPv6 configuration in draft' }));
    expect(modal.queryByLabelText('Fixed IPv6 address')).toBeNull();
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/update/41',
    )?.[1] as Record<string, unknown>;
    expect(JSON.parse(String(payload.settings))).toEqual({
      ...settings,
      clients: [client, { ...bob, allowedIPs: [bob.allowedIPs[0]] }],
    });
  });

  it('adds a fixed IPv6 assignment through the actual modal without changing IPv4', async () => {
    const inbound = new DBInbound({
      id: 41,
      protocol: 'tsubasa',
      tsubasaRevision: 'revision1',
      enable: false,
      port: 15300,
      settings,
    });
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="edit"
          dbInbound={inbound}
          dbInbounds={[]}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    expect(modal.queryByLabelText('Fixed IPv6 address')).toBeNull();
    await user.type(modal.getByLabelText('Private tunnel IPv6 (/64, optional)'), tunnelAddressV6);
    await user.type(modal.getByLabelText('Fixed IPv6 address'), alice.allowedIPs[1]);
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/update/41',
    )?.[1] as Record<string, unknown>;
    expect(JSON.parse(String(payload.settings))).toEqual({
      ...settings,
      tunnelAddressV6: 'fd12:3456:789a::1/64',
      clients: [{ ...client, allowedIPs: ['10.253.0.2/32', 'fd12:3456:789a::2'] }],
    });
  });
});

describe('Tsubasa carry and explicitly assigned external relay links', () => {
  const carry = { enabled: true, port: 15332, portEnd: 15335, password: 'distinct-carry-secret' };
  const relay = {
    enabled: true,
    endpoint: 'Relay.Example.COM:15300',
    password: 'distinct-chain-secret',
    clients: ['alice'],
  };
  const parse = (overrides: Record<string, unknown>) =>
    TsubasaInboundSettingsSchema.safeParse({
      ...settings,
      carry,
      relay,
      ...overrides,
    });
  const form = (overrides: Record<string, unknown>) =>
    InboundFormSchema.safeParse(
      rawInboundToFormValues({
        protocol: 'tsubasa',
        port: 15300,
        settings: { ...settings, server: { portEnd: 15331 }, carry, relay, ...overrides },
      }),
    );
  it('preserves old default and canonicalizes only redundant endpoints and profiles', () => {
    expect(TsubasaInboundSettingsSchema.parse(settings)).toEqual(settings);
    const result = form({
      carry: { ...carry, portEnd: carry.port },
      relay: { ...relay, transport: 'udp', mode: 'obfs' },
    });
    expect(result.success).toBe(true);
    if (result.success)
      expect(JSON.parse(formValuesToWirePayload(result.data).settings)).toEqual({
        ...settings,
        server: { portEnd: 15331 },
        carry: { enabled: true, port: 15332, password: carry.password },
        relay: { ...relay, endpoint: 'relay.example.com:15300' },
      });
    expect(
      parse({ relay: { ...relay, endpoint: '[2607:F8B0::1]:443' } }).data?.relay?.endpoint,
    ).toBe('[2607:f8b0::1]:443');
  });
  it('validates reservations and distinct secrets even while disabled', () => {
    for (const overrides of [
      { port: 15331 },
      { port: 15330, portEnd: 15331 },
      { portEnd: 15364 },
      { port: 0 },
      { portEnd: 65536 },
      { portEnd: 15331 },
      { password: client.password },
      { password: 'short' },
      { password: 'x'.repeat(257) },
      { password: 'long-secret-string\n' },
    ]) {
      expect(
        form({
          carry: { ...carry, enabled: false, ...overrides },
          relay: { ...relay, enabled: false },
        }).success,
      ).toBe(false);
    }
    expect(parse({ carry: { ...carry, enabled: false } }).success).toBe(false);
    expect(parse({ carry: undefined }).success).toBe(false);
    expect(parse({ relay: { ...relay, enabled: false, password: carry.password } }).success).toBe(
      false,
    );
    expect(parse({ relay: { ...relay, password: client.password } }).success).toBe(false);
  });
  it('requires a public authority, matching transport and exact assigned roster emails', () => {
    for (const endpoint of [
      'localhost:443',
      'relay.local:443',
      '10.0.0.1:443',
      '100.64.0.1:443',
      '127.0.0.1:443',
      '[fd12::1]:443',
      '[fe80::1%eth0]:443',
      '[2001:db8::1]:443',
      '[::ffff:1.2.3.4]:443',
      'https://relay.example.com:443',
      'relay.example.com:0',
      'relay.example.com:0443',
      'relay.example.com:65536',
      'relay.example.com',
      '2607:f8b0::1:443',
    ])
      expect(parse({ relay: { ...relay, endpoint } }).success).toBe(false);
    for (const clients of [[], ['other'], ['alice', 'ALICE'], [' alice ']])
      expect(parse({ relay: { ...relay, clients } }).success).toBe(false);
    expect(parse({ relay: { ...relay, enabled: false, clients: [] } }).success).toBe(true);
    const hostname = 'operator.example.com';
    expect(parse({ relay: { ...relay, mode: 'quic', transport: 'auto', hostname } }).success).toBe(
      true,
    );
    expect(
      parse({ relay: { ...relay, mode: 'tls', transport: 'faketcp', hostname } }).success,
    ).toBe(true);
    expect(parse({ relay: { ...relay, mode: 'tls', transport: 'auto', hostname } }).success).toBe(
      false,
    );
    expect(
      parse({ relay: { ...relay, mode: 'quic', transport: 'faketcp', hostname } }).success,
    ).toBe(false);
    expect(parse({ relay: { ...relay, mode: 'obfs', hostname } }).success).toBe(false);
    expect(parse({ relay: { ...relay, mode: 'none', hostname } }).success).toBe(false);
  });
  it('adds disabled profiles in the modal and removes a draft profile explicitly', async () => {
    const inbound = new DBInbound({
      id: 41,
      protocol: 'tsubasa',
      port: 15300,
      enable: false,
      tsubasaRevision: 'revision1',
      settings,
    });
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="edit"
          dbInbound={inbound}
          dbInbounds={[]}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    await user.click(modal.getByRole('button', { name: 'Advanced server options' }));
    await user.click(modal.getByRole('button', { name: 'Add carry configuration' }));
    expect(modal.getByRole('switch', { name: 'Enable carry listener' })).not.toBeChecked();
    await user.type(modal.getByRole('spinbutton', { name: 'Carry UDP port' }), '15332');
    const carryPassword = modal.getByLabelText('Carry password');
    expect(carryPassword).toHaveAttribute('type', 'password');
    await user.clear(carryPassword);
    await user.type(carryPassword, carry.password);
    await user.click(modal.getByRole('button', { name: 'Add relay profile' }));
    expect(modal.getByRole('switch', { name: 'Enable carried links' })).not.toBeChecked();
    expect(modal.getByLabelText('First-hop chain password')).toHaveAttribute('type', 'password');
    await user.type(modal.getByLabelText('First relay endpoint'), relay.endpoint);
    await user.click(modal.getByRole('button', { name: 'Remove relay profile' }));
    expect(modal.queryByLabelText('First relay endpoint')).toBeNull();
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/update/41',
    )?.[1] as Record<string, unknown>;
    expect(JSON.parse(String(payload.settings))).toEqual({
      ...settings,
      carry: { enabled: false, port: 15332, password: carry.password },
    });
  });
  it('keeps saved assigned clients and prevents enabling links without carry', async () => {
    const inbound = new DBInbound({
      id: 41,
      protocol: 'tsubasa',
      port: 15300,
      enable: false,
      tsubasaRevision: 'revision1',
      settings: {
        ...settings,
        carry: { ...carry, enabled: false },
        relay: { ...relay, enabled: false },
      },
    });
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="edit"
          dbInbound={inbound}
          dbInbounds={[]}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    await user.click(modal.getByRole('button', { name: 'Advanced server options' }));
    expect(modal.getByText('alice')).toBeVisible();
    await user.click(modal.getByRole('switch', { name: 'Enable carried links' }));
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(screen.getByText(/Carried links require an enabled carry listener/)).toBeVisible(),
    );
    expect(post).not.toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything());
    await user.click(modal.getByRole('switch', { name: 'Enable carry listener' }));
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/update/41',
    )?.[1] as Record<string, unknown>;
    expect(JSON.parse(String(payload.settings))).toEqual({
      ...settings,
      carry,
      relay: { ...relay, endpoint: 'relay.example.com:15300' },
    });
  });
});

describe('sampled Tsubasa quota policy', () => {
  it('preserves legacy unlimited clients and serializes byte caps without changing intent', () => {
    const parse = (total: number, totalGB?: number) =>
      InboundFormSchema.safeParse(
        rawInboundToFormValues({
          protocol: 'tsubasa',
          port: 15300,
          enable: true,
          total,
          settings: { ...settings, clients: [{ ...client, totalGB, enable: false }] },
        }),
      );
    for (const invalid of [-1, 1.25, Number.MAX_SAFE_INTEGER + 1]) {
      expect(parse(invalid, 0).success).toBe(false);
      expect(parse(0, invalid).success).toBe(false);
    }
    const result = parse(4096, 2048);
    expect(result.success).toBe(true);
    if (result.success) {
      const wire = formValuesToWirePayload(result.data);
      expect(wire.total).toBe(4096);
      expect(wire.enable).toBe(true);
      expect(JSON.parse(wire.settings).clients[0]).toEqual({ ...client, totalGB: 2048 });
    }
    expect(
      TsubasaInboundSettingsSchema.parse({ ...settings, clients: [{ ...client, totalGB: 0 }] }),
    ).toEqual(settings);
  });

  it('edits sampled caps in basic and client tabs without enabling recurring reset controls', async () => {
    const inbound = new DBInbound({
      id: 41,
      protocol: 'tsubasa',
      port: 15300,
      enable: true,
      tsubasaRevision: 'revision1',
      total: 4096,
      settings: { ...settings, clients: [{ ...client, totalGB: 2048 }] },
    });
    const user = userEvent.setup();
    const post = vi.mocked(HttpUtil.post).mockClear();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <InboundFormModal
          open
          mode="edit"
          dbInbound={inbound}
          dbInbounds={[]}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </ConfigProvider>,
    );
    const modal = within(screen.getByRole('dialog'));
    const inboundCap = modal.getByRole('spinbutton', { name: 'Inbound cap (bytes)' });
    expect(inboundCap).toHaveValue('4096');
    expect(inboundCap).toHaveAccessibleDescription(/can be exceeded between samples/);
    // Inbound enablement is intentionally managed by the list, not the edit modal.
    expect(modal.queryByRole('switch', { name: 'Enabled' })).toBeNull();
    expect(modal.queryByRole('combobox', { name: /traffic reset/i })).toBeNull();
    await user.clear(inboundCap);
    await user.type(inboundCap, '8192');
    await user.click(modal.getByRole('tab', { name: 'Protocol' }));
    const clientCap = modal.getByRole('spinbutton', { name: 'Client cap (bytes)' });
    expect(clientCap).toHaveValue('2048');
    await user.clear(clientCap);
    await user.type(clientCap, '1024');
    await user.click(modal.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/update/41', expect.anything()),
    );
    const payload = post.mock.calls.find(
      ([url]) => url === '/panel/api/inbounds/update/41',
    )?.[1] as Record<string, unknown>;
    expect(payload.total).toBe(8192);
    expect(payload.enable).toBe(true);
    expect(JSON.parse(String(payload.settings)).clients[0]).toEqual({ ...client, totalGB: 1024 });
  });
});
