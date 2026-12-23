import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { setupHttp } from '@/api/http-init';
import { keys } from '@/api/queryKeys';
import type { ClientTunnelConfig } from '@/generated/zod';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import { ThemeProvider } from '@/hooks/useTheme';
import { AntdRootConfig } from '@/i18n/AntdRootConfig';
import ClientInfoModal from '@/pages/clients/ClientInfoModal';
import ClientQrModal from '@/pages/clients/ClientQrModal';
import { QrPanel } from '@/pages/inbounds/qr';
import { ClipboardManager, HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders, settleQueries } from './test-utils';

const wgInbound = {
  id: 201,
  tag: 'wg-us',
  remark: 'US · New York',
  port: 51820,
  protocol: 'wireguard',
} as InboundOption;
const wgClient = {
  id: 'wg',
  email: 'WG-CLIENT',
  inboundIds: [201],
  enable: true,
} as unknown as ClientRecord;

const inventory = {
  limit: 3,
  inbounds: [
    {
      inboundId: 201,
      devices: [
        {
          id: 'primary',
          name: '',
          enable: true,
          privateKey: 'primary-key',
          publicKey: 'primary-pub',
          preSharedKey: '',
          allowedIPs: ['10.0.0.2/32'],
        },
        {
          id: 'phone',
          name: 'Phone',
          enable: false,
          privateKey: 'phone-key',
          publicKey: 'phone-pub',
          preSharedKey: '',
          allowedIPs: ['10.0.0.3/32'],
        },
      ],
    },
  ],
};

function conf(deviceId: string, text: string): ClientTunnelConfig {
  return { inboundId: 201, deviceId, deviceName: '', enabled: true, endpoint: '', text };
}

// Answers the two reads; each tunnelConfigs GET takes the next queued reply.
function serve(...tunnelReplies: Promise<Msg>[]) {
  const get = vi.spyOn(HttpUtil, 'get').mockImplementation((url) => {
    if (url.startsWith('/panel/api/clients/wireguardDevices'))
      return Promise.resolve(new Msg(true, '', inventory));
    if (url.startsWith('/panel/api/clients/tunnelConfigs/'))
      return tunnelReplies.shift() ?? new Promise(() => {});
    if (url.startsWith('/panel/api/clients/subLinks/'))
      return Promise.resolve(new Msg(true, '', []));
    throw new Error(`unexpected GET ${url}`);
  });
  return get;
}

function renderInfo() {
  const queryClient = makeTestQueryClient();
  const ui = (open: boolean) => (
    <QueryClientProvider client={queryClient}>
      <AntdRootConfig>
        <ThemeProvider>
          <ClientInfoModal
            open={open}
            client={wgClient}
            inboundsById={{ 201: wgInbound }}
            isOnline={false}
            onOpenChange={() => {}}
          />
        </ThemeProvider>
      </AntdRootConfig>
    </QueryClientProvider>
  );
  const view = render(ui(true));
  return { reopen: () => (view.rerender(ui(false)), view.rerender(ui(true))) };
}

function row(title: string) {
  return screen.getByText(title).closest('.link-row') as HTMLElement;
}

beforeEach(() => {
  document.head.innerHTML = '<meta name="csrf-token" content="wg-test-token">';
  setupHttp();
});

afterEach(() => vi.restoreAllMocks());

