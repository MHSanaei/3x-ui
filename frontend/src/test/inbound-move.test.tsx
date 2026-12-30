import { afterEach, beforeEach, it, expect, vi } from 'vitest';
import '@testing-library/jest-dom/vitest';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router';
import InboundList from '@/pages/inbounds/list/InboundList';

import { setupHttp } from '@/api/http-init';
import HeldInboundsNotice from '@/pages/inbounds/HeldInboundsNotice';
import MoveInboundModal from '@/pages/inbounds/MoveInboundModal';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, Msg } from '@/utils';
import { CSRF_TOKEN } from './msw/handlers';
import { renderWithProviders } from './test-utils';

beforeEach(() => {
  vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', {}));
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', null));
});
afterEach(() => vi.restoreAllMocks());

it('previews a move before reserving it and refreshes the inbound after completion', async () => {
  const endpoint = '/panel/api/inbounds/move/11';
  const operation = '/panel/api/inbounds/move/operation/test-operation';
  const outcome = {
    operationId: 'test-operation',
    inboundId: 11,
    phase: 'reserved',
    sourceNodeId: 0,
    targetNodeId: 2,
    step: '',
  };
  let started = false;
  let reserved = false;
  const onMoved = vi.fn(async () => {});
  const get = vi
    .spyOn(HttpUtil, 'get')
    .mockImplementation(
      async () =>
        new Msg(true, '', started ? { ...outcome, phase: 'completed' } : reserved ? outcome : null),
    );
  const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url === `${endpoint}/preview`) {
      return new Msg(true, '', {
        ...outcome,
        clientCount: 4,
        port: 443,
        wasEnabled: true,
        sourceName: 'Master',
        targetName: 'Edge',
        snapshotDigest: 'confirmed-preview',
        sourceAddress: '',
        targetAddress: 'edge.example.test',
      });
    }
    if (url === `${endpoint}/reserve`) {
      reserved = true;
      return new Msg(true, '', outcome);
    }
    if (url === `${operation}/start`) {
      started = true;
      return new Msg(true);
    }
    return new Msg(false, 'Unexpected move request');
  });
  try {
    const user = userEvent.setup();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <MoveInboundModal
          record={
            new DBInbound({
              id: 11,
              protocol: 'vless',
              port: 443,
              enable: true,
            })
          }
          nodes={[{ id: 2, name: 'Edge', enable: true } as NodeRecord]}
          onClose={() => {}}
          onMoved={onMoved}
        />
      </ConfigProvider>,
    );
    expect(await screen.findByRole('button', { name: 'Preview move' })).toBeDisabled();
    await user.selectOptions(
      await screen.findByRole('combobox', { name: 'Destination' }),
      screen.getByRole('option', { name: 'Edge' }),
    );
    await user.click(screen.getByRole('button', { name: 'Preview move' }));
    await waitFor(() => expect(screen.getByText(/edge\.example\.test:443/)).toBeVisible());
    expect(post).not.toHaveBeenCalledWith(
      `${endpoint}/reserve`,
      expect.anything(),
      expect.anything(),
    );
    await user.click(screen.getByRole('button', { name: 'Reserve move' }));
    expect(post).toHaveBeenCalledWith(
      `${endpoint}/reserve`,
      { destinationId: 2, snapshotDigest: 'confirmed-preview' },
      { headers: { 'Content-Type': 'application/json' }, silent: true },
    );
    await user.click(await screen.findByRole('button', { name: 'Start move' }));
    await waitFor(() => expect(screen.getByText(/Moved to Edge\./)).toBeVisible(), {
      timeout: 4000,
    });
    await waitFor(() => expect(onMoved).toHaveBeenCalledTimes(1));
    await user.click(screen.getByRole('button', { name: 'New move' }));
    const destination = await screen.findByRole('combobox', {
      name: 'Destination',
    });
    expect(screen.queryByRole('option', { name: 'Edge' })).not.toBeInTheDocument();
    expect(screen.getByRole('option', { name: 'Master' })).toBeInTheDocument();
    expect(destination).toHaveValue('');
    expect(screen.getByRole('button', { name: 'Preview move' })).toBeDisabled();
  } finally {
    get.mockRestore();
    post.mockRestore();
  }
}, 12000);

