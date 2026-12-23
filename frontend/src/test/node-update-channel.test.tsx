import { ConfigProvider } from 'antd';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';

import NodesPage from '@/pages/nodes/NodesPage';
import { HttpUtil, Msg } from '@/utils';
import type { NodeRecord } from '@/schemas/node';
import { renderWithProviders } from './test-utils';

const nodes = [
  { id: 7, name: 'edge-seven', guid: 'seven', enable: true, status: 'online' },
  { id: 8, name: 'edge-eight', guid: 'eight', enable: true, status: 'online' },
] as NodeRecord[];

vi.mock('@/api/queries/useNodesQuery', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/api/queries/useNodesQuery')>()),
  useNodeOverviewQuery: () => ({
    nodes,
    loading: false,
    fetched: true,
    fetchError: '',
    refetch: vi.fn(),
  }),
}));
vi.mock('@/pages/nodes/NodeFormModal', () => ({ default: () => null }));
vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

beforeEach(() => {
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', {}));
  vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', []));
});
afterEach(() => vi.restoreAllMocks());

async function openUpdate(selected = false) {
  if (selected) {
    fireEvent.click(screen.getByRole('checkbox', { name: /edge-seven/ }));
    fireEvent.click(await screen.findByRole('button', { name: /Update Selected/ }));
  } else {
    const row = screen.getByRole('row', { name: /edge-seven/ });
    fireEvent.click(within(row).getByRole('button', { name: 'Update Panel' }));
  }
  return screen.findByRole('dialog');
}

const NODE = 'As configured on each node';
const STABLE = 'Latest stable release';
const DEV = 'Dev channel';

it.each([
  [NODE, { ids: [7], channel: 'node' }, null],
  [STABLE, { ids: [7], channel: 'stable' }, /older version/],
  [DEV, { ids: [7], channel: 'dev' }, /no automatic downgrade/],
])('sends the chosen channel: %s', async (choice, body, warning) => {
  renderWithProviders(
    <ConfigProvider theme={{ token: { motion: false } }}>
      <NodesPage />
    </ConfigProvider>,
  );
  for (const selected of [false, true]) {
    const dialog = await openUpdate(selected);
    expect(within(dialog).getByRole<HTMLInputElement>('radio', { name: NODE }).checked).toBe(true);
    expect(within(dialog).queryByRole('alert')).toBeNull();

    fireEvent.click(within(dialog).getByRole('radio', { name: choice }));
    const alert = within(dialog).queryByRole('alert');
    if (warning) expect(alert?.textContent).toMatch(warning);
    else expect(alert).toBeNull();

    fireEvent.click(within(dialog).getByRole('button', { name: 'Update' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(vi.mocked(HttpUtil.post).mock.calls.at(-1)?.slice(0, 2)).toEqual([
      '/panel/api/nodes/updatePanel',
      body,
    ]);
  }
  expect(HttpUtil.post).toHaveBeenCalledTimes(2);
});