describe('ClientInfoModal WireGuard devices without a current config', () => {
  it('keeps every device manageable when the Host binding exports no config', async () => {
    serve(Promise.resolve(new Msg(true, '', [])));
    const fetch = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ success: true, msg: '' }), {
        headers: { 'Content-Type': 'application/json' },
      }),
    );
    renderInfo();

    const phone = await screen.findByText('US · New York · Phone');
    expect(screen.getByText('US · New York · Primary device')).toBeTruthy();
    expect(
      within(row('US · New York · Phone')).queryByRole('button', { name: /copy|download|qr/i }),
    ).toBeNull();
    expect(screen.getByRole('button', { name: /Add device/ }).hasAttribute('disabled')).toBe(false);

    fireEvent.click(
      within(phone.closest('.link-row') as HTMLElement).getByRole('button', { name: 'Phone more' }),
    );
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Enabled' }));
    await waitFor(() => expect(fetch).toHaveBeenCalled());
    const [url, init] = fetch.mock.calls[0];
    expect(String(url)).toContain('/panel/api/clients/wireguardDevices/phone?email=WG-CLIENT');
    expect(init?.method).toBe('PATCH');
    expect(JSON.parse(String(init?.body))).toEqual({ enable: true });
  });

  it('keeps the device rows and reports the failure when the configs cannot be read', async () => {
    serve(Promise.resolve(new Msg(false, 'Obtain Failed: hosts unavailable')));
    renderInfo();

    expect(await screen.findByText('Obtain Failed: hosts unavailable')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Refresh' })).toBeTruthy();
    expect(screen.getByText('US · New York · Phone')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Phone more' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: /copy/i })).toBeNull();
  });

  it('adds a management row beside a device that has a config', async () => {
    serve(Promise.resolve(new Msg(true, '', [conf('primary', 'primary conf')])));
    renderInfo();

    expect(await screen.findByText('US · New York · Phone')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Primary device Copy' })).toBeTruthy();
    expect(
      within(row('US · New York · Phone')).queryByRole('button', { name: /copy/i }),
    ).toBeNull();
  });

  it('offers no copy of the old config while the reopened window waits for a fresh one', async () => {
    serve(Promise.resolve(new Msg(true, '', [conf('primary', 'old conf')])), new Promise(() => {}));
    const { reopen } = renderInfo();
    expect(await screen.findByRole('button', { name: 'Primary device Copy' })).toBeTruthy();

    reopen();
    expect(screen.queryByRole('button', { name: 'Primary device Copy' })).toBeNull();
    await waitFor(() => expect(document.querySelector('.ant-spin-spinning')).not.toBeNull());
    expect(screen.queryByRole('button', { name: 'Primary device Copy' })).toBeNull();
    // The pending read must not cover the rows that can still disable or delete a device.
    expect(
      screen.getByRole('button', { name: 'Phone more' }).closest('.ant-spin-spinning'),
    ).toBeNull();
  });
});

// Every client edit on the panel, also of another client, makes an open window read them again.
describe('An open window whose configs are read again', () => {
  const awgInbound = { ...wgInbound, id: 101, protocol: 'amneziawg' } as InboundOption;
  // A CIDR Host draws another address for every read.
  const endpointOf = (read: number) => `198.51.100.${read}:51820`;
  const textOf = (deviceId: string, read: number) => `${deviceId} at ${endpointOf(read)}`;

  function renderWindow(
    Window: typeof ClientQrModal | typeof ClientInfoModal,
    inbound: InboundOption,
    deviceIds: string[],
  ) {
    const reply = (read: number, enabled = true) =>
      new Msg(
        true,
        '',
        deviceIds.map((id) => ({
          ...conf(id, textOf(id, read)),
          inboundId: inbound.id,
          endpoint: endpointOf(read),
          enabled,
        })),
      );
    const pending: ((msg: Msg) => void)[] = [];
    const later = () => new Promise<Msg>((resolve) => pending.push(resolve));
    serve(Promise.resolve(reply(1)), later(), later(), later());
    const queryClient = makeTestQueryClient();
    renderWithProviders(
      <MemoryRouter initialEntries={['/clients']}>
        <Window
          open
          client={{ ...wgClient, inboundIds: [inbound.id] }}
          inboundsById={{ [inbound.id]: inbound }}
          isOnline={false}
          onOpenChange={() => {}}
        />
      </MemoryRouter>,
      { queryClient },
    );
    return {
      reply,
      edit: () => act(() => void queryClient.invalidateQueries({ queryKey: keys.clients.root() })),
      // The first read is answered at once, each next one here.
      answer: (read: number, msg = reply(read)) => pending[read - 2](msg),
    };
  }

  const qrPanels = () => Array.from(document.querySelectorAll<HTMLElement>('.qr-panel'));
  const codesIn = (root: ParentNode) =>
    Array.from(root.querySelectorAll('.qr-code path:last-child'), (path) => path.getAttribute('d'));

  function codeOf(text: string) {
    const { container, unmount } = render(<QrPanel value={text} />);
    const [code] = codesIn(container);
    unmount();
    return code;
  }

  // Takes the open panels through a read that a second edit outdates, with its late answer, then
  // the current read and a failed one.
  async function expectOnlyFreshCodes(
    { edit, answer }: ReturnType<typeof renderWindow>,
    deviceIds: string[],
    exports: HTMLElement[] = [],
  ) {
    const copy = vi.spyOn(ClipboardManager, 'copyText').mockResolvedValue(false);
    const [first, third] = [1, 3].map((read) => deviceIds.map((id) => codeOf(textOf(id, read))));
    const shown = qrPanels();
    // Each panel stays with a spinner in place of its code, and no spinner covers the window.
    const expectNoCode = () => {
      expect(shown.every((panel) => panel.isConnected && panel.hasAttribute('inert'))).toBe(true);
      expect(exports.every((button) => button.hasAttribute('disabled'))).toBe(true);
      expect(document.querySelector('.qr-code svg')).toBeNull();
      const spinners = document.querySelectorAll('.ant-spin-spinning');
      expect(Array.from(spinners, (spinner) => spinner.closest('.qr-panel'))).toEqual(shown);
    };
    expect(codesIn(document)).toEqual(first);

    edit();
    await waitFor(expectNoCode);

    edit();
    answer(2);
    await settleQueries();
    expectNoCode();

    answer(3);
    await waitFor(() => expect(codesIn(document)).toEqual(third));
    expect(shown.every((panel) => panel.isConnected && !panel.hasAttribute('inert'))).toBe(true);
    expect(exports.some((button) => button.hasAttribute('disabled'))).toBe(false);
    fireEvent.click(within(shown[0]).getAllByRole('button', { name: 'Copy' })[0]);
    expect(copy).toHaveBeenLastCalledWith(textOf(deviceIds[0], 3));

    edit();
    answer(4, new Msg(false, 'Obtain Failed: hosts unavailable'));
    expect(await screen.findByText('Obtain Failed: hosts unavailable')).toBeTruthy();
    expect(qrPanels()).toHaveLength(0);
  }

  it.each([
    ['a WireGuard device', wgInbound],
    ['an AmneziaWG config', awgInbound],
  ])('keeps the QR popover of %s open, with a fresh code only', async (_, inbound) => {
    const opened = renderWindow(ClientInfoModal, inbound, ['primary']);
    const opener = await screen.findByRole('button', { name: /QR Code$/ });
    const exports = within(
      opener.closest('.link-row-actions, .config-block-actions') as HTMLElement,
    ).getAllByRole('button', { name: /(Copy|Download|QR Code)$/ });
    expect(exports).toHaveLength(3);
    fireEvent.click(opener);
    await waitFor(() => expect(qrPanels()).toHaveLength(1));

    await expectOnlyFreshCodes(opened, ['primary'], exports);
  });

  it('closes the QR popover of a device disabled meanwhile', async () => {
    const { reply, edit, answer } = renderWindow(ClientInfoModal, wgInbound, ['primary']);
    const opener = await screen.findByRole('button', { name: /QR Code$/ });
    fireEvent.click(opener);
    await waitFor(() => expect(qrPanels()).toHaveLength(1));

    edit();
    answer(2, reply(2, false));
    await waitFor(() => expect(qrPanels()).toHaveLength(0), { timeout: 3000 });
    expect(opener.isConnected && opener.hasAttribute('disabled')).toBe(true);
  });

  // One click selects the whole text.
  it('keeps the text of an expanded AmneziaWG config out of reach until the answer', async () => {
    const { edit, answer } = renderWindow(ClientInfoModal, awgInbound, ['primary']);
    await screen.findByRole('button', { name: /QR Code$/ });
    fireEvent.click(document.querySelector('.config-block .ant-collapse-title')!);
    const text = await screen.findByText(/^primary at /);

    edit();
    await waitFor(() => expect(text.hasAttribute('inert')).toBe(true));

    answer(2);
    await waitFor(() => expect(text.hasAttribute('inert')).toBe(false));
  });

  it.each([
    ['WireGuard', wgInbound, ['primary', 'phone']],
    ['AmneziaWG', awgInbound, ['primary']],
  ])('keeps the QR window open for %s, with fresh codes only', async (_, inbound, deviceIds) => {
    const opened = renderWindow(ClientQrModal, inbound, deviceIds);
    await waitFor(() => expect(qrPanels()).toHaveLength(1));
    const collapsed = document.querySelector('.ant-collapse-header[aria-expanded="false"]');
    if (collapsed) fireEvent.click(collapsed);
    await waitFor(() => expect(qrPanels()).toHaveLength(deviceIds.length));

    await expectOnlyFreshCodes(opened, deviceIds);
  });
});

describe('ClientQrModal tunnel configs', () => {
  it('reports a failed read instead of claiming the client has no links', async () => {
    serve(Promise.resolve(new Msg(false, 'Obtain Failed: hosts unavailable')));
    render(
      <QueryClientProvider client={makeTestQueryClient()}>
        <AntdRootConfig>
          <ThemeProvider>
            <MemoryRouter initialEntries={['/clients']}>
              <ClientQrModal
                open
                client={{ ...wgClient, subId: 'sub-wg' } as ClientRecord}
                inboundsById={{ 201: wgInbound }}
                onOpenChange={() => {}}
              />
            </MemoryRouter>
          </ThemeProvider>
        </AntdRootConfig>
      </QueryClientProvider>,
    );

    expect(await screen.findByText('Obtain Failed: hosts unavailable')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Refresh' })).toBeTruthy();
    expect(screen.queryByText(/No shareable links/)).toBeNull();
  });
});