it.each([false, true])(
  'offers Move from the real Inbounds row menu (mobile=%s)',
  async (isMobile) => {
    const record = new DBInbound({
      id: 11,
      remark: 'Master inbound',
      protocol: 'vless',
      port: 443,
    });
    const onRowAction = vi.fn();
    const user = userEvent.setup();
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <MemoryRouter>
          <InboundList
            dbInbounds={[record]}
            clientCount={{}}
            clientCountsPending={false}
            onlineClients={[]}
            lastOnlineMap={{}}
            inboundSpeed={{}}
            expireDiff={0}
            trafficDiff={0}
            pageSize={10}
            isMobile={isMobile}
            subEnable={false}
            nodesById={new Map([[2, { id: 2, name: 'Edge', enable: true } as NodeRecord]])}
            hasActiveNode
            hosts={[]}
            onAddInbound={() => {}}
            onGeneralAction={() => {}}
            onRowAction={onRowAction}
            onBulkDelete={async () => true}
          />
        </MemoryRouter>
      </ConfigProvider>,
    );
    // The page also contains a general actions menu; use the row menu.
    const more = screen.getByRole('button', { name: /^more$/i });
    await user.click(more);
    await user.click(await screen.findByRole('menuitem', { name: 'Move to another node' }));
    expect(onRowAction).toHaveBeenCalledWith({
      key: 'move',
      dbInbound: record,
    });
  },
);

it.each([
  { source: 0, destination: 'Edge A', excluded: 'Master', target: 2 },
  { source: 2, destination: 'Edge B', excluded: 'Edge A', target: 3 },
  { source: 3, destination: 'Master', excluded: 'Edge B', target: 0 },
])(
  'previews destination $destination from source $source',
  async ({ source, destination, excluded, target }) => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', null));
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(false, 'preview fixture'));
    try {
      const user = userEvent.setup();
      renderWithProviders(
        <ConfigProvider theme={{ token: { motion: false } }}>
          <MoveInboundModal
            record={
              new DBInbound({
                id: 11,
                nodeId: source || null,
                protocol: 'vless',
                port: 443,
              })
            }
            nodes={[
              { id: 2, name: 'Edge A', enable: true } as NodeRecord,
              { id: 3, name: 'Edge B', enable: true } as NodeRecord,
              { id: 4, name: 'Disabled edge', enable: false } as NodeRecord,
            ]}
            onClose={() => {}}
            onMoved={async () => {}}
          />
        </ConfigProvider>,
      );
      const selector = await screen.findByRole('combobox', {
        name: 'Destination',
      });
      expect(screen.queryByRole('option', { name: excluded })).not.toBeInTheDocument();
      expect(screen.queryByRole('option', { name: 'Disabled edge' })).not.toBeInTheDocument();
      await user.selectOptions(selector, screen.getByRole('option', { name: destination }));
      await user.click(screen.getByRole('button', { name: 'Preview move' }));
      expect(post).toHaveBeenCalledWith(
        '/panel/api/inbounds/move/11/preview',
        { destinationId: target, snapshotDigest: undefined },
        { headers: { 'Content-Type': 'application/json' }, silent: true },
      );
      expect(post).toHaveBeenCalledTimes(1);
    } finally {
      get.mockRestore();
      post.mockRestore();
    }
  },
);

