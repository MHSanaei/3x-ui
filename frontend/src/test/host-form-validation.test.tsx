import { fireEvent, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import type { HostRecord } from '@/api/queries/useHostsQuery';
import HostFormModal from '@/pages/hosts/HostFormModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const host = {
  groupId: 'g1',
  remark: 'DE WS',
  inboundIds: [1],
  hosts: ['a.example.com'],
  security: 'same',
} as HostRecord;

function openForm(stored: Partial<HostRecord> = {}) {
  const save = vi.fn().mockResolvedValue({ success: true });
  renderWithProviders(
    <HostFormModal
      open
      mode="edit"
      host={{ ...host, ...stored } as HostRecord}
      inboundOptions={[{ id: 1, remark: 'in', tag: 'in', protocol: 'vless' }]}
      existingHosts={[host]}
      save={save}
      onOpenChange={() => {}}
    />,
  );
  return save;
}

const activeTabs = () =>
  [...document.querySelectorAll('[role="tab"][aria-selected="true"]')].map((tab) =>
    tab.textContent?.trim(),
  );

describe('Host form validation', () => {
  beforeEach(() => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
  });

  it.each(['70000', 'abc', '1-5'])('refuses the VLESS route %s in its own tab', async (route) => {
    const save = openForm();
    fireEvent.change(screen.getByLabelText('VLESS route'), { target: { value: route } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText('Enter a single number between 0 and 65535')).toBeTruthy();
    await waitFor(() => expect(activeTabs()).toEqual(['Advanced', 'General']));
    expect(save).not.toHaveBeenCalled();
  });

  it('refuses a new tag the rule does not allow', async () => {
    const user = userEvent.setup();
    const save = openForm({ tags: ['EU'] });
    await user.type(screen.getByRole('combobox', { name: 'Tags' }), 'cdn{Enter}');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText('Invalid tag')).toBeTruthy();
    expect(activeTabs()[0]).toBe('Basic');
    expect(save).not.toHaveBeenCalled();
  });

  it('saves a host whose stored tags are older than the rule', async () => {
    const save = openForm({ tags: ['cdn', 'not valid'] });
    fireEvent.change(screen.getByRole('textbox', { name: 'Remark' }), {
      target: { value: 'renamed' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]![0]).toMatchObject({ remark: 'renamed', tags: ['cdn', 'not valid'] });
  });

  it('saves a mux the host has switched off as it was', async () => {
    const save = openForm({ muxParams: '{"enabled":false}', vlessRoute: '443', tags: ['EU:1'] });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]![0]).toMatchObject({
      muxParams: '{"enabled":false}',
      vlessRoute: '443',
      tags: ['EU:1'],
    });
  });
});
