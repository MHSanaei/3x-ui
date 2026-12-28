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
      { total: 1 },
      { trafficReset: 'daily' },
      { port: 0 },
      { listen: '@socket' },
    ]) {
      expect(InboundFormSchema.safeParse({ ...row, ...overrides }).success).toBe(false);
    }
  });
  it('offers backend exports without generic reset, clone, move or attach controls', () => {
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
    expect(protocol).toHaveAccessibleDescription(/Traffic accounting, quotas/);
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
