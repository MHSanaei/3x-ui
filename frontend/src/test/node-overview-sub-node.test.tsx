import { screen } from '@testing-library/react';
import { expect, it, vi } from 'vitest';

import NodesPage from '@/pages/nodes/NodesPage';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

// Rows exactly as a 3.13.0 master serialises them for a master -> node -> sub-node chain.
const directNode = {
  id: 1,
  name: 'mid-node',
  remark: '',
  scheme: 'http',
  address: '127.0.0.1',
  port: 25053,
  basePath: '/',
  hasApiToken: true,
  enable: true,
  allowPrivateAddress: true,
  tlsVerifyMode: 'verify',
  pinnedCertSha256: '',
  inboundSyncMode: 'all',
  inboundTags: null,
  outboundTag: '',
  guid: 'b731b4bf-6fb9-4a5e-9d0a-de4394b153e2',
  status: 'online',
  lastHeartbeat: 1798026732,
  heartbeatAgeMillis: 4564,
  latencyMs: 0,
  xrayVersion: '26.12.22',
  panelVersion: '3.13.0',
  cpuPct: 27.9,
  memPct: 50.8,
  uptimeSecs: 13204,
  netUp: 20044,
  netDown: 46530,
  lastError: '',
  xrayState: 'running',
  xrayError: '',
  configDirty: false,
  configDirtyAt: 0,
  sharedRouting: false,
  routingHash: '',
  routingError: '',
  inboundCount: 0,
  clientCount: 0,
  onlineCount: 0,
  onlineTotalCount: 0,
  activeCount: 0,
  disabledCount: 0,
  depletedCount: 0,
  parentGuid: '2c667e72-ad72-4891-b873-808584cb3efb',
  key: 'b731b4bf-6fb9-4a5e-9d0a-de4394b153e2',
  createdAt: 1798026731320,
  updatedAt: 1798026732003,
  onlineObservation: { status: 'unknown', synced: 0, total: 0, failure: 'unavailable' },
};

const subNode = {
  id: 0,
  name: 'leaf-of-mid',
  remark: '',
  scheme: 'http',
  address: '127.0.0.1',
  port: 23053,
  basePath: '/',
  hasApiToken: false,
  enable: true,
  allowPrivateAddress: false,
  tlsVerifyMode: '',
  pinnedCertSha256: '',
  inboundSyncMode: '',
  inboundTags: null,
  outboundTag: '',
  guid: 'c6269ffc-36a7-4c19-a463-ed1209ad5135',
  status: 'online',
  lastHeartbeat: 1798026732,
  latencyMs: 0,
  xrayVersion: '26.12.22',
  panelVersion: '3.13.0',
  cpuPct: 0,
  memPct: 0,
  uptimeSecs: 0,
  netUp: 0,
  netDown: 0,
  lastError: '',
  xrayState: 'running',
  xrayError: '',
  configDirty: false,
  configDirtyAt: 0,
  sharedRouting: false,
  routingHash: '',
  routingError: '',
  inboundCount: 0,
  clientCount: 0,
  onlineCount: 0,
  onlineTotalCount: 0,
  activeCount: 0,
  disabledCount: 0,
  depletedCount: 0,
  parentGuid: 'b731b4bf-6fb9-4a5e-9d0a-de4394b153e2',
  key: 'c6269ffc-36a7-4c19-a463-ed1209ad5135',
  parentKey: 'b731b4bf-6fb9-4a5e-9d0a-de4394b153e2',
  transitive: true,
  createdAt: 0,
  updatedAt: 0,
};

it('lists a sub-node, which carries no connection settings, beside the node that reports it', async () => {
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
      nodes: [directNode, subNode],
      master: { counts },
      fleet: { ...counts, onlineComplete: false },
    });
  });
  try {
    renderWithProviders(<NodesPage />, { queryClient: makeTestQueryClient() });
    await screen.findByRole('row', { name: /mid-node/ });
    expect(screen.getByRole('row', { name: /leaf-of-mid/ })).toBeTruthy();
  } finally {
    get.mockRestore();
  }
});
