import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { beforeEach, expect, it, vi } from 'vitest';

import GroupsPage from '@/pages/groups/GroupsPage';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/pages/groups/HostGroupSelect', () => ({ default: () => null }));

const member = { id: 5, email: 'alice@e', comment: '', group: '', enable: true, inScope: true };

beforeEach(() => {
  vi.mocked(HttpUtil.get).mockImplementation(async (url) => {
    if (url === '/panel/api/clients/groups')
      return new Msg(true, '', [
        { id: 1, name: 'vip', clientCount: 3, hostGroupIds: [], up: 0, down: 0, trafficUsed: 0 },
      ]);
    if (url.startsWith('/panel/api/clients/groups/'))
      return new Msg(true, '', {
        items: [member],
        total: 1,
        page: 1,
        pageSize: 50,
        scopeToken: 'scope',
        maxId: 5,
      });
    return new Msg(true, '', {});
  });
});

const toasts = () =>
  [...document.querySelectorAll('.ant-message-notice')].map((notice) => notice.textContent);

async function openAction(name: RegExp) {
  renderWithProviders(
    <MemoryRouter>
      <GroupsPage />
    </MemoryRouter>,
  );
  const row = await screen.findByRole('row', { name: /vip/ });
  fireEvent.click(within(row).getByRole('button', { name: /more/i }));
  fireEvent.click(await screen.findByRole('menuitem', { name }));
  return within(await screen.findByRole('dialog', {}, { timeout: 5000 }));
}

it('says which clients of the group an adjustment skipped', async () => {
  vi.mocked(HttpUtil.post).mockResolvedValue(
    new Msg(true, '', {
      adjusted: 1,
      skippedCount: 2,
      skipped: [{ email: 'bob@e', reason: 'unlimited expiry' }],
    }),
  );
  const dialog = await openAction(/^Adjust/);
  fireEvent.change(dialog.getAllByRole('spinbutton')[0]!, { target: { value: '5' } });
  fireEvent.click(dialog.getByRole('button', { name: /confirm/i }));
  await waitFor(() => expect(toasts()).toEqual(['1 adjusted, 2 skipped — unlimited expiry']));
});

it('says how many clients were added to the group', async () => {
  vi.mocked(HttpUtil.post).mockResolvedValue(new Msg(true, '', { affected: 1 }));
  const dialog = await openAction(/^Add clients/);
  await dialog.findByText('alice@e');
  fireEvent.click(dialog.getByRole('button', { name: 'Select this page' }));
  fireEvent.click(dialog.getByRole('button', { name: 'Add' }));
  await waitFor(() => expect(toasts()).toEqual(['Added 1 client(s) to vip.']));
});

const openTitles = () =>
  [...document.querySelectorAll<HTMLElement>('.ant-modal-wrap')]
    .filter((wrap) => wrap.style.display !== 'none')
    .map((wrap) => wrap.querySelector('.ant-modal-title, .ant-modal-confirm-title')?.textContent);

// "Delete clients" asks for the size of the group first; a dialog opened meanwhile has the user's attention.
it.each([
  ['Add Group', /^Add Group$/, 'Add Group'],
  ['Edit', /^Edit group$/, 'Edit group "vip"'],
  ['Host rules', /^Host rules$/, 'Host rules'],
  ['Reset traffic', /^Reset traffic$/, 'Reset traffic for group vip?'],
  ['Delete group', /^Delete group/, 'Delete group vip?'],
])('a late reply opens nothing over the %s dialog', async (_, name, title) => {
  let answer!: (msg: Msg) => void;
  const load = vi.mocked(HttpUtil.get).getMockImplementation()!;
  vi.mocked(HttpUtil.get).mockImplementation((url, ...rest) =>
    url.startsWith('/panel/api/clients/groups/')
      ? new Promise<Msg>((resolve) => (answer = resolve))
      : load(url, ...rest),
  );
  renderWithProviders(
    <MemoryRouter>
      <GroupsPage />
    </MemoryRouter>,
  );
  const more = within(await screen.findByRole('row', { name: /vip/ })).getByRole('button', {
    name: /more/i,
  });
  fireEvent.click(more);
  fireEvent.click(await screen.findByRole('menuitem', { name: /^Delete clients/ }));
  await waitFor(() => expect(answer).toBeTypeOf('function'));
  fireEvent.click(
    title === 'Add Group'
      ? screen.getByRole('button', { name })
      : screen.getByRole('menuitem', { name }),
  );
  await waitFor(() => expect(openTitles()).toEqual([title]));
  await act(async () => answer(new Msg(true, '', { items: [], total: 3, scopeToken: 'scope' })));
  expect(openTitles()).toEqual([title]);
});

it('keeps the list when refreshing it fails', async () => {
  const queryClient = makeTestQueryClient();
  renderWithProviders(
    <MemoryRouter>
      <GroupsPage />
    </MemoryRouter>,
    { queryClient },
  );
  await screen.findByRole('row', { name: /vip/ });
  vi.mocked(HttpUtil.get).mockResolvedValue(new Msg(false, 'database is locked'));
  await act(() => queryClient.invalidateQueries());

  expect(await screen.findByText('database is locked')).toBeTruthy();
  expect(screen.getByRole('row', { name: /vip/ })).toBeTruthy();
});
