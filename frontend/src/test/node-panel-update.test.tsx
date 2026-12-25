import { ConfigProvider } from 'antd';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import NodesPage from '@/pages/nodes/NodesPage';
import { HttpUtil, Msg } from '@/utils';
import type { NodeRecord } from '@/schemas/node';
import { renderWithProviders } from './test-utils';

const state = vi.hoisted(() => ({
  nodes: [] as NodeRecord[],
  refetch: vi.fn(),
}));

vi.mock('@/api/queries/useNodesQuery', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/api/queries/useNodesQuery')>()),
  useNodeOverviewQuery: () => ({
    nodes: state.nodes,
    loading: false,
    fetched: true,
    fetchError: '',
    refetch: state.refetch,
  }),
}));
vi.mock('@/pages/nodes/NodeFormModal', () => ({ default: () => null }));
vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

const mixedFleet: NodeRecord[] = [
  {
    id: 1,
    name: 'stable-behind',
    guid: 'g1',
    enable: true,
    status: 'online',
    panelVersion: '3.10.0',
  },
  {
    id: 2,
    name: 'stable-ahead',
    guid: 'g2',
    enable: true,
    status: 'online',
    panelVersion: '3.15.0',
  },
  {
    id: 3,
    name: 'dev-behind',
    guid: 'g3',
    enable: true,
    status: 'online',
    panelVersion: 'dev+11111111',
  },
  {
    id: 4,
    name: 'dev-current',
    guid: 'g4',
    enable: true,
    status: 'online',
    panelVersion: 'dev+22222222',
  },
  {
    id: 5,
    name: 'third-party',
    guid: 'g5',
    enable: true,
    status: 'online',
    panelVersion: 'custom-1.0',
  },
  {
    id: 8,
    name: 'historic-340',
    guid: 'g9',
    enable: true,
    status: 'online',
    panelVersion: '3.4.0',
  },
  {
    id: 6,
    name: 'disabled-stable',
    guid: 'g6',
    enable: false,
    status: 'online',
    panelVersion: '3.10.0',
  },
  {
    id: 7,
    name: 'offline-dev',
    guid: 'g7',
    enable: true,
    status: 'offline',
    panelVersion: 'dev+11111111',
  },
  {
    id: 0,
    name: 'sub-node',
    guid: 'g8',
    transitive: true,
    enable: true,
    status: 'online',
    panelVersion: '3.10.0',
  },
];

