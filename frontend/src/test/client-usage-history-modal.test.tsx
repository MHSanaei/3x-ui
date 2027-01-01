import { act, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';

import ClientUsageHistoryModal from '@/components/clients/ClientUsageHistoryModal';
import { setDatepicker } from '@/hooks/useDatepicker';
import { HttpUtil } from '@/utils';

const GiB = 1024 ** 3;

const history = {
  email: 'client@example.com',
  lifetimeUp: 10 * GiB,
  lifetimeDown: 20 * GiB,
  currentUp: GiB,
  currentDown: 2 * GiB,
  windows: [
    {
      id: 1,
      email: 'client@example.com',
      at: 1735689600000,
      up: 9 * GiB,
      down: 18 * GiB,
      reason: 'renew',
    },
  ],
  nodes: [{ nodeId: 7, nodeName: 'de-fra-1', up: 3 * GiB, down: 4 * GiB }],
  changes: [
    {
      id: 1,
      email: 'client@example.com',
      at: 1735776000000,
      field: 'dataLimit',
      oldValue: String(10 * GiB),
      newValue: String(20 * GiB),
      source: 'panel',
    },
  ],
};

function openModal() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={queryClient}>
      <ClientUsageHistoryModal open email="client@example.com" onClose={() => {}} />
    </QueryClientProvider>,
  );
}

describe('ClientUsageHistoryModal', () => {
  afterEach(() => act(() => setDatepicker('gregorian')));

  it('shows its dates in the calendar the panel is set to', async () => {
    act(() => setDatepicker('jalalian'));
    vi.spyOn(HttpUtil, 'get').mockResolvedValue({ success: true, msg: '', obj: history });

    openModal();

    await waitFor(() => {
      expect(screen.getByText('Past cycles')).toBeTruthy();
    });
    // 2025-01-01 and 2025-01-02 are in Dey 1403: the cycle's time and the change's time.
    expect(screen.getAllByText(/۱۴۰۳/)).toHaveLength(2);
  });

  it('shows lifetime totals, per-node usage and the change log', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue({
      success: true,
      msg: '',
      obj: history,
    });

    openModal();

    // The content sections appear once the (mocked) fetch resolves.
    await waitFor(() => {
      expect(screen.getByText('Lifetime traffic')).toBeTruthy();
    });
    // The modal title carries the email; the rest of the sections:
    expect(screen.getByText(/Usage & change history/)).toBeTruthy();
    expect(screen.getByText('Lifetime traffic')).toBeTruthy();
    expect(screen.getByText(/^Current cycle/)).toBeTruthy();
    // The per-node section carries its own up/down columns.
    expect(screen.getByText('Usage by node')).toBeTruthy();
    expect(screen.getByText('de-fra-1')).toBeTruthy();
    // The change log renders the renewed data limit with its source.
    expect(screen.getByText('Changes')).toBeTruthy();
    expect(screen.getByText('panel')).toBeTruthy();
  });

  it('renders the closed cycles table with the renew reason', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue({
      success: true,
      msg: '',
      obj: history,
    });

    openModal();

    await waitFor(() => {
      expect(screen.getByText('Past cycles')).toBeTruthy();
    });
    expect(screen.getByText('renewed')).toBeTruthy();
  });

  it.each([
    ['expiry', '0', '∞'],
    ['expiry', String(-2 * 86_400_000), 'Start After First Use: \u20662d\u2069'],
    ['dataLimit', '0', '∞'],
    ['limitIp', '0', '∞'],
    ['limitHwid', '0', '∞'],
    ['enable', 'false', 'Disabled'],
    ['limitIp', '3', '3'],
  ])('reads the %s value %s as %s', async (field, newValue, shown) => {
    const change = { ...history.changes[0]!, field, oldValue: '', newValue };
    vi.spyOn(HttpUtil, 'get').mockResolvedValue({
      success: true,
      msg: '',
      obj: { ...history, changes: [change] },
    });
    openModal();
    const changes = (await screen.findByText('New')).closest('table')!;
    const cells = changes.querySelectorAll('tbody tr.ant-table-row td');
    expect(cells[3]!.textContent).toBe(shown);
  });

  it('shows the empty state for a client without history', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue({
      success: true,
      msg: '',
      obj: {
        email: 'fresh@example.com',
        lifetimeUp: 0,
        lifetimeDown: 0,
        currentUp: 0,
        currentDown: 0,
        windows: [],
        nodes: [],
        changes: [],
      },
    });

    openModal();

    await waitFor(() => {
      expect(screen.getByText('No usage or change history yet.')).toBeTruthy();
    });
    expect(screen.queryByText('Usage by node')).toBeNull();
  });
});
