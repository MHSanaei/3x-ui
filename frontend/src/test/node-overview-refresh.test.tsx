import { act, fireEvent, screen, within } from '@testing-library/react';
import { expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import NodesPage from '@/pages/nodes/NodesPage';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

it('keeps node actions and the current filter after an overview refresh fails', async () => {
  const counts = {
    inboundCount: 0,
    clientCount: 0,
    activeCount: 0,
    disabledCount: 0,
    depletedCount: 0,
    onlineCount: 0,
  };
  let available = true;
  const get = vi.spyOn(HttpUtil, 'get').mockImplementation(async (path) => {
    if (path !== '/panel/api/nodes/overview') return new Msg(true, '', {});
    return available
      ? new Msg(true, '', {
          nodes: [{ id: 1, name: 'edge-one', enable: true, status: 'online' }],
          master: { counts },
          fleet: counts,
        })
      : new Msg(false, 'Overview unavailable');
  });
  const queryClient = makeTestQueryClient();
  try {
    renderWithProviders(<NodesPage />, { queryClient });
    const search = await screen.findByRole('searchbox');
    fireEvent.change(search, { target: { value: 'edge' } });
    const row = screen.getByRole('row', { name: /edge-one/ });

    available = false;
    await act(async () => queryClient.refetchQueries({ queryKey: keys.nodes.overview() }));
    expect(await screen.findByText('Overview unavailable')).toBeTruthy();
    expect(screen.getByRole('searchbox')).toBe(search);
    expect((search as HTMLInputElement).value).toBe('edge');
    expect(within(row).getByRole('button', { name: 'Edit' })).toBeTruthy();
  } finally {
    get.mockRestore();
  }
});

it('summarises the fleet in a card: disabled nodes count as neither online nor offline, and no online clients shows no online figure', async () => {
  const counts = {
    inboundCount: 0,
    clientCount: 0,
    activeCount: 0,
    disabledCount: 0,
    depletedCount: 0,
    onlineCount: 0,
  };
  const get = vi.spyOn(HttpUtil, 'get').mockImplementation(async (path) => {
    if (path !== '/panel/api/nodes/overview') return new Msg(true, '', {});
    return new Msg(true, '', {
      nodes: [
        { id: 1, name: 'edge-a', enable: true, status: 'online', latencyMs: 40 },
        { id: 2, name: 'edge-b', enable: true, status: 'online', latencyMs: 60 },
        { id: 3, name: 'edge-c', enable: true, status: 'offline', latencyMs: 900 },
        { id: 4, name: 'edge-d', enable: false, status: 'online', latencyMs: 500 },
      ],
      master: { counts },
      fleet: counts,
    });
  });
  try {
    renderWithProviders(<NodesPage />, { queryClient: makeTestQueryClient() });
    await screen.findByRole('row', { name: /edge-a/ });
    const card = within(document.querySelector('.summary-card') as HTMLElement);
    const tile = (title: string) =>
      (card.getByText(title).closest('.ant-statistic') as HTMLElement).querySelector(
        '.ant-statistic-content',
      )?.textContent;
    expect(tile('Total Nodes')).toBe('4');
    expect(tile('Online')).toBe('2');
    expect(tile('Offline')).toBe('1');
    expect(tile('Avg Latency')).toBe('50 ms');
    expect(tile('Clients')).toBe('0');
  } finally {
    get.mockRestore();
  }
});
