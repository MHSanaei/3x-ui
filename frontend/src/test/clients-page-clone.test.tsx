import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';

import '@/pages/clients/ClientFormModal';
import '@/pages/clients/ClientInfoModal';
import '@/pages/clients/ClientQrModal';
import ClientsPage from '@/pages/clients/ClientsPage';
import { ClipboardManager, HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const API = '/panel/api/clients';
const rows = [
  { id: 1, email: 'first@example.test', enable: true, totalGB: 1024 ** 3 },
  { id: 2, email: 'second@example.test', enable: true, totalGB: 1024 ** 3 },
];
const exactQuota = 11_505_016_832;

function hydrated(row: (typeof rows)[number], totalGB = exactQuota) {
  return new Msg(true, '', {
    client: { ...row, totalGB, clientHostRuleIds: [21, 999] },
    inboundIds: [4],
    externalLinks: [{ id: 1, kind: 'subscription', value: 'https://example.test/customer-token' }],
  });
}

function withComment(comment: string) {
  return new Msg(true, '', { client: { ...rows[0]!, comment }, inboundIds: [4] });
}

function deferHydration() {
  let resolve!: (msg: Msg) => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<Msg>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const vlessInbound = { id: 4, port: 443, tag: 'vless-4', protocol: 'vless', enable: true };

function renderPage(
  readClient: (email: string) => Promise<Msg>,
  ...inbounds: Record<string, unknown>[]
) {
  localStorage.removeItem('clientsFilterState');
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
    if (url.startsWith(API + '/list/paged?')) {
      return new Msg(true, '', { items: rows, page: 1, pageSize: 25, total: 2, filtered: 2 });
    }
    if (url.startsWith(API + '/get/'))
      return readClient(decodeURIComponent(url.split('/').at(-1)!));
    if (url === '/panel/api/setting/all') return new Msg(true, '', {});
    if (url === '/panel/api/inbounds/options')
      return new Msg(true, '', inbounds.length > 0 ? inbounds : [vlessInbound]);
    return new Msg(true, '', []);
  });
  const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url === '/panel/api/setting/defaultSettings') return new Msg(true, '', { pageSize: 25 });
    if (url === '/panel/api/setting/all') return new Msg(true, '', {});
    return new Msg(true, '', []);
  });
  renderWithProviders(
    <MemoryRouter initialEntries={['/panel/clients']}>
      <ConfigProvider theme={{ token: { motion: false } }}>
        <ClientsPage />
      </ConfigProvider>
    </MemoryRouter>,
  );
  return post;
}

async function rowAction(index: number, name: 'Clone' | 'Edit' | 'Client Information' | 'QR Code') {
  const row = await screen.findByRole('row', { name: new RegExp(rows[index]!.email) });
  return within(row).getByRole('button', { name });
}

