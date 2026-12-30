import { useState, type ComponentProps } from 'react';
import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { ConfigProvider } from 'antd';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import type { HostRecord } from '@/api/queries/useHostsQuery';
import HostFormModal from '@/pages/hosts/HostFormModal';
import { HttpUtil, Msg } from '@/utils';
import { chooseSelectOption, renderWithProviders } from './test-utils';

const inboundOptions = [{ id: 1, remark: 'Fixture inbound', tag: 'in', protocol: 'vless' }];
const first = {
  groupId: 'first',
  remark: 'First host',
  inboundIds: [1],
  hosts: ['first.example.test'],
  port: 8443,
} as HostRecord;
const second = {
  ...first,
  groupId: 'second',
  remark: 'Second host',
  hosts: ['second.example.test'],
  port: 443,
} as HostRecord;

function Sessions({ save }: { save: ComponentProps<typeof HostFormModal>['save'] }) {
  const [host, setHost] = useState<HostRecord | null>(null);
  const [open, setOpen] = useState(false);
  function show(next: HostRecord | null) {
    setHost(next);
    setOpen(true);
  }
  return (
    <ConfigProvider theme={{ token: { motion: false } }}>
      <button onClick={() => show(null)}>New session</button>
      <button onClick={() => show(first)}>First session</button>
      <button onClick={() => show(second)}>Second session</button>
      <button onClick={() => setOpen(false)}>Close externally</button>
      <HostFormModal
        open={open}
        mode={host ? 'edit' : 'add'}
        host={host}
        inboundOptions={inboundOptions}
        existingHosts={[first, second]}
        save={save}
        onOpenChange={setOpen}
      />
    </ConfigProvider>
  );
}

async function openSession(name = 'New session') {
  fireEvent.click(screen.getByRole('button', { name }));
  return screen.findByRole<HTMLInputElement>('textbox', { name: 'Remark' });
}

function fillDraft(remark: HTMLElement) {
  fireEvent.change(remark, { target: { value: 'Draft host' } });
  const inbound = screen.getByRole('combobox', { name: 'Inbounds' });
  chooseSelectOption(inbound.id, 'Fixture inbound');
  fireEvent.change(screen.getByRole('spinbutton', { name: 'Port' }), { target: { value: '9443' } });
  const address = screen.getByRole('combobox', { name: 'Address' });
  fireEvent.change(address, { target: { value: 'draft.example.test,' } });
}

async function closeSession() {
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
}

describe('Host form sessions', () => {
  beforeEach(() => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
  });

  it.each(['success', 'rejection', 'error', 'cancel'])(
    'starts from Add defaults after a previous %s',
    async (result) => {
      const save = vi.fn().mockResolvedValue({ success: result === 'success', msg: 'Cannot save' });
      if (result === 'error') {
        save.mockRejectedValue(new Error('Request failed'));
        vi.spyOn(console, 'error').mockImplementation(() => {});
      }
      renderWithProviders(<Sessions save={save} />);
      const remark = await openSession();
      fillDraft(remark);
      if (result !== 'cancel') {
        fireEvent.click(screen.getByRole('button', { name: 'Save' }));
        await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
        expect(save).toHaveBeenCalledWith(
          expect.objectContaining({
            remark: 'Draft host',
            port: 9443,
            hosts: ['draft.example.test'],
          }),
        );
      }
      if (result === 'success') {
        await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
      } else {
        expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Remark' }).value).toBe(
          'Draft host',
        );
        await closeSession();
      }

      expect((await openSession()).value).toBe('');
      expect(screen.getByRole<HTMLInputElement>('spinbutton', { name: 'Port' }).value).toBe('0');
      expect(screen.queryByRole('button', { name: 'Remove draft.example.test' })).toBeNull();
      expect(screen.queryByRole('button', { name: 'Remove Fixture inbound' })).toBeNull();
    },
  );

  it('loads a different Edit host and then opens a clean Add form', async () => {
    renderWithProviders(<Sessions save={vi.fn()} />);
    expect((await openSession('First session')).value).toBe('First host');
    expect((await openSession('Second session')).value).toBe('Second host');
    expect(screen.getByRole('button', { name: 'Remove second.example.test' })).not.toBeNull();
    await closeSession();
    expect((await openSession()).value).toBe('');
    expect(screen.queryByRole('button', { name: 'Remove second.example.test' })).toBeNull();
  });

  it('keeps a later session open when a cancelled request finishes', async () => {
    let resolve!: (value: { success: boolean }) => void;
    const pending = new Promise<{ success: boolean }>((done) => {
      resolve = done;
    });
    const save = vi.fn().mockReturnValue(pending);
    renderWithProviders(<Sessions save={save} />);
    await openSession('First session');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    fireEvent.click(screen.getByRole('button', { name: 'Close externally' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect((await openSession('Second session')).value).toBe('Second host');
    await act(async () => resolve({ success: true }));
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Remark' }).value).toBe(
      'Second host',
    );
  });

  it('offers template variables in the host remark field', async () => {
    renderWithProviders(<Sessions save={vi.fn()} />);
    const remark = await openSession();
    fireEvent.click(screen.getByRole('button', { name: 'Template Variables' }));
    fireEvent.click(await screen.findByText('{{EMAIL}}'));
    expect(remark.value).toBe('{{EMAIL}}');
  });
});