it.each([
  { phase: 'recovery_required', step: 'capture_source', allowed: true },
  { phase: 'recovery_required', step: 'stage_destination', allowed: true },
  { phase: 'recovery_required', step: 'validate_destination', allowed: true },
  { phase: 'recovery_required', step: 'quiesce_source', allowed: false },
  { phase: 'recovery_required', step: 'reserve_destination', allowed: true },
  { phase: 'aborting', step: 'abort_source', allowed: true },
])('offers safe cancellation only at $phase / $step', async ({ phase, step, allowed }) => {
  const status = {
    operationId: 'abort-operation',
    inboundId: 11,
    sourceNodeId: 0,
    targetNodeId: 2,
    phase,
    step,
  };
  let cancelled = false;
  vi.spyOn(HttpUtil, 'get').mockImplementation(
    async () => new Msg(true, '', cancelled ? { ...status, phase: 'cancelled', step: '' } : status),
  );
  const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async () => {
    cancelled = true;
    return new Msg(true);
  });
  renderWithProviders(
    <ConfigProvider theme={{ token: { motion: false } }}>
      <MoveInboundModal
        record={new DBInbound({ id: 11, protocol: 'vless', port: 443 })}
        nodes={[{ id: 2, name: 'Edge', enable: true } as NodeRecord]}
        onClose={() => {}}
        onMoved={async () => {}}
      />
    </ConfigProvider>,
  );
  if (!allowed) {
    await screen.findByRole('button', { name: 'Check recovery' });
    expect(screen.queryByRole('button', { name: 'Safely cancel move' })).not.toBeInTheDocument();
    return;
  }
  await userEvent.setup().click(await screen.findByRole('button', { name: 'Safely cancel move' }));
  expect(post).toHaveBeenCalledWith(
    '/panel/api/inbounds/move/operation/abort-operation/cancel',
    undefined,
    expect.anything(),
  );
  await waitFor(() => expect(screen.getByRole('button', { name: 'New move' })).toBeVisible());
});

it.each([
  { step: 'quiesce_source', host: 'Edge', phase: 'cancelled' },
  { step: 'release_destination', host: 'Far', phase: 'completed' },
])('gives up on a move stuck at $step and keeps it on $host', async ({ step, host, phase }) => {
  const status = {
    operationId: 'stuck-operation',
    inboundId: 11,
    sourceNodeId: 2,
    targetNodeId: 3,
    phase: 'recovery_required',
    step,
  };
  let ended = false;
  vi.spyOn(HttpUtil, 'get').mockImplementation(
    async () => new Msg(true, '', ended ? { ...status, phase, step: '' } : status),
  );
  const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async () => {
    ended = true;
    return new Msg(true);
  });
  const onMoved = vi.fn(async () => {});
  renderWithProviders(
    <ConfigProvider theme={{ token: { motion: false } }}>
      <MoveInboundModal
        record={new DBInbound({ id: 11, nodeId: 2, protocol: 'vless', port: 443 })}
        nodes={[
          { id: 2, name: 'Edge', enable: true } as NodeRecord,
          { id: 3, name: 'Far', enable: true } as NodeRecord,
        ]}
        onClose={() => {}}
        onMoved={onMoved}
      />
    </ConfigProvider>,
  );
  const user = userEvent.setup();
  await user.click(await screen.findByRole('button', { name: 'Give up on this move' }));
  await screen.findByText(new RegExp(`The inbound stays on ${host},`));
  expect(post).not.toHaveBeenCalled();
  await user.click(screen.getAllByRole('button', { name: 'Give up on this move' }).at(-1)!);
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(
      '/panel/api/inbounds/move/operation/stuck-operation/abandon',
      undefined,
      expect.anything(),
    ),
  );
  await waitFor(() => expect(screen.getByRole('button', { name: 'New move' })).toBeVisible());
  expect(onMoved).toHaveBeenCalled();
});

it('releases an inbound another panel was moving only after a confirmation', async () => {
  let held = [
    {
      operationId: 'lost-master',
      inboundId: 5,
      tag: 'in-443-tcp',
      remark: '',
      role: 'source',
      since: 1767225600000,
    },
  ];
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) =>
    url === '/panel/api/inbounds/move/held' ? new Msg(true, '', held) : new Msg(true, '', null),
  );
  const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async () => {
    held = [];
    return new Msg(true);
  });
  renderWithProviders(
    <ConfigProvider theme={{ token: { motion: false } }}>
      <HeldInboundsNotice />
    </ConfigProvider>,
  );
  const user = userEvent.setup();
  expect(await screen.findByText(/Another panel has been moving in-443-tcp since/)).toBeVisible();
  await user.click(screen.getByRole('button', { name: 'Release' }));
  await screen.findByText(/Release it only if the other panel is gone/);
  expect(post).not.toHaveBeenCalled();
  await user.click(screen.getAllByRole('button', { name: 'Release' }).at(-1)!);
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith('/panel/api/inbounds/move/operation/lost-master/abandon'),
  );
  await waitFor(() => expect(screen.queryByText(/Another panel has been/)).not.toBeInTheDocument());
});

