import { expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import ClientFormModal from '@/pages/clients/ClientFormModal';
import { Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

function renderEdit(expiryTime: number) {
  const save = vi.fn().mockResolvedValue(new Msg(true, '', null));
  renderWithProviders(
    <ClientFormModal
      open
      mode="edit"
      client={{
        email: 'delayed@example.com',
        uuid: '11111111-1111-1111-1111-111111111111',
        subId: 'delayed-sub',
        enable: true,
        expiryTime,
      }}
      attachedIds={[1]}
      inbounds={[{ id: 1, protocol: 'vless', tag: 'delayed' }]}
      save={save}
      onOpenChange={() => {}}
    />,
  );
  return save;
}

async function savedExpiry(save: ReturnType<typeof renderEdit>) {
  fireEvent.click(await screen.findByRole('button', { name: 'Save' }));
  await waitFor(() => expect(save).toHaveBeenCalledOnce());
  return save.mock.calls[0][0].expiryTime;
}

it.each([
  { period: '6 hours', expiryTime: -6 * 3_600_000 },
  { period: '36 hours', expiryTime: -36 * 3_600_000 },
  { period: 'an odd number of milliseconds', expiryTime: -12_345_679 },
])(
  'keeps a delayed start of $period when the client is saved unchanged',
  async ({ expiryTime }) => {
    expect(await savedExpiry(renderEdit(expiryTime))).toBe(expiryTime);
  },
);

it.each([
  { label: 'never expires', expiryTime: 0 },
  { label: 'an unchanged positive absolute timestamp', expiryTime: 946_684_800_000 },
])('keeps $label expiryTime $expiryTime when saved unchanged', async ({ expiryTime }) => {
  expect(await savedExpiry(renderEdit(expiryTime))).toBe(expiryTime);
});

it('does not turn a typed period under a millisecond into never expires', async () => {
  const save = renderEdit(-86_400_000);
  fireEvent.change(await screen.findByRole('spinbutton', { name: 'Duration (days)' }), {
    target: { value: '0.000000001' },
  });
  expect(await savedExpiry(save)).toBe(-1);
});
