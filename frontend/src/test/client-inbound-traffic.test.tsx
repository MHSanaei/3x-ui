import { fireEvent, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import { HttpUtil } from '@/utils';
import { keys } from '@/api/queryKeys';
import type { ClientInboundUsage } from '@/generated/zod';
import ClientInboundTraffic from '@/pages/clients/ClientInboundTraffic';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

const email = 'traffic@example.test';
const first: ClientInboundUsage = {
  inboundId: 1,
  inboundName: 'First inbound',
  up: 1024,
  down: 2048,
  startedAt: Date.UTC(2026, 11, 2, 6, 16, 38),
  synchronizedAt: 0,
  attachment: 'attached',
  awaitingReset: false,
};

function renderTraffic(rows: ClientInboundUsage[]) {
  const queryClient = makeTestQueryClient();
  const key = keys.clients.inboundTraffic(1, email);
  queryClient.setQueryDefaults(key, { staleTime: Infinity });
  queryClient.setQueryData(key, rows);
  return renderWithProviders(
    <table>
      <tbody>
        <ClientInboundTraffic id={1} email={email} inboundsById={{}} protocolColors={{}} />
      </tbody>
    </table>,
    { queryClient },
  );
}

describe('ClientInboundTraffic', () => {
  it('shows the remaining rows and their measurement dates from the overflow button', async () => {
    renderTraffic([
      first,
      { ...first, inboundId: 2, inboundName: 'Second inbound' },
      { ...first, inboundId: 3, inboundName: 'Idle inbound', startedAt: 0, up: 0, down: 0 },
    ]);

    expect(screen.getByText('Traffic by inbound').tagName).toBe('TD');
    expect(screen.getByText('First inbound')).toBeTruthy();
    expect(screen.queryByText('Second inbound')).toBeNull();

    const more = screen.getByRole('button', { name: /\+2 · Traffic by inbound/ });
    expect(more.getAttribute('aria-expanded')).toBe('false');
    fireEvent.click(more);

    const second = await screen.findByRole('button', { name: /Second inbound/ });
    expect(screen.getByText('No data')).toBeTruthy();
    expect(more.getAttribute('aria-expanded')).toBe('true');
    fireEvent.mouseEnter(second);
    expect(await screen.findByText(/Measured since/)).toBeTruthy();

    fireEvent.click(more);
    expect(more.getAttribute('aria-expanded')).toBe('false');
    await waitFor(() => expect(screen.queryByText('Second inbound')).toBeNull(), { timeout: 2500 });
  });

  it('cancels a closed dialog and isolates a recreated client with the same email', async () => {
    const queryClient = makeTestQueryClient();
    queryClient.setQueryData(keys.clients.inboundTraffic(1, email), [first]);
    const get = vi.spyOn(HttpUtil, 'get').mockImplementation(() => new Promise(() => {}));
    try {
      const dialog = (id: number) =>
        renderWithProviders(
          <table>
            <tbody>
              <ClientInboundTraffic id={id} email={email} inboundsById={{}} protocolColors={{}} />
            </tbody>
          </table>,
          { queryClient },
        );
      const old = dialog(1);
      await waitFor(() => expect(get).toHaveBeenCalledTimes(1));
      const signal = get.mock.calls[0]?.[2]?.signal;
      old.unmount();
      expect(signal?.aborted).toBe(true);
      const current = dialog(2);
      await waitFor(() => expect(get).toHaveBeenCalledTimes(2));
      expect(get.mock.calls[1]?.[0]).toBe('/panel/api/clients/inboundTraffic/2');
      expect(screen.queryByText('First inbound')).toBeNull();
      current.unmount();
    } finally {
      get.mockRestore();
    }
  });

  it('hides cached rows when refetch fails', async () => {
    const queryClient = makeTestQueryClient();
    queryClient.setQueryData(keys.clients.inboundTraffic(1, email), [first]);
    const get = vi.spyOn(HttpUtil, 'get').mockRejectedValue(new Error('offline'));
    try {
      renderWithProviders(
        <table>
          <tbody>
            <ClientInboundTraffic id={1} email={email} inboundsById={{}} protocolColors={{}} />
          </tbody>
        </table>,
        { queryClient },
      );
      expect(await screen.findByText('Could not load traffic by inbound.')).toBeTruthy();
      expect(screen.queryByText('First inbound')).toBeNull();
    } finally {
      get.mockRestore();
    }
  });

  it('omits the overflow button for a single row', () => {
    renderTraffic([first]);
    expect(screen.getByText('First inbound')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /\+\d/ })).toBeNull();
  });
});