it.each(['success', 'preview rejected', 'reserve rejected', 'reserve response lost'] as const)(
  'sends move requests as JSON with a master destination (%s)',
  async (scenario) => {
    vi.mocked(HttpUtil.get).mockRestore();
    vi.mocked(HttpUtil.post).mockRestore();
    window.X_UI_BASE_PATH = 'http://localhost';
    setupHttp();

    const endpoint = '/panel/api/inbounds/move/11';
    const snapshotDigest = 'confirmed-preview';
    const freshDigest = 'refreshed-preview';
    let previews = 0;
    const reservation = {
      operationId: 'test-reservation',
      inboundId: 11,
      sourceNodeId: 2,
      targetNodeId: 0,
      phase: 'reserved',
      step: '',
    };
    let status: typeof reservation | null = null;
    const requests: { path: string; init: RequestInit }[] = [];
    const onMoved = vi.fn(async () => {});
    vi.stubGlobal('fetch', async (input: string, init: RequestInit) => {
      const path = new URL(input).pathname;
      if (path === '/csrf-token') return Response.json({ success: true, obj: CSRF_TOKEN });
      if (path === endpoint + '/status' && init.method === 'GET') {
        return Response.json({ success: true, obj: status });
      }
      requests.push({ path, init });
      if (new Headers(init.headers).get('Content-Type') !== 'application/json') {
        return Response.json({ success: false, msg: 'Expected a JSON request' });
      }
      if (path === endpoint + '/preview') {
        if (scenario === 'preview rejected') {
          return Response.json({ success: false, msg: 'Preview rejected' }, { status: 400 });
        }
        previews += 1;
        return Response.json({
          success: true,
          obj: {
            ...reservation,
            sourceName: 'Edge',
            targetName: 'Master',
            sourceAddress: 'edge.example.test',
            port: 443,
            clientCount: 4,
            wasEnabled: false,
            snapshotDigest: previews === 1 ? snapshotDigest : freshDigest,
          },
        });
      }
      if (path === endpoint + '/reserve') {
        if (scenario === 'reserve rejected' && previews === 1) {
          return Response.json({ success: false, msg: 'Reservation rejected' }, { status: 409 });
        }
        status = reservation;
        if (scenario === 'reserve response lost') throw new TypeError('Response lost');
        return Response.json({ success: true, obj: reservation });
      }
      return new Response(null, { status: 404 });
    });

    function expectRequest(index: number, action: string, payload: unknown) {
      const { path, init } = requests[index];
      expect(path).toBe(endpoint + '/' + action);
      expect(init.method).toBe('POST');
      const headers = new Headers(init.headers);
      expect(headers.get('Content-Type')).toBe('application/json');
      expect(headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);
      expect(JSON.parse(String(init.body))).toEqual(payload);
    }

    try {
      const user = userEvent.setup();
      renderWithProviders(
        <ConfigProvider theme={{ token: { motion: false } }}>
          <MoveInboundModal
            record={
              new DBInbound({ id: 11, nodeId: 2, protocol: 'vless', port: 443, enable: false })
            }
            nodes={[{ id: 2, name: 'Edge', enable: true } as NodeRecord]}
            onClose={() => {}}
            onMoved={onMoved}
          />
        </ConfigProvider>,
      );
      await user.selectOptions(
        await screen.findByRole('combobox', { name: 'Destination' }),
        screen.getByRole('option', { name: 'Master' }),
      );
      await user.click(screen.getByRole('button', { name: 'Preview move' }));
      await waitFor(() => expect(requests).toHaveLength(1));
      expectRequest(0, 'preview', { destinationId: 0 });

      if (scenario === 'preview rejected') {
        expect(await screen.findByText('Preview rejected')).toBeVisible();
        expect(screen.queryByRole('button', { name: 'Reserve move' })).not.toBeInTheDocument();
      } else {
        await user.click(await screen.findByRole('button', { name: 'Reserve move' }));
        await waitFor(() => expect(requests).toHaveLength(2));
        expectRequest(1, 'reserve', { destinationId: 0, snapshotDigest });
        if (scenario === 'reserve rejected') {
          expect(await screen.findByText('Reservation rejected')).toBeVisible();
          const previewButton = await screen.findByRole('button', { name: 'Preview move' });
          expect(screen.getByRole('combobox', { name: 'Destination' })).toHaveValue('0');
          expect(screen.queryByRole('button', { name: 'Reserve move' })).not.toBeInTheDocument();
          expect(screen.queryByRole('button', { name: 'Start move' })).not.toBeInTheDocument();
          expect(requests).toHaveLength(2);

          await user.click(previewButton);
          const reserveButton = await screen.findByRole('button', { name: 'Reserve move' });
          expect(requests).toHaveLength(3);
          expectRequest(2, 'preview', { destinationId: 0 });

          await user.click(reserveButton);
          await waitFor(() => expect(requests).toHaveLength(4));
          expectRequest(3, 'reserve', { destinationId: 0, snapshotDigest: freshDigest });
        }
        expect(await screen.findByRole('button', { name: 'Start move' })).toBeVisible();
      }
      if (scenario === 'preview rejected') {
        expect(screen.queryByRole('button', { name: 'Start move' })).not.toBeInTheDocument();
        expect(requests).toHaveLength(1);
      } else {
        expect(requests).toHaveLength(scenario === 'reserve rejected' ? 4 : 2);
      }
      expect(onMoved).not.toHaveBeenCalled();
    } finally {
      vi.unstubAllGlobals();
      delete window.X_UI_BASE_PATH;
      setupHttp();
    }
  },
);

