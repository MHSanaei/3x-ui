import { act, fireEvent, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { beforeEach, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import type { DBInbound } from '@/models/dbinbound';
import InboundsPage from '@/pages/inbounds/InboundsPage';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/hooks/useWebSocket', () => ({ useWebSocket: () => {} }));
vi.mock('@/pages/inbounds/form/InboundFormModal', () => ({
  default: (props: { open: boolean; dbInbound: DBInbound | null; onClose: () => void }) =>
    props.open ? (
      <button onClick={props.onClose}>{`form: ${props.dbInbound?.remark ?? 'new'}`}</button>
    ) : null,
}));

const summaryRow = (id: number, remark: string, port: number) => ({
  id,
  remark,
  enable: true,
  port,
  protocol: 'socks',
  tag: `inbound-${port}`,
  listen: '',
  subSortIndex: 0,
  trafficReset: 'never',
  trafficResetDay: 0,
  lastTrafficResetTime: 0,
  excludeFromSub: false,
  shareAddrStrategy: 'node',
  shareAddr: '',
  network: 'tcp',
  security: 'none',
  udpSupported: false,
  nodeId: null,
  originNodeGuid: '',
  up: 0,
  down: 0,
  total: 0,
  expiryTime: 0,
  counts: { total: 0, active: 0, disabled: 0, depleted: 0, expiring: 0 },
  online: null,
  onlineAttribution: 'unsupported' as const,
});
const rows = [
  { id: 1, remark: 'First', port: 7001, protocol: 'socks', settings: {} },
  { id: 2, remark: 'Second', port: 7002, protocol: 'socks', settings: {} },
];
let details: Record<string, () => void>;
let queryClient: ReturnType<typeof makeTestQueryClient>;
const form = () => screen.queryByRole('button', { name: /^form:/ })?.textContent;
const settle = () => act(() => new Promise<void>((resolve) => setTimeout(resolve, 0)));

async function edit(remark: string) {
  const row = screen.getByRole('row', { name: new RegExp(remark) });
  fireEvent.click(within(row).getByRole('button', { name: 'Edit' }));
  await settle();
}
const load = (id: number) => act(async () => details[id]());

beforeEach(async () => {
  details = {};
  queryClient = makeTestQueryClient();
  queryClient.setQueryDefaults(keys.inbounds.summary(), { staleTime: Infinity });
  queryClient.setQueryData(
    keys.inbounds.summary(),
    rows.map(({ id, remark, port }) => summaryRow(id, remark, port)),
  );
  vi.mocked(HttpUtil.get).mockImplementation((url) => {
    const row = rows.find(({ id }) => url === `/panel/api/inbounds/get/${id}`);
    return new Promise((resolve) => {
      if (row) details[row.id] = () => resolve(new Msg(true, '', row));
    }) as never;
  });
  vi.mocked(HttpUtil.post).mockImplementation(() => new Promise(() => {}));
  renderWithProviders(
    <MemoryRouter>
      <InboundsPage summaryMode />
    </MemoryRouter>,
    { queryClient },
  );
  await settle();
});

it('opens the form once the inbound has loaded', async () => {
  await edit('First');
  expect(form()).toBeUndefined();
  await load(1);
  await vi.waitFor(() => expect(form()).toBe('form: First'));
});

it('opens the inbound clicked last, whichever loads first', async () => {
  await edit('First');
  await edit('Second');
  await load(2);
  await vi.waitFor(() => expect(form()).toBe('form: Second'));
  await load(1);
  await settle();
  expect(form()).toBe('form: Second');
});

it('does not replace a new inbound opened while another was loading', async () => {
  await edit('First');
  fireEvent.click(screen.getByRole('button', { name: /Add Inbound/ }));
  await vi.waitFor(() => expect(form()).toBe('form: new'));
  await load(1);
  await settle();
  expect(form()).toBe('form: new');
});

it('leaves a slower action on another inbound behind once a form was opened', async () => {
  // Loaded up front, so a dialog that does open would be on screen at once.
  await import('@/components/feedback/TextModal');
  const first = screen.getByRole('row', { name: /First/ });
  fireEvent.click(within(first).getByRole('button', { name: /^more$/i }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Export Inbound' }));
  await settle();
  await edit('Second');
  await load(2);
  await vi.waitFor(() => expect(form()).toBe('form: Second'));
  await load(1);
  await settle();
  expect(screen.queryByRole('dialog')).toBeNull();
});

it('drops old selections, pending edits and delete confirmation before ID reuse', async () => {
  const oldRow = screen.getByRole('row', { name: /First/ });
  fireEvent.click(within(oldRow).getByRole('checkbox'));
  await edit('First');
  const oldDetail = details[1];
  fireEvent.click(within(oldRow).getByRole('button', { name: /^more$/i }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete' }));
  const dialog = await screen.findByRole('dialog', { name: /Delete inbound "First"/ });
  const oldDelete = within(dialog).getByRole('button', { name: 'Delete' });

  act(() => window.dispatchEvent(new Event('pagehide')));
  expect(screen.queryByRole('row', { name: /First/ })).toBeNull();
  expect(oldDelete.isConnected).toBe(false);
  expect(
    vi.mocked(HttpUtil.post).mock.calls.some(([path]) => path === '/panel/api/inbounds/del/1'),
  ).toBe(false);
  act(() => {
    queryClient.setQueryData(keys.inbounds.summary(), [summaryRow(1, 'Replacement', 7001)]);
    window.dispatchEvent(new Event('pageshow'));
  });
  const replacement = await screen.findByRole('row', { name: /Replacement/ });
  expect((within(replacement).getByRole('checkbox') as HTMLInputElement).checked).toBe(false);
  await act(async () => oldDetail());
  expect(form()).toBeUndefined();

  vi.mocked(HttpUtil.get).mockResolvedValue(
    new Msg(true, '', { ...rows[0], remark: 'Replacement' }),
  );
  await edit('Replacement');
  await vi.waitFor(() => expect(form()).toBe('form: Replacement'));
});
