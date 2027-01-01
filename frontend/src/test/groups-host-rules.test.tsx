import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, expect, it, vi } from 'vitest';

import GroupsPage from '@/pages/groups/GroupsPage';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/pages/groups/HostGroupSelect', () => ({ default: () => null }));

afterEach(() => {
  vi.restoreAllMocks();
});

// The name travelled in the path, where the server reads %2F as a separator and finds no route.
it('saves the host rules of a group with a slash in its name', async () => {
  const group = {
    id: 1,
    name: 'EU/Berlin',
    clientCount: 1,
    hostGroupIds: ['h1'],
    up: 0,
    down: 0,
    trafficUsed: 0,
  };
  vi.spyOn(HttpUtil, 'get').mockImplementation(
    async (url) => new Msg(true, '', url === '/panel/api/clients/groups' ? [group] : []),
  );
  const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', { affected: 1 }));
  renderWithProviders(
    <MemoryRouter>
      <GroupsPage />
    </MemoryRouter>,
  );

  await screen.findByText('EU/Berlin');
  fireEvent.click(screen.getAllByRole('button', { name: 'Host rules: EU/Berlin' })[0]);
  fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Save' }));

  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(
      '/panel/api/clients/groups/rename',
      { oldName: 'EU/Berlin', newName: 'EU/Berlin', hostGroupIds: ['h1'] },
      expect.anything(),
    ),
  );
});
