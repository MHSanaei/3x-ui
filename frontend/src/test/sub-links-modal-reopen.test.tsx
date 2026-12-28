import { render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, expect, it, vi } from 'vitest';

import type { ClientRecord } from '@/hooks/useClients';
import SubLinksModal from '@/pages/clients/SubLinksModal';
import { queryClient as panelQueryClient } from '@/queryClient';
import { HttpUtil } from '@/utils';

const subSettings = {
  enable: true,
  subURI: 'https://sub.test/',
  subJsonURI: '',
  subJsonEnable: false,
};
const alice = { id: 1, email: 'alice', subId: 'old' } as ClientRecord;

// The panel's 30s staleTime plus LazyMount keeping the modal mounted must not let a
// reopen export the subId verified on the previous open.
function renderModal() {
  const client = new QueryClient({ defaultOptions: panelQueryClient.getDefaultOptions() });
  const ui = (open: boolean) => (
    <QueryClientProvider client={client}>
      <SubLinksModal
        open={open}
        emails={['alice']}
        clients={[alice]}
        subSettings={subSettings}
        onOpenChange={() => {}}
      />
    </QueryClientProvider>
  );
  const view = render(ui(true));
  return { reopen: () => (view.rerender(ui(false)), view.rerender(ui(true))) };
}

afterEach(() => vi.restoreAllMocks());

it('verifies again on reopen and exports the rotated subId', async () => {
  const lookup = vi
    .spyOn(HttpUtil, 'post')
    .mockResolvedValue({ success: true, msg: '', obj: [{ id: 1, email: 'alice', subId: 'old' }] });
  const { reopen } = renderModal();
  await screen.findByText('https://sub.test/old');

  lookup.mockResolvedValue({
    success: true,
    msg: '',
    obj: [{ id: 1, email: 'alice', subId: 'new' }],
  });
  reopen();

  await screen.findByText('https://sub.test/new');
  expect(screen.queryByText('https://sub.test/old')).toBeNull();
  expect(lookup).toHaveBeenCalledTimes(2);
});

it('hides the previous links when the lookup fails on reopen', async () => {
  const lookup = vi
    .spyOn(HttpUtil, 'post')
    .mockResolvedValue({ success: true, msg: '', obj: [{ id: 1, email: 'alice', subId: 'old' }] });
  const { reopen } = renderModal();
  await screen.findByText('https://sub.test/old');

  lookup.mockResolvedValue({ success: false, msg: 'down', obj: null });
  reopen();

  await waitFor(() => expect(lookup).toHaveBeenCalledTimes(2));
  await screen.findByText(/Could not verify 1 selected/);
  expect(screen.queryByText('https://sub.test/old')).toBeNull();
});
