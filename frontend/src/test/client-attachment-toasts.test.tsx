import { useState } from 'react';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { DBInbound } from '@/models/dbinbound';
import AttachExistingClientsModal from '@/pages/inbounds/clients/AttachExistingClientsModal';
import DetachClientsModal from '@/pages/inbounds/clients/DetachClientsModal';
import { HttpUtil } from '@/utils';

import { PageMessages, renderWithProviders } from './test-utils';

const inbound = new DBInbound({ id: 7, port: 443, protocol: 'vless', tag: 'edge', settings: '{}' });
const client = {
  id: 1,
  email: 'alice@test',
  alreadyAttached: false,
  inScope: true,
  enable: true,
  group: '',
  comment: '',
};

// Owns the toasts and unmounts a closed dialog, as the inbounds page does.
function Page({ kind }: { kind: 'attach' | 'detach' }) {
  const [open, setOpen] = useState(true);
  const close = () => setOpen(false);
  return (
    <>
      <PageMessages />
      {kind === 'attach' ? (
        <AttachExistingClientsModal open={open} target={inbound} onClose={close} />
      ) : (
        <DetachClientsModal open={open} source={inbound} onClose={close} />
      )}
    </>
  );
}

afterEach(() => vi.restoreAllMocks());

describe('the result of attaching or detaching clients', () => {
  it.each([
    ['attach', 0, 'Attached 4, skipped 0.'],
    ['attach', 3, 'Attached 4, skipped 0, errors 3.'],
    ['detach', 0, 'Detached 4, skipped 0.'],
    ['detach', 3, 'Detached 4, skipped 0, errors 3.'],
  ] as const)(
    'stays on screen after the %s dialog closes (%i errors)',
    async (kind, errors, text) => {
      const result = { attached: 4, detached: 4, skipped: 0, errors };
      vi.spyOn(HttpUtil, 'get').mockImplementation((async (url: string) => ({
        success: true,
        obj: url.endsWith('/job-1')
          ? { running: false, result }
          : { items: [client], eligible: 1, total: 1, attached: 1, groups: [] },
      })) as never);
      vi.spyOn(HttpUtil, 'post').mockResolvedValue({
        success: true,
        obj: { jobId: 'job-1' },
      } as never);
      renderWithProviders(<Page kind={kind} />);
      fireEvent.click(await screen.findByRole('checkbox', { name: client.email }));
      fireEvent.click(document.querySelector('.ant-modal-footer .ant-btn-primary')!);

      await waitFor(() => expect(document.querySelector('.ant-modal-footer')).toBeNull());
      expect(await screen.findByText(text)).toBeTruthy();
    },
  );
});
