import { describe, expect, it, vi } from 'vitest';
import '@testing-library/jest-dom/vitest';
import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ConfigProvider } from 'antd';
import InboundFormModal from '@/pages/inbounds/form/InboundFormModal';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil } from '@/utils';
import { TsubasaInboundSettingsSchema } from '@/schemas/protocols/inbound/tsubasa';
import { createDefaultInboundSettings } from '@/lib/xray/inbound-defaults';
import { formValuesToWirePayload, rawInboundToFormValues } from '@/lib/xray/inbound-form-adapter';
import { InboundFormSchema } from '@/schemas/forms/inbound-form';
import { buildRowActionsMenu } from '@/pages/inbounds/list/RowActions';
import { parseLinkParts } from '@/lib/xray/link-label';
import { composeInboundTag } from '@/lib/xray/inbound-tag';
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
