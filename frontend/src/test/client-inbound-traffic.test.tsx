import { fireEvent, screen, waitFor } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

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
  const key = keys.clients.inboundTraffic(email);
  queryClient.setQueryDefaults(key, { staleTime: Infinity });
  queryClient.setQueryData(key, rows);
  return renderWithProviders(
    <table>
      <tbody>
        <ClientInboundTraffic email={email} inboundsById={{}} protocolColors={{}} />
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

  it('omits the overflow button for a single row', () => {
    renderTraffic([first]);
    expect(screen.getByText('First inbound')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /\+\d/ })).toBeNull();
  });
});
