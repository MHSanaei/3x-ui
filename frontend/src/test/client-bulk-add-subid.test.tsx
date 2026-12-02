import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import ClientBulkAddModal from '@/pages/clients/ClientBulkAddModal';
import { keys } from '@/api/queryKeys';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

const { bulkCreate } = vi.hoisted(() => ({ bulkCreate: vi.fn() }));
vi.mock('@/hooks/useClients', () => ({ useClients: () => ({ bulkCreate }) }));

type ExistingClient = { email: string; subId: string };

function mockHttp(existing: ExistingClient[]) {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
    if (typeof url === 'string' && url.includes('/panel/api/clients/list'))
      return new Msg(true, '', existing);
    if (typeof url === 'string' && url.includes('fail2banStatus'))
      return new Msg(true, '', { enabled: true, installed: true, usable: true, windows: false });
    return new Msg(true, '', {});
  });
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url !== '/panel/api/clients/renewalPreview')
      return new Msg(true, '', { datepicker: 'gregorian' });
    return new Msg(true, '', {
      timeZone: 'Asia/Taipei',
      renewAt: '',
      validThrough: '',
      nextExpiry: '',
      suggestedExpiryTime: 1893427200000,
      suggestedExpiry: '2030-01-01T00:00:00+08:00',
      renewals: 0,
      canRenew: false,
      delayedStart: false,
    });
  });
}

function renderModal(existing: ExistingClient[]) {
  const queryClient = makeTestQueryClient();
  // Seed the shared clients cache so the modal reads the existing subIds
  // without waiting on a network round trip; the fetch itself is covered
  // by the "loads existing clients" test below.
  queryClient.setQueryData(keys.clients.all(), existing);
  renderWithProviders(
    <ClientBulkAddModal
      open
      inbounds={[{ id: 1, protocol: 'vless', tag: 'calendar' }]}
      onOpenChange={() => {}}
    />,
    { queryClient },
  );
  return queryClient;
}

async function submit() {
  const button = document.querySelector('.ant-modal-footer .ant-btn-primary');
  if (!button) throw new Error('Create button missing');
  await waitFor(() => expect(button.classList.contains('ant-btn-loading')).toBe(false));
  fireEvent.click(button);
}

function subIdsOf(call: unknown[]): string[] {
  const payloads = call[0] as { client: { subId: string } }[];
  return payloads.map((p) => p.client.subId);
}

describe('ClientBulkAddModal subscription IDs', () => {
  beforeEach(() => {
    bulkCreate.mockClear();
    bulkCreate.mockResolvedValue(new Msg(true, '', { created: 3, skipped: [] }));
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('loads the existing clients when the modal opens', async () => {
    mockHttp([
      { email: 'a', subId: 'test123-1' },
      { email: 'b', subId: 'test123-2' },
      { email: 'c', subId: 'test123-3' },
    ]);
    const queryClient = makeTestQueryClient();
    renderWithProviders(
      <ClientBulkAddModal
        open
        inbounds={[{ id: 1, protocol: 'vless', tag: 'calendar' }]}
        onOpenChange={() => {}}
      />,
      { queryClient },
    );
    await waitFor(() =>
      expect(HttpUtil.get).toHaveBeenCalledWith('/panel/api/clients/list', undefined, {
        silent: true,
      }),
    );
    await waitFor(() => expect(queryClient.getQueryData(keys.clients.all())).toHaveLength(3));
  });

  it('continues suffixes after subIds already in use instead of reusing them (#7358)', async () => {
    mockHttp([]);
    renderModal([
      { email: 'a', subId: 'test123-1' },
      { email: 'b', subId: 'test123-2' },
      { email: 'c', subId: 'test123-3' },
    ]);
    fireEvent.click(screen.getByRole('button', { name: 'Select all' }));
    fireEvent.change(screen.getByLabelText('Number of Clients'), { target: { value: '3' } });
    fireEvent.change(screen.getByLabelText('Subscription ID'), { target: { value: 'test123' } });
    await submit();
    await waitFor(() => expect(bulkCreate).toHaveBeenCalledTimes(1));
    expect(subIdsOf(bulkCreate.mock.calls[0])).toEqual(['test123-4', 'test123-5', 'test123-6']);
  });

  it('skips a taken suffix in the middle and keeps a typed ID exact for one client', async () => {
    mockHttp([]);
    renderModal([{ email: 'a', subId: 'test123-2' }]);
    fireEvent.click(screen.getByRole('button', { name: 'Select all' }));
    fireEvent.change(screen.getByLabelText('Number of Clients'), { target: { value: '3' } });
    fireEvent.change(screen.getByLabelText('Subscription ID'), { target: { value: 'test123' } });
    await submit();
    await waitFor(() => expect(bulkCreate).toHaveBeenCalledTimes(1));
    expect(subIdsOf(bulkCreate.mock.calls[0])).toEqual(['test123-1', 'test123-3', 'test123-4']);

    // A single client keeps the typed ID exactly as typed.
    bulkCreate.mockClear();
    fireEvent.change(screen.getByLabelText('Number of Clients'), { target: { value: '1' } });
    await submit();
    await waitFor(() => expect(bulkCreate).toHaveBeenCalledTimes(1));
    expect(subIdsOf(bulkCreate.mock.calls[0])).toEqual(['test123']);
  });

  it('falls back to plain suffixes when the existing-clients response is not a list', async () => {
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
      if (typeof url === 'string' && url.includes('/panel/api/clients/list'))
        return new Msg(true, '', { notAList: true });
      if (typeof url === 'string' && url.includes('fail2banStatus'))
        return new Msg(true, '', { enabled: true, installed: true, usable: true, windows: false });
      return new Msg(true, '', {});
    });
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url !== '/panel/api/clients/renewalPreview')
        return new Msg(true, '', { datepicker: 'gregorian' });
      return new Msg(true, '', {
        timeZone: 'Asia/Taipei',
        renewAt: '',
        validThrough: '',
        nextExpiry: '',
        suggestedExpiryTime: 1893427200000,
        suggestedExpiry: '2030-01-01T00:00:00+08:00',
        renewals: 0,
        canRenew: false,
        delayedStart: false,
      });
    });
    renderWithProviders(
      <ClientBulkAddModal
        open
        inbounds={[{ id: 1, protocol: 'vless', tag: 'calendar' }]}
        onOpenChange={() => {}}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Select all' }));
    fireEvent.change(screen.getByLabelText('Number of Clients'), { target: { value: '3' } });
    fireEvent.change(screen.getByLabelText('Subscription ID'), { target: { value: 'test123' } });
    await submit();
    await waitFor(() => expect(bulkCreate).toHaveBeenCalledTimes(1));
    expect(subIdsOf(bulkCreate.mock.calls[0])).toEqual(['test123-1', 'test123-2', 'test123-3']);
  });

  it('gives each client a different random ID when Subscription ID is empty', async () => {
    mockHttp([]);
    renderModal([]);
    fireEvent.click(screen.getByRole('button', { name: 'Select all' }));
    fireEvent.change(screen.getByLabelText('Number of Clients'), { target: { value: '3' } });
    await submit();
    await waitFor(() => expect(bulkCreate).toHaveBeenCalledTimes(1));
    const subIds = subIdsOf(bulkCreate.mock.calls[0]);
    expect(subIds).toHaveLength(3);
    expect(new Set(subIds).size).toBe(3);
    for (const subId of subIds) expect(subId).toMatch(/^[a-z0-9]{16}$/);
  });
});
