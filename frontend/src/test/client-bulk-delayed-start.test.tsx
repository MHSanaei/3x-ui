import { expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import ClientBulkAddModal from '@/pages/clients/ClientBulkAddModal';
import { Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const { bulkCreate } = vi.hoisted(() => ({ bulkCreate: vi.fn() }));
vi.mock('@/hooks/useClients', () => ({ useClients: () => ({ bulkCreate }) }));

// The server decodes the period into an integer and refuses the whole batch over a fraction.
it.each([
  { days: '0.7', expiryTime: -60_480_000 },
  { days: '0.000000001', expiryTime: -1 },
])('sends a first-use period of $days days in whole milliseconds', async ({ days, expiryTime }) => {
  bulkCreate.mockReset().mockResolvedValue(new Msg(true, '', { created: 1, skipped: [] }));
  renderWithProviders(
    <ClientBulkAddModal
      open
      inbounds={[{ id: 1, protocol: 'vless', tag: 'delayed' }]}
      onOpenChange={() => {}}
    />,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Select all' }));
  fireEvent.click(screen.getByRole('switch', { name: 'Start After First Use' }));
  fireEvent.change(await screen.findByRole('spinbutton', { name: 'Duration (days)' }), {
    target: { value: days },
  });
  fireEvent.click(screen.getByRole('button', { name: 'Create' }));
  await waitFor(() => expect(bulkCreate).toHaveBeenCalledOnce());
  expect(bulkCreate.mock.calls[0]![0][0].client.expiryTime).toBe(expiryTime);
});