beforeEach(() => {
  state.nodes = mixedFleet;
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('nodes page channel-preserving panel updates', () => {
  it('fetches each needed channel once, flags only outdated same-channel nodes, and defaults to preserveChannel', async () => {
    const get = vi.spyOn(HttpUtil, 'get').mockImplementation(async (url: string) => {
      if (url === '/panel/api/server/getPanelUpdateInfo?channel=stable') {
        return new Msg(true, '', { channel: 'stable', latestVersion: 'v3.14.0' });
      }
      if (url === '/panel/api/server/getPanelUpdateInfo?channel=dev') {
        return new Msg(true, '', { channel: 'dev', latestVersion: 'dev+22222222' });
      }
      return new Msg(true, '', {});
    });
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockResolvedValue(new Msg(true, '', [{ id: 3, name: 'dev-behind', ok: true }]));

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <NodesPage />
      </ConfigProvider>,
    );

    // Exactly two nodes are behind their own channel: stable-behind (3.10.0) and dev-behind (dev+11111111).
    await waitFor(() => {
      expect(screen.getAllByRole('button', { name: 'Update available' })).toHaveLength(2);
    });

    const requestedUrls = get.mock.calls.map(([u]) => u);
    expect(
      requestedUrls.filter((u) => u === '/panel/api/server/getPanelUpdateInfo?channel=stable'),
    ).toHaveLength(1);
    expect(
      requestedUrls.filter((u) => u === '/panel/api/server/getPanelUpdateInfo?channel=dev'),
    ).toHaveLength(1);
    expect(requestedUrls).not.toContain('/panel/api/server/getPanelUpdateInfo');

    // Unsupported historic 3.4.0 and third-party rows have disabled update action with guidance tooltip and no badge.
    for (const unsupported of ['historic-340', 'third-party']) {
      const row = screen.getByText(unsupported).closest('tr');
      if (!row) throw new Error(`${unsupported} row not found`);
      expect(within(row).queryByRole('button', { name: 'Update available' })).toBeNull();
      const btn = within(row).getByRole('button', {
        name: /Managed channel updates require panel v3\.4\.1\+/,
      }) as HTMLButtonElement;
      expect(btn.disabled).toBe(true);
    }

    // Clicking the dev node's Update available badge defaults to preserving each node's current channel.
    const devRow = screen.getByText('dev-behind').closest('tr');
    if (!devRow) throw new Error('dev-behind row not found');
    fireEvent.click(within(devRow).getByRole('button', { name: 'Update available' }));

    const dialog = await screen.findByRole('dialog');
    const keepRadio = within(dialog).getByRole('radio', {
      name: "Keep each node's current channel",
    }) as HTMLInputElement;
    expect(keepRadio.checked).toBe(true);

    fireEvent.click(within(dialog).getByRole('button', { name: 'Update' }));
    await waitFor(() => expect(post).toHaveBeenCalledTimes(1));
    expect(post).toHaveBeenCalledWith(
      '/panel/api/nodes/updatePanel',
      { ids: [3], channel: 'preserve' },
      { headers: { 'Content-Type': 'application/json' } },
    );
  });

  it('uses channel="preserve" for mixed bulk selection and keeps explicit channel switches separate', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', {}));
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(
      new Msg(true, '', [
        { id: 1, name: 'stable-behind', ok: true },
        { id: 3, name: 'dev-behind', ok: true },
      ]),
    );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <NodesPage />
      </ConfigProvider>,
    );

    // Select a mixed set including unsupported 3.4.0, disabled, and offline rows; only supported online enabled direct nodes are sent.
    for (const name of [
      'stable-behind',
      'dev-behind',
      'historic-340',
      'disabled-stable',
      'offline-dev',
    ]) {
      const row = screen.getByText(name).closest('tr');
      if (!row) throw new Error(`${name} row not found`);
      fireEvent.click(within(row).getByRole('checkbox'));
    }

    fireEvent.click(screen.getByRole('button', { name: /Update Selected/ }));
    let dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Update' }));

    await waitFor(() => expect(post).toHaveBeenCalledTimes(1));
    expect(post).toHaveBeenLastCalledWith(
      '/panel/api/nodes/updatePanel',
      { ids: [1, 3], channel: 'preserve' },
      { headers: { 'Content-Type': 'application/json' } },
    );
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());

    // Explicit switch to Dev sends channel="dev" and shows the dev warning.
    const stableRow = screen.getByText('stable-behind').closest('tr');
    if (!stableRow) throw new Error('stable-behind row not found');
    fireEvent.click(within(stableRow).getByRole('button', { name: 'Update Panel' }));
    dialog = await screen.findByRole('dialog');
    fireEvent.click(
      within(dialog).getByRole('radio', { name: 'Update to Dev channel (latest commit)' }),
    );
    expect(within(dialog).getByText(/Dev builds track every commit on main/)).toBeTruthy();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Update' }));

    await waitFor(() => expect(post).toHaveBeenCalledTimes(2));
    expect(post).toHaveBeenLastCalledWith(
      '/panel/api/nodes/updatePanel',
      { ids: [1], channel: 'dev' },
      { headers: { 'Content-Type': 'application/json' } },
    );
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());

    // Explicit switch to Stable shows deliberate downgrade warning and sends channel="stable".
    const devRow = screen.getByText('dev-behind').closest('tr');
    if (!devRow) throw new Error('dev-behind row not found');
    fireEvent.click(within(devRow).getByRole('button', { name: 'Update Panel' }));
    dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('radio', { name: 'Switch to Stable channel' }));
    expect(
      within(dialog).getByText(/Switching a dev node to Stable may downgrade the panel/),
    ).toBeTruthy();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Update' }));

    await waitFor(() => expect(post).toHaveBeenCalledTimes(3));
    expect(post).toHaveBeenLastCalledWith(
      '/panel/api/nodes/updatePanel',
      { ids: [3], channel: 'stable' },
      { headers: { 'Content-Type': 'application/json' } },
    );
  });

  it('keeps stable update indicators working when dev release metadata is unavailable', async () => {
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url: string) => {
      if (url === '/panel/api/server/getPanelUpdateInfo?channel=stable') {
        return new Msg(true, '', { channel: 'stable', latestVersion: 'v3.14.0' });
      }
      if (url === '/panel/api/server/getPanelUpdateInfo?channel=dev') {
        return new Msg(false, 'unavailable', null);
      }
      return new Msg(true, '', {});
    });

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <NodesPage />
      </ConfigProvider>,
    );

    await waitFor(() => {
      expect(screen.getAllByRole('button', { name: 'Update available' })).toHaveLength(1);
    });
    const stableRow = screen.getByText('stable-behind').closest('tr');
    const devRow = screen.getByText('dev-behind').closest('tr');
    if (!stableRow || !devRow) throw new Error('expected rows missing');
    expect(within(stableRow).queryByRole('button', { name: 'Update available' })).toBeTruthy();
    expect(within(devRow).queryByRole('button', { name: 'Update available' })).toBeNull();
  });

  it('excludes a node that declares capabilities.panelUpdate:false from badge, action, and bulk selection', async () => {
    state.nodes = [
      {
        id: 11,
        name: 'lite-node',
        guid: 'g11',
        enable: true,
        status: 'online',
        panelVersion: '3.11.0',
        panelUpdateDisabled: true,
      },
      {
        id: 12,
        name: 'updater-node',
        guid: 'g12',
        enable: true,
        status: 'online',
        panelVersion: '3.11.0',
      },
    ];
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url: string) => {
      if (url === '/panel/api/server/getPanelUpdateInfo?channel=stable') {
        return new Msg(true, '', { channel: 'stable', latestVersion: 'v3.14.0' });
      }
      return new Msg(true, '', {});
    });
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', []));

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <NodesPage />
      </ConfigProvider>,
    );

    // Same installed version, but only the node without the capability declaration
    // is behind: the capability-disabled node shows its version and no badge.
    await waitFor(() => {
      expect(screen.getAllByRole('button', { name: 'Update available' })).toHaveLength(1);
    });
    const liteRow = screen.getByText('lite-node').closest('tr');
    if (!liteRow) throw new Error('lite-node row not found');
    expect(within(liteRow).queryByRole('button', { name: 'Update available' })).toBeNull();
    expect(within(liteRow).getByText('3.11.0')).toBeTruthy();
    expect(
      (within(liteRow).getByRole('button', { name: 'Update Panel' }) as HTMLButtonElement).disabled,
    ).toBe(true);

    // It cannot join a bulk update either: the row checkbox is disabled.
    const checkbox = within(liteRow).getByRole('checkbox') as HTMLInputElement;
    expect(checkbox.disabled).toBe(true);

    // The node without the declaration keeps the action enabled.
    const updaterRow = screen.getByText('updater-node').closest('tr');
    if (!updaterRow) throw new Error('updater-node row not found');
    expect(
      (within(updaterRow).getByRole('button', { name: 'Update Panel' }) as HTMLButtonElement)
        .disabled,
    ).toBe(false);
  });
});
