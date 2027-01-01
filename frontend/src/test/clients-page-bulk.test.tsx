import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import ClientsPage from '@/pages/clients/ClientsPage';
import { renderWithProviders } from './test-utils';

const ALICE = 'alice@example.test';
const BOB = 'bob@example.test';
const REFUSED = 'the server said no';

type Reply = { success: boolean; msg: string; obj: unknown };
const ok = (obj: unknown, msg = ''): Reply => ({ success: true, msg, obj });

let replies: Record<string, () => Reply | Promise<Reply>>;
let nodes: { id: number; name: string }[];

function answer(path: string): Reply | Promise<Reply> {
  const own = Object.keys(replies).find((prefix) => path.startsWith(prefix));
  if (own) return replies[own]();
  if (path.startsWith('/panel/api/clients/list/paged')) {
    const items = [ALICE, BOB].map((email, i) => ({ id: i + 1, email, enable: true }));
    return ok({ items, page: 1, pageSize: 25, total: 2, filtered: 2 });
  }
  if (path === '/panel/api/nodes/list') return ok(nodes);
  if (path === '/panel/api/setting/defaultSettings') return ok({ pageSize: 25 });
  return ok([]);
}

async function renderPage() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(
        input instanceof Request ? input.url : String(input),
        'http://panel.test',
      );
      return new Response(JSON.stringify(await answer(url.pathname)), {
        headers: { 'Content-Type': 'application/json' },
      });
    }),
  );
  renderWithProviders(
    <MemoryRouter initialEntries={['/panel/clients']}>
      <ConfigProvider theme={{ token: { motion: false } }}>
        <ClientsPage />
      </ConfigProvider>
    </MemoryRouter>,
  );
  await screen.findByText(ALICE);
}

const rowBox = (email: string) =>
  within(screen.getByRole('row', { name: new RegExp(email) })).getByRole('checkbox');

const selected = () => [ALICE, BOB].filter((email) => (rowBox(email) as HTMLInputElement).checked);

const toasts = () =>
  [...document.querySelectorAll('.ant-message-notice')].map((el) => el.textContent);

async function confirmDialog(button: string) {
  const dialog = await screen.findByRole('dialog');
  fireEvent.click(within(dialog).getByRole('button', { name: button }));
}

const toolbar = () => within(document.querySelector<HTMLElement>('.card-toolbar')!);

async function bulkMenu(item: string) {
  fireEvent.click(toolbar().getByRole('button', { name: 'more' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: item }));
}

