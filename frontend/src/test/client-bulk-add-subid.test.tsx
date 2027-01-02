import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import ClientBulkAddModal from '@/pages/clients/ClientBulkAddModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const { bulkCreate } = vi.hoisted(() => ({ bulkCreate: vi.fn() }));
vi.mock('@/hooks/useClients', () => ({ useClients: () => ({ bulkCreate }) }));

function mockHttp() {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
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

function renderModal(onOpenChange = vi.fn()) {
  renderWithProviders(
    <ClientBulkAddModal
      open
      inbounds={[{ id: 1, protocol: 'vless', tag: 'calendar' }]}
      onOpenChange={onOpenChange}
    />,
  );
  return onOpenChange;
}

function fillBatch(quantity: string, subId: string) {
  fireEvent.click(screen.getByRole('button', { name: 'Select all' }));
  fireEvent.change(screen.getByLabelText('Number of Clients'), { target: { value: quantity } });
  fireEvent.change(screen.getByLabelText('Subscription ID'), { target: { value: subId } });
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

  it('sends the typed prefix for server allocation without fetching all clients', async () => {
    mockHttp();
    renderModal();
    fillBatch('3', 'test123');
    await submit();
    await waitFor(() => expect(bulkCreate).toHaveBeenCalledTimes(1));
    expect(subIdsOf(bulkCreate.mock.calls[0])).toEqual(['', '', '']);
    expect(bulkCreate.mock.calls[0][0]).toEqual(
      Array.from({ length: 3 }, () => expect.objectContaining({ subIdPrefix: 'test123' })),
    );
    expect(
      vi.mocked(HttpUtil.get).mock.calls.some(([url]) => url === '/panel/api/clients/list'),
    ).toBe(false);
  });

  it('keeps a typed ID exact for a single client', async () => {
    mockHttp();
    renderModal();
    fillBatch('1', 'test123');
    await submit();
    await waitFor(() => expect(bulkCreate).toHaveBeenCalledTimes(1));
    expect(subIdsOf(bulkCreate.mock.calls[0])).toEqual(['test123']);
    expect(bulkCreate.mock.calls[0][0][0].subIdPrefix).toBeUndefined();
  });

  it('leaves the form open for retry when server allocation fails', async () => {
    mockHttp();
    bulkCreate.mockResolvedValueOnce(new Msg(false, 'Could not allocate subscription IDs', null));
    const onOpenChange = renderModal();
    fillBatch('3', 'test123');
    await submit();
    await waitFor(() => expect(bulkCreate).toHaveBeenCalledTimes(1));
    expect(onOpenChange).not.toHaveBeenCalled();
    expect((screen.getByLabelText('Subscription ID') as HTMLInputElement).value).toBe('test123');
    await submit();
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
  });

  it('gives each client a different random ID when Subscription ID is empty', async () => {
    mockHttp();
    renderModal();
    fillBatch('3', '');
    await submit();
    await waitFor(() => expect(bulkCreate).toHaveBeenCalledTimes(1));
    const subIds = subIdsOf(bulkCreate.mock.calls[0]);
    expect(subIds).toHaveLength(3);
    expect(new Set(subIds).size).toBe(3);
    for (const subId of subIds) expect(subId).toMatch(/^[a-z0-9]{16}$/);
  });
});

describe('ClientBulkAddModal number range', () => {
  beforeEach(() => {
    bulkCreate.mockClear();
    bulkCreate.mockResolvedValue(new Msg(true, '', { created: 1, skipped: [] }));
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('moves the last number along when the first one passes it', async () => {
    mockHttp();
    renderModal();
    fireEvent.click(screen.getByRole('button', { name: 'Select all' }));
    fireEvent.mouseDown(screen.getByLabelText('Method'));
    fireEvent.click(await screen.findByTitle('Prefix + Num + Postfix'));
    fireEvent.change(screen.getByLabelText('Prefix'), { target: { value: 'user' } });
    fireEvent.change(screen.getByLabelText('First'), { target: { value: '5' } });
    await submit();

    await waitFor(() => expect(bulkCreate).toHaveBeenCalledTimes(1));
    const payloads = bulkCreate.mock.calls[0][0] as { client: { email: string } }[];
    expect(payloads.map((p) => p.client.email)).toEqual(['user5']);
  });
});