function quota(dialog: HTMLElement) {
  return within(dialog).getByRole<HTMLInputElement>('spinbutton', { name: 'Traffic Limit (GB)' })
    .value;
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('Clients page clone actions', () => {
  it.each(['missing', 'rejected'])(
    'shows an error and opens no form when hydration is %s',
    async (failure) => {
      const pending = deferHydration();
      renderPage(() => pending.promise);
      fireEvent.click(await rowAction(0, 'Clone'));
      await act(async () => {
        if (failure === 'missing') pending.resolve(new Msg(false, '', null));
        else pending.reject(new Error('connection failed'));
      });
      expect(await screen.findByText('Something went wrong')).toBeTruthy();
      expect(screen.queryByRole('dialog')).toBeNull();
    },
  );

  it.each([
    { description: 'missing inbound IDs', action: 'Clone', obj: { client: rows[0]! } },
    { description: 'missing client', action: 'Edit', obj: { inboundIds: [4] } },
    {
      description: 'invalid inbound IDs',
      action: 'Clone',
      obj: { client: rows[0]!, inboundIds: [4, 'invalid'] },
    },
  ] as const)(
    'rejects a successful $action response with $description',
    async ({ action, obj }) => {
      renderPage(async () => new Msg(true, '', obj));
      fireEvent.click(await rowAction(0, action));
      expect(await screen.findByText('Something went wrong')).toBeTruthy();
      expect(screen.queryByRole('dialog')).toBeNull();
    },
  );

  it('keeps the active clone cancellable when a later Edit response is malformed', async () => {
    renderPage(async (email) =>
      email === rows[0]!.email ? hydrated(rows[0]!) : new Msg(true, '', { client: rows[1]! }),
    );
    fireEvent.click(await rowAction(0, 'Clone'));
    const dialog = await screen.findByRole('dialog');

    fireEvent.click(await rowAction(1, 'Edit'));
    expect(await screen.findByText('Something went wrong')).toBeTruthy();
    expect(screen.getByRole('dialog')).toBe(dialog);
    expect(quota(dialog)).toBe('10.71');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('accepts null inbound IDs and a legacy numeric keepalive from a successful response', async () => {
    renderPage(
      async () =>
        new Msg(true, '', {
          client: { ...rows[0]!, totalGB: exactQuota, keepAlive: 70_000 },
          inboundIds: null,
        }),
    );
    fireEvent.click(await rowAction(0, 'Clone'));
    const dialog = await screen.findByRole('dialog');
    expect(quota(dialog)).toBe('10.71');
    expect(within(dialog).queryByRole('button', { name: 'Remove vless-4' })).toBeNull();
    expect(screen.queryByText('Something went wrong')).toBeNull();
  });

  it.each(['Add', 'Edit', 'Clone'] as const)(
    'ignores a malformed response after a newer %s intent',
    async (latest) => {
      const older = deferHydration();
      renderPage(async (email) => (email === rows[0]!.email ? older.promise : hydrated(rows[1]!)));
      fireEvent.click(await rowAction(0, 'Clone'));
      fireEvent.click(
        latest === 'Add'
          ? screen.getByRole('button', { name: 'Add Clients' })
          : await rowAction(1, latest),
      );
      const dialog = await screen.findByRole('dialog');
      expect(quota(dialog)).toBe(latest === 'Add' ? '0' : '10.71');

      await act(async () => older.resolve(new Msg(true, '', { client: rows[0]! })));
      expect(screen.getByRole('dialog')).toBe(dialog);
      expect(screen.queryByText('Something went wrong')).toBeNull();
      fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    },
  );

  it('uses the latest clone and creates it with the quota shown by that hydrated source', async () => {
    const first = deferHydration();
    const second = deferHydration();
    const post = renderPage((email) => (email === rows[0]!.email ? first.promise : second.promise));
    const user = userEvent.setup();
    fireEvent.click(await rowAction(0, 'Clone'));
    const clone = await rowAction(1, 'Clone');
    clone.focus();
    await user.keyboard('{Enter}');

    await act(async () => second.resolve(hydrated(rows[1]!)));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Add Client')).toBeTruthy();
    expect(quota(dialog)).toBe('10.71');
    await act(async () => first.resolve(hydrated(rows[0]!, 2 * 1024 ** 3)));
    expect(quota(dialog)).toBe('10.71');

    fireEvent.click(within(dialog).getByRole('button', { name: 'Create' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith(
        API + '/add',
        expect.objectContaining({
          inboundIds: [4],
          client: expect.objectContaining({ totalGB: exactQuota, clientHostRuleIds: [21, 999] }),
        }),
        expect.anything(),
      ),
    );
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(post.mock.calls.some(([url]) => url.endsWith('/externalLinks'))).toBe(false);
  });

  it('keeps an Add intent after stale Edit and Clone responses, and invalidates a pending Clone on close', async () => {
    const first = deferHydration();
    const second = deferHydration();
    const third = deferHydration();
    const readClient = vi
      .fn<(email: string) => Promise<Msg>>()
      .mockReturnValueOnce(first.promise)
      .mockReturnValueOnce(second.promise)
      .mockReturnValueOnce(third.promise);
    renderPage(readClient);
    fireEvent.click(await rowAction(0, 'Edit'));
    fireEvent.click(await rowAction(1, 'Clone'));
    fireEvent.click(screen.getByRole('button', { name: 'Add Clients' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Add Client')).toBeTruthy();

    await act(async () => {
      first.resolve(hydrated(rows[0]!));
      second.resolve(hydrated(rows[1]!));
    });
    expect(screen.getByRole('dialog')).toBe(dialog);
    expect(quota(dialog)).toBe('0');

    fireEvent.click(await rowAction(1, 'Clone'));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await act(async () => third.resolve(hydrated(rows[1]!)));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    fireEvent.click(screen.getByRole('button', { name: 'Add Clients' }));
    expect(quota(await screen.findByRole('dialog'))).toBe('0');
  });

  it('opens a hydrated clone from the mobile card menu', async () => {
    const matchMedia = window.matchMedia.bind(window);
    vi.spyOn(window, 'matchMedia').mockImplementation((query) => {
      const media = matchMedia(query);
      if (query === '(max-width: 768px)') Object.defineProperty(media, 'matches', { value: true });
      return media;
    });
    renderPage(async () => hydrated(rows[0]!));
    const email = await screen.findByText(rows[0]!.email);
    const card = email.closest<HTMLElement>('.client-card');
    expect(card).not.toBeNull();
    fireEvent.click(within(card!).getByRole('button', { name: /^more$/i }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Clone' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Add Client')).toBeTruthy();
    expect(quota(dialog)).toBe('10.71');
  });

  it('clears a cancelled clone before opening a plain Add form', async () => {
    renderPage(async () => hydrated(rows[0]!));
    fireEvent.click(await rowAction(0, 'Clone'));
    const clone = await screen.findByRole('dialog');
    expect(quota(clone)).toBe('10.71');
    fireEvent.click(within(clone).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());

    fireEvent.click(screen.getByRole('button', { name: 'Add Clients' }));
    expect(quota(await screen.findByRole('dialog'))).toBe('0');
  });

  it('applies Edit only after its hydration succeeds and ignores an older clone', async () => {
    const clone = deferHydration();
    const edit = deferHydration();
    renderPage((email) => (email === rows[0]!.email ? clone.promise : edit.promise));
    fireEvent.click(await rowAction(0, 'Clone'));
    fireEvent.click(await rowAction(1, 'Edit'));
    await act(async () => clone.resolve(hydrated(rows[0]!)));
    expect(screen.queryByRole('dialog')).toBeNull();
    await act(async () => edit.resolve(hydrated(rows[1]!, 2 * 1024 ** 3)));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Edit Client')).toBeTruthy();
    expect(quota(dialog)).toBe('2');
  });
});

const dialogTitles = () =>
  screen
    .queryAllByRole('dialog')
    .map((dialog) => dialog.querySelector('.ant-modal-title')?.textContent ?? '');

describe('Clients page dialog order', () => {
  it.each(['Edit', 'Clone'] as const)('drops a pending Info once %s opens', async (form) => {
    const info = deferHydration();
    renderPage((email) =>
      email === rows[0]!.email ? info.promise : Promise.resolve(hydrated(rows[1]!)),
    );
    fireEvent.click(await rowAction(0, 'Client Information'));
    fireEvent.click(await rowAction(1, form));
    await screen.findByRole('dialog');
    const formTitle = form === 'Edit' ? 'Edit Client' : 'Add Client';
    expect(dialogTitles()).toEqual([formTitle]);

    await act(async () => info.resolve(hydrated(rows[0]!)));
    expect(dialogTitles()).toEqual([formTitle]);
  });

  it.each([
    ['Edit', 'Client Information'],
    ['Clone', 'QR Code'],
  ] as const)('drops a pending %s once %s opens', async (form, view) => {
    const pendingForm = deferHydration();
    renderPage((email) =>
      email === rows[0]!.email ? pendingForm.promise : Promise.resolve(hydrated(rows[1]!)),
    );
    fireEvent.click(await rowAction(0, form));
    fireEvent.click(await rowAction(1, view));
    await screen.findByRole('dialog');
    expect(dialogTitles()).toEqual([`${view} — ${rows[1]!.email}`]);

    await act(async () => pendingForm.resolve(hydrated(rows[0]!)));
    expect(dialogTitles()).toEqual([`${view} — ${rows[1]!.email}`]);
    expect(screen.queryByText('Something went wrong')).toBeNull();
  });

  it('drops a pending Info after its newer form is cancelled', async () => {
    const info = deferHydration();
    renderPage((email) =>
      email === rows[0]!.email ? info.promise : Promise.resolve(hydrated(rows[1]!)),
    );
    fireEvent.click(await rowAction(0, 'Client Information'));
    fireEvent.click(await rowAction(1, 'Clone'));
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());

    await act(async () => info.resolve(hydrated(rows[0]!)));
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('shares one read between Info and QR of a client but never with its strict Edit read', async () => {
    const display = deferHydration();
    const readClient = vi
      .fn<(email: string) => Promise<Msg>>()
      .mockReturnValueOnce(display.promise)
      .mockResolvedValueOnce(new Msg(true, '', { client: rows[0]!, inboundIds: [4, 'invalid'] }));
    renderPage(readClient);
    fireEvent.click(await rowAction(0, 'Client Information'));
    fireEvent.click(await rowAction(0, 'QR Code'));
    expect(readClient).toHaveBeenCalledTimes(1);

    fireEvent.click(await rowAction(0, 'Edit'));
    expect(await screen.findByText('Something went wrong')).toBeTruthy();
    expect(readClient).toHaveBeenCalledTimes(2);
    await act(async () => display.resolve(hydrated(rows[0]!)));
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('drops a pending Info once the filter drawer opens', async () => {
    const info = deferHydration();
    renderPage(() => info.promise);
    fireEvent.click(await rowAction(0, 'Client Information'));
    fireEvent.click(screen.getByRole('button', { name: 'Filter' }));
    await screen.findByText('Filter clients');

    await act(async () => info.resolve(hydrated(rows[0]!)));
    expect(screen.queryByText(`Client Information — ${rows[0]!.email}`)).toBeNull();
    expect(document.querySelector('.ant-drawer-open')).not.toBeNull();
  });

  it.each(['an Edit save', 'an enable change'] as const)(
    'reads Info again after %s instead of joining the read from before it',
    async (mutation) => {
      const before = deferHydration();
      const after = deferHydration();
      const readClient = vi
        .fn<(email: string) => Promise<Msg>>()
        .mockReturnValueOnce(before.promise);
      // The form reads its client; the enable switch does not.
      if (mutation === 'an Edit save') readClient.mockResolvedValueOnce(hydrated(rows[0]!));
      readClient.mockReturnValueOnce(after.promise);
      const reads = mutation === 'an Edit save' ? 3 : 2;
      const post = renderPage(readClient);
      const saved = () => post.mock.calls.some(([url]) => url.startsWith(API + '/update/'));
      fireEvent.click(await rowAction(0, 'Client Information'));
      if (mutation === 'an Edit save') {
        fireEvent.click(await rowAction(0, 'Edit'));
        const form = await screen.findByRole('dialog');
        fireEvent.click(within(form).getByRole('button', { name: 'Save' }));
        await waitFor(() => expect(saved()).toBe(true));
        await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
      } else {
        const row = await screen.findByRole('row', { name: new RegExp(rows[0]!.email) });
        const toggle = within(row).getByRole('switch');
        fireEvent.click(toggle);
        await waitFor(() => expect(saved()).toBe(true));
        await waitFor(() => expect(toggle.className).not.toMatch(/ant-switch-loading/));
      }

      fireEvent.click(await rowAction(0, 'Client Information'));
      expect(readClient).toHaveBeenCalledTimes(reads);
      await act(async () => before.resolve(withComment('read before the change')));
      expect(screen.queryByRole('dialog')).toBeNull();

      // The older read settling must not drop the newer one, so this click joins it.
      fireEvent.click(await rowAction(0, 'Client Information'));
      expect(readClient).toHaveBeenCalledTimes(reads);
      await act(async () => after.resolve(withComment('read after the change')));
      const dialog = await screen.findByRole('dialog');
      expect(within(dialog).getByText('read after the change')).toBeTruthy();
      expect(within(dialog).queryByText('read before the change')).toBeNull();
    },
  );

  it('reads Info again after an explicit Refresh instead of joining the read from before it', async () => {
    const before = deferHydration();
    const after = deferHydration();
    const readClient = vi
      .fn<(email: string) => Promise<Msg>>()
      .mockReturnValueOnce(before.promise)
      .mockReturnValueOnce(after.promise);
    renderPage(readClient);
    fireEvent.click(await rowAction(0, 'Client Information'));

    // Refresh is offered once the list fails to load, here for a new search.
    const get = vi.mocked(HttpUtil.get);
    const load = get.getMockImplementation()!;
    get.mockImplementation(async (url, ...rest) =>
      url.startsWith(API + '/list/paged?') ? new Msg(false, 'list failed') : load(url, ...rest),
    );
    fireEvent.change(screen.getByRole('textbox', { name: /search/i }), {
      target: { value: 'a' },
    });
    const refresh = await screen.findByRole('button', { name: 'Refresh' });
    get.mockImplementation(load);
    fireEvent.click(refresh);

    fireEvent.click(await rowAction(0, 'Client Information'));
    expect(readClient).toHaveBeenCalledTimes(2);
    await act(async () => before.resolve(withComment('read before the refresh')));
    expect(screen.queryByRole('dialog')).toBeNull();

    // The older read settling must not drop the newer one, so this click joins it.
    fireEvent.click(await rowAction(0, 'Client Information'));
    expect(readClient).toHaveBeenCalledTimes(2);
    await act(async () => after.resolve(withComment('read after the refresh')));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('read after the refresh')).toBeTruthy();
    expect(within(dialog).queryByText('read before the refresh')).toBeNull();
  });

  it('lets the enable switch save while an Info read is pending', async () => {
    const post = renderPage(() => deferHydration().promise);
    fireEvent.click(await rowAction(0, 'Client Information'));
    const row = await screen.findByRole('row', { name: new RegExp(rows[0]!.email) });
    fireEvent.click(within(row).getByRole('switch'));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith(
        `${API}/update/${encodeURIComponent(rows[0]!.email)}`,
        { enable: false },
        expect.anything(),
      ),
    );
  });
});

describe('Clients page tunnel configs', () => {
  it.each(['Client Information', 'QR Code'] as const)(
    '%s builds them for the hosts the server lists for the client',
    async (view) => {
      const client = {
        ...rows[0]!,
        privateKey: 'clientPrivateKey==',
        publicKey: 'clientPublicKey==',
        allowedIPs: '10.0.0.2/32',
      };
      const tunnelEndpoints = {
        4: [
          { dest: 'own.example.test', port: 443 },
          { dest: 'second.example.test', port: 8443 },
        ],
      };
      renderPage(async () => new Msg(true, '', { client, inboundIds: [4], tunnelEndpoints }), {
        id: 4,
        port: 51820,
        tag: 'wg-4',
        remark: 'WG',
        protocol: 'wireguard',
        enable: true,
        wgPublicKey: 'serverPublicKey==',
      });
      fireEvent.click(await rowAction(0, view));
      const dialog = await screen.findByRole('dialog');
      expect(await within(dialog).findByText('WG - own.example.test:443')).toBeTruthy();
      expect(within(dialog).getByText('WG - second.example.test:8443')).toBeTruthy();
    },
  );
});

describe('Clients page tunnel keys', () => {
  it.each(['Client Information', 'QR Code'] as const)(
    '%s offers the key of the tunnel, not the one of the record',
    async (view) => {
      const copied: string[] = [];
      vi.spyOn(ClipboardManager, 'copyText').mockImplementation(async (text) => {
        copied.push(String(text));
        return true;
      });
      const client = { ...rows[0]!, privateKey: 'recordKey==', allowedIPs: '10.0.0.2/32' };
      const tunnelPeers = { 4: { privateKey: 'tunnelKey==', publicKey: 'tunnelPublicKey==' } };
      renderPage(async () => new Msg(true, '', { client, inboundIds: [4], tunnelPeers }), {
        id: 4,
        port: 51820,
        tag: 'awg-4',
        remark: 'AWG',
        protocol: 'amneziawg',
        enable: true,
        awgServer: { publicKey: 'serverPublicKey==' },
      });
      fireEvent.click(await rowAction(0, view));
      const dialog = await screen.findByRole('dialog');
      // The QR canvas is a copy button too, and copies an image.
      for (const copy of await within(dialog).findAllByRole('button', { name: 'Copy' })) {
        if (copy.tagName === 'BUTTON') fireEvent.click(copy);
      }
      await waitFor(() => expect(copied.join('\n')).toContain('PrivateKey = '));
      expect(copied.join('\n')).toContain('PrivateKey = tunnelKey==');
    },
  );
});

describe('Clients page save retry', () => {
  // The links are saved in a request of their own, so it can fail after the client was saved.
  function failFirstLinksSave(post: ReturnType<typeof renderPage>) {
    const answer = post.getMockImplementation()!;
    let failed = false;
    post.mockImplementation(async (url, ...rest) => {
      if (url.endsWith('/externalLinks') && !failed) {
        failed = true;
        return new Msg(false, 'links refused', null);
      }
      return answer(url, ...rest);
    });
  }

  const writes = (post: ReturnType<typeof renderPage>) =>
    post.mock.calls
      .map(([url]) => decodeURIComponent(url.slice(API.length)))
      .filter((path) => /^\/(add$|update\/)|\/(attach|detach|externalLinks)$/.test(path));

  it('goes on under the new email after a rename', async () => {
    const post = renderPage(async () => hydrated(rows[0]!));
    failFirstLinksSave(post);
    fireEvent.click(await rowAction(0, 'Edit'));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getByDisplayValue(rows[0]!.email), {
      target: { value: 'renamed@example.test' },
    });
    const save = within(dialog).getByRole('button', { name: 'Save' });
    fireEvent.click(save);
    await waitFor(() => expect(writes(post)).toHaveLength(2));
    await waitFor(() => expect(save.className).not.toContain('loading'));
    fireEvent.click(save);
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());

    expect(writes(post)).toEqual([
      '/update/first@example.test',
      '/renamed@example.test/externalLinks',
      '/update/renamed@example.test',
      '/renamed@example.test/externalLinks',
    ]);
  });

  it('does not create a client twice', async () => {
    const post = renderPage(async () => hydrated(rows[0]!));
    failFirstLinksSave(post);
    fireEvent.click(await screen.findByRole('button', { name: 'Add Clients' }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText('Email'), {
      target: { value: 'new@example.test' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Select all' }));
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Links' }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Add External Subscription' }));
    fireEvent.change(await within(dialog).findByPlaceholderText(/^https/), {
      target: { value: 'https://example.test/token' },
    });
    const save = within(dialog).getByRole('button', { name: 'Create' });
    fireEvent.click(save);
    await waitFor(() => expect(writes(post)).toHaveLength(2));
    await waitFor(() => expect(save.className).not.toContain('loading'));
    fireEvent.click(save);
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());

    expect(writes(post)).toEqual([
      '/add',
      '/new@example.test/externalLinks',
      '/update/new@example.test',
      '/new@example.test/externalLinks',
    ]);
  });
});

describe('Clients page save into a new inbound', () => {
  const amnezia = { id: 4, port: 51820, tag: 'awg-4', protocol: 'amneziawg', enable: true };
  const vlessOn = (id: number) => ({ ...vlessInbound, id, port: 440 + id, tag: `vless-${id}` });

  // The writes of a save: path, and what the body has of the values in question.
  const saves = (post: ReturnType<typeof renderPage>) =>
    post.mock.calls
      .filter(([url]) => /\/(update\/|[^/]+\/(attach|detach)$)/.test(url))
      .map(([url, body]) => {
        const { client, inboundIds, ...own } = (body ?? {}) as Record<string, unknown>;
        const { keepAlive, forwardedPorts } = (client ?? own) as Record<string, unknown>;
        return [decodeURIComponent(url.slice(API.length)), inboundIds, keepAlive, forwardedPorts];
      });

  const openEdit = async (
    client: Record<string, unknown>,
    inboundIds: number[],
    ...extra: Record<string, unknown>[]
  ) => {
    const post = renderPage(
      async () =>
        new Msg(true, '', { client: { ...rows[0]!, subId: 's1', ...client }, inboundIds }),
      amnezia,
      ...extra,
    );
    fireEvent.click(await rowAction(0, 'Edit'));
    return { post, dialog: await screen.findByRole('dialog') };
  };

  const saveForm = async (dialog: HTMLElement) => {
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  };

  // A new inbound checks the client as it is stored by then, so the edit that makes it fit has to be first.
  it('saves the client before the new inbound gets it, with the values entered for it', async () => {
    const { post, dialog } = await openEdit({}, []);
    fireEvent.change(within(dialog).getByDisplayValue(rows[0]!.email), {
      target: { value: 'renamed@example.test' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Select all' }));
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Credentials' }));
    fireEvent.change(await within(dialog).findByLabelText('Keepalive (seconds)'), {
      target: { value: '15' },
    });
    await saveForm(dialog);

    expect(saves(post)).toEqual([
      [`/update/${rows[0]!.email}`, undefined, 15, ''],
      ['/renamed@example.test/attach', [4], 15, ''],
    ]);
  });

  // 0 is the client without its inbounds: one it leaves must not refuse values meant for the others.
  it('keeps an inbound the client leaves out of the edit', async () => {
    const { post, dialog } = await openEdit({ keepAlive: 25 }, [7, 8], vlessOn(7), vlessOn(8));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Select all' }));
    const picked = within(dialog).getByText(/vless-8/);
    fireEvent.click(
      picked
        .closest('.ant-select-selection-item')!
        .querySelector('.ant-select-selection-item-remove')!,
    );
    await saveForm(dialog);

    expect(saves(post)).toEqual([
      [`/update/${rows[0]!.email}?inboundIds=0,7`, undefined, 25, ''],
      [`/${rows[0]!.email}/attach`, [4], 25, ''],
      [`/${rows[0]!.email}/detach`, [8], undefined, undefined],
    ]);
  });
});

describe('Clients page port forwards', () => {
  const awg = (id: number) => ({
    id,
    port: 51820 + id,
    tag: `awg-${id}`,
    protocol: 'amneziawg',
    enable: true,
  });

  // The form shows the forwards of one of them only, so unchanged ones must not reach another.
  it.each([
    ['unchanged while an AmneziaWG inbound keeps its own', undefined, undefined],
    ['changed for all of them', '9090', '9090'],
  ])('sends them %s', async (_, typed, sent) => {
    const post = renderPage(
      async () =>
        new Msg(true, '', {
          client: { ...rows[0]!, subId: 's1', forwardedPorts: '8080' },
          inboundIds: [1],
        }),
      awg(1),
      awg(2),
    );
    fireEvent.click(await rowAction(0, 'Edit'));
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Select all' }));
    if (typed) {
      fireEvent.click(within(dialog).getByRole('tab', { name: 'Credentials' }));
      fireEvent.change(await within(dialog).findByDisplayValue('8080'), {
        target: { value: typed },
      });
    }
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());

    const bodies = post.mock.calls
      .filter(([url]) => /\/(update\/|[^/]+\/attach$)/.test(url))
      .map(([, body]) => body as Record<string, unknown>)
      .map((body) => (body.client ?? body) as Record<string, unknown>);
    expect(bodies.map((client) => client.forwardedPorts)).toEqual([sent, sent]);
  });
});