// A node hosts no http, mixed, tunnel or tun inbound for a panel; its own ones can only move back here.
it.each([
  { protocol: 'http', nodeId: null, offered: false },
  { protocol: 'http', nodeId: 2, offered: true },
  { protocol: 'tuic', nodeId: 2, offered: false },
])('offers Move for $protocol on node $nodeId: $offered', async ({ protocol, nodeId, offered }) => {
  const nodesById = new Map([[2, { id: 2, name: 'Edge', enable: true } as NodeRecord]]);
  const record = new DBInbound({ id: 11, remark: 'r', protocol, port: 443, nodeId });
  const user = userEvent.setup();
  renderWithProviders(
    <ConfigProvider theme={{ token: { motion: false } }}>
      <MemoryRouter>
        <InboundList
          dbInbounds={[record]}
          clientCount={{}}
          clientCountsPending={false}
          onlineClients={[]}
          lastOnlineMap={{}}
          inboundSpeed={{}}
          expireDiff={0}
          trafficDiff={0}
          pageSize={10}
          isMobile={false}
          subEnable={false}
          nodesById={nodesById}
          hasActiveNode
          hosts={[]}
          onAddInbound={() => {}}
          onGeneralAction={() => {}}
          onRowAction={() => {}}
          onBulkDelete={async () => true}
        />
      </MemoryRouter>
    </ConfigProvider>,
  );
  await user.click(screen.getByRole('button', { name: /^more$/i }));
  await screen.findByRole('menuitem', { name: 'Clone' });
  expect(screen.queryAllByRole('menuitem', { name: 'Move to another node' })).toHaveLength(
    offered ? 1 : 0,
  );
});

it('moves an http inbound of a node only to this panel', async () => {
  renderWithProviders(
    <MoveInboundModal
      record={new DBInbound({ id: 11, nodeId: 2, protocol: 'http', port: 443 })}
      nodes={[
        { id: 2, name: 'Edge A', enable: true } as NodeRecord,
        { id: 3, name: 'Edge B', enable: true } as NodeRecord,
      ]}
      onClose={() => {}}
      onMoved={async () => {}}
    />,
  );
  expect(await screen.findByRole('option', { name: 'Master' })).toBeInTheDocument();
  expect(screen.queryByRole('option', { name: 'Edge B' })).not.toBeInTheDocument();
});