describe('Clients page bulk actions', () => {
  beforeEach(() => {
    vi.restoreAllMocks();
    localStorage.clear();
    replies = {};
    nodes = [];
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('keeps the selection and says why once when a bulk delete is refused', async () => {
    replies['/panel/api/clients/bulkDel'] = () => ({
      success: false,
      msg: REFUSED,
      obj: { deleted: 0 },
    });
    await renderPage();
    fireEvent.click(rowBox(ALICE));
    fireEvent.click(toolbar().getByRole('button', { name: 'Delete' }));
    await confirmDialog('Delete');

    await waitFor(() => expect(toasts()).toEqual([REFUSED]));
    expect(selected()).toEqual([ALICE]);
  });

  it('keeps the selection and says why once when a bulk disable is refused', async () => {
    replies['/panel/api/clients/bulkDisable'] = () => ({ success: false, msg: REFUSED, obj: null });
    await renderPage();
    fireEvent.click(rowBox(ALICE));
    await bulkMenu('Disable');
    await confirmDialog('Confirm');

    await waitFor(() => expect(toasts()).toEqual([REFUSED]));
    expect(selected()).toEqual([ALICE]);
  });

  it('leaves a client selected after the request was sent in the selection', async () => {
    let reply: (value: Reply) => void = () => {};
    const pending = new Promise<Reply>((resolve) => {
      reply = resolve;
    });
    replies['/panel/api/clients/bulkDisable'] = () => pending;
    await renderPage();
    fireEvent.click(rowBox(ALICE));
    await bulkMenu('Disable');
    await confirmDialog('Confirm');
    fireEvent.click(rowBox(BOB));
    await act(async () => reply(ok({ changed: 1, skipped: [] })));

    await waitFor(() => expect(selected()).toEqual([BOB]));
  });

  it('shows one message for a deleted client', async () => {
    replies['/panel/api/clients/del/'] = () => ok(null, 'Inbound client has been deleted.');
    await renderPage();
    const row = screen.getByRole('row', { name: new RegExp(ALICE) });
    fireEvent.click(within(row).getByRole('button', { name: 'Delete' }));
    await confirmDialog('Delete');

    await waitFor(() => expect(toasts()).toEqual(['Client deleted']));
  });

  it('shows and clears the node filter that is narrowing the list', async () => {
    nodes = [{ id: 7, name: 'Frankfurt' }];
    localStorage.setItem('clientsFilterState', JSON.stringify({ filters: { nodeIds: [0, 7] } }));
    await renderPage();
    const chip = await screen.findByText('Frankfurt');
    expect(screen.getByText('Local (this panel)')).toBeTruthy();

    fireEvent.click(chip.querySelector('.ant-tag-close-icon')!);
    await waitFor(() => expect(screen.queryByText('Frankfurt')).toBeNull());
    expect(screen.getByText('Local (this panel)')).toBeTruthy();
  });

  // The node filter is turned into inbound ids here, which needs the list of inbounds.
  it('says that the inbounds did not load instead of finding no clients on the node', async () => {
    const asked = () =>
      vi
        .mocked(fetch)
        .mock.calls.map(([input]) => String(input instanceof Request ? input.url : input))
        .filter((url) => url.includes('/clients/list/paged'))
        .map((url) => new URL(url, 'http://panel.test').searchParams.get('inbound'));
    let inbounds: Reply = { success: false, msg: REFUSED, obj: null };
    replies['/panel/api/inbounds/options'] = () => inbounds;
    localStorage.setItem('clientsFilterState', JSON.stringify({ filters: { nodeIds: [7] } }));
    const page = renderPage();

    expect(await screen.findByText(REFUSED)).toBeTruthy();
    expect(asked()).toEqual([]);

    inbounds = ok([
      { id: 4, nodeId: 7, port: 443, tag: 'vless-4', protocol: 'vless', enable: true },
    ]);
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await page;
    expect(screen.queryByText(REFUSED)).toBeNull();
    expect(asked()).toEqual(['4']);
  });

  it.each([
    ['Attach', '/panel/api/clients/bulkAttach', { attached: [ALICE], skipped: [], errors: [] }],
    ['Detach', '/panel/api/clients/bulkDetach', { detached: [ALICE], skipped: [], errors: [] }],
  ])('keeps the %s dialog open until its request is answered', async (name, path, result) => {
    let reply: ((value: Reply) => void) | undefined;
    replies[path] = () =>
      new Promise<Reply>((resolve) => {
        reply = resolve;
      });
    replies['/panel/api/inbounds/options'] = () =>
      ok([{ id: 4, port: 443, tag: 'vless-4', protocol: 'vless', enable: true }]);
    await renderPage();
    fireEvent.click(rowBox(ALICE));
    fireEvent.click(toolbar().getByRole('button', { name: 'more' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: new RegExp(`^${name}`) }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Select all' }));
    fireEvent.click(dialog.querySelector('.ant-modal-footer .ant-btn-primary')!);

    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(reply).toBeDefined());
    expect(screen.queryByRole('dialog')).toBe(dialog);
    await act(async () => reply!(ok(result)));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('lets a filter on a node that is gone be changed in the drawer', async () => {
    localStorage.setItem('clientsFilterState', JSON.stringify({ filters: { nodeIds: [7] } }));
    await renderPage();
    expect(screen.getByText('#7')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /^filter/i }));
    const drawer = await screen.findByRole('dialog');
    expect(within(drawer).getByLabelText('Nodes')).toBeTruthy();
  });
});
