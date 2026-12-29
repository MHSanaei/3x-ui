import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import NodesPage from '@/pages/nodes/NodesPage';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

const stored = '-----BEGIN CERTIFICATE-----\nparent\n-----END CERTIFICATE-----';
const counts = {
  inboundCount: 0,
  clientCount: 0,
  activeCount: 0,
  disabledCount: 0,
  depletedCount: 0,
  onlineCount: 0,
};
let nodes = [
  { id: 1, name: 'edge-a', enable: true, status: 'online', panelVersion: 'v3.13.0' },
  { id: 2, name: 'edge-b', enable: true, status: 'online', panelVersion: 'v3.13.0' },
  { id: 3, name: 'edge-c', enable: true, status: 'online', panelVersion: 'v3.13.0' },
];
let trustAnswer: Msg<unknown>;

beforeEach(() => {
  trustAnswer = new Msg(true, '', { caCert: stored });
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (path) => {
    if (path === '/panel/api/nodes/mtls/trustCA') return trustAnswer;
    if (path !== '/panel/api/nodes/overview') return new Msg(true, '', {});
    return new Msg(true, '', { nodes, master: { counts }, fleet: counts });
  });
});

afterEach(() => vi.restoreAllMocks());

async function openMtls() {
  const queryClient = makeTestQueryClient();
  renderWithProviders(<NodesPage />, { queryClient });
  fireEvent.click(await screen.findByRole('button', { name: 'Node mTLS' }));
  return queryClient;
}

it('opens the mTLS dialog on the stored trust CA, so saving it untouched keeps it', async () => {
  const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', null));
  await openMtls();

  const field = await screen.findByLabelText<HTMLTextAreaElement>('Trusted parent CA');
  await waitFor(() => expect(field.value).toBe(stored));
  fireEvent.click(screen.getByRole('button', { name: 'Save trust CA' }));
  await waitFor(() => expect(post).toHaveBeenCalled());
  expect(post.mock.calls[0]?.slice(0, 2)).toEqual([
    '/panel/api/nodes/mtls/trustCA',
    { caCert: stored },
  ]);
});

it('offers no save while the stored trust CA is unknown', async () => {
  trustAnswer = new Msg(false, 'database is locked');
  await openMtls();

  expect(await screen.findByText('database is locked')).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Save trust CA' })).toBeNull();
});

it('copies the CA on a panel served over plain HTTP', async () => {
  vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', { caCert: stored }));
  const clipboard = Object.getOwnPropertyDescriptor(Navigator.prototype, 'clipboard');
  const own = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
  Object.defineProperty(navigator, 'clipboard', {
    value: undefined,
    configurable: true,
  });
  const copied: string[] = [];
  Object.defineProperty(document, 'execCommand', {
    value: vi.fn(() => {
      copied.push(window.getSelection()?.toString() ?? '');
      return true;
    }),
    configurable: true,
  });
  try {
    await openMtls();
    fireEvent.click(await screen.findByRole('button', { name: "Copy this panel's CA" }));
    expect(await screen.findByText('CA certificate copied to clipboard')).toBeTruthy();
    expect(copied).toEqual([stored]);
  } finally {
    Reflect.deleteProperty(document, 'execCommand');
    Reflect.deleteProperty(navigator, 'clipboard');
    if (own) Object.defineProperty(navigator, 'clipboard', own);
    else if (clipboard) Object.defineProperty(Navigator.prototype, 'clipboard', clipboard);
  }
});

it('forgets the selection of a node that is gone', async () => {
  const all = nodes;
  const queryClient = makeTestQueryClient();
  renderWithProviders(<NodesPage />, { queryClient });
  await screen.findByRole('row', { name: /edge-a/ });
  for (const name of [/· edge-a$/, /· edge-b$/]) {
    fireEvent.click(screen.getByRole('checkbox', { name }));
  }
  expect(screen.getByRole('button', { name: /Update Selected \(2\)/ })).toBeTruthy();

  nodes = all.slice(1);
  try {
    await act(async () => queryClient.refetchQueries({ queryKey: keys.nodes.overview() }));
    expect(await screen.findByRole('button', { name: /Update Selected \(1\)/ })).toBeTruthy();
  } finally {
    nodes = all;
  }
});
