import { fireEvent, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { HostRecord } from '@/api/queries/useHostsQuery';
import HostFormModal from '@/pages/hosts/HostFormModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const ipv6 = '[2001:db8::a]:8443';
const cidr = '192.0.2.0/24';
const host = {
  groupId: 'g1',
  remark: 'Fixture host',
  inboundIds: [1],
  hosts: [ipv6, cidr],
} as HostRecord;

function renderHost(hosts = [ipv6, cidr]) {
  const save = vi.fn().mockResolvedValue({ success: true });
  renderWithProviders(
    <HostFormModal
      open
      mode="edit"
      host={{ ...host, hosts } as HostRecord}
      inboundOptions={[{ id: 1, remark: 'In', tag: 'in', protocol: 'vless' }]}
      existingHosts={[host]}
      save={save}
      onOpenChange={() => {}}
    />,
  );
  return save;
}

const inherited = ['', 'a.example:443'];

describe('Host address tags', () => {
  beforeEach(() => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it.each(['Edit', 'Copy'])(
    'keeps all addresses when Backspace is pressed on %s',
    async (action) => {
      const user = userEvent.setup();
      const save = renderHost();
      const button = screen.getByRole('button', { name: `${action} ${ipv6}` });
      button.focus();
      expect(document.activeElement).toBe(button);
      await user.keyboard('{Backspace}');

      expect(screen.getByRole('button', { name: `Remove ${ipv6}` })).not.toBeNull();
      expect(screen.getByRole('button', { name: `Remove ${cidr}` })).not.toBeNull();
      await user.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
      expect(save).toHaveBeenCalledWith(expect.objectContaining({ hosts: [ipv6, cidr] }));
    },
  );

  it('pastes single and mixed-delimiter addresses and copies the exact tag text', async () => {
    vi.stubGlobal('isSecureContext', true);
    const user = userEvent.setup();
    const save = renderHost();
    const address = await screen.findByRole('combobox', { name: 'Address' });
    await user.click(address);
    await user.paste('Example.TEST:444');
    expect(screen.getByRole('button', { name: 'Remove Example.TEST:444' })).not.toBeNull();
    await user.paste(
      'proxy.test;192.0.2.7:443,\r\n2001:db8::7\tother.test duplicate.test duplicate.test',
    );
    expect(screen.getByRole('button', { name: 'Remove 2001:db8::7' })).not.toBeNull();

    const copy = screen.getByRole('button', { name: `Copy ${ipv6}` });
    copy.focus();
    await user.keyboard('{Enter}');
    await waitFor(async () => expect(await navigator.clipboard.readText()).toBe(ipv6));
    const remark = screen.getByRole<HTMLInputElement>('textbox', { name: 'Remark' });
    await user.click(remark);
    await user.keyboard('{Control>}a{/Control}');
    await user.paste();
    expect(remark.value).toBe(ipv6);
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save).toHaveBeenCalledWith(
      expect.objectContaining({
        hosts: [
          ipv6,
          cidr,
          'Example.TEST:444',
          'proxy.test',
          '192.0.2.7:443',
          '2001:db8::7',
          'other.test',
          'duplicate.test',
        ],
      }),
    );
  });

  it('edits one tag with Enter, cancels with Escape and keeps removal working', async () => {
    const user = userEvent.setup();
    const save = renderHost();
    const address = await screen.findByRole('combobox', { name: 'Address' });
    await user.dblClick(screen.getByText(ipv6, { exact: true }));
    let edit = screen.getByRole('textbox', { name: `Edit ${ipv6}` });
    expect(document.activeElement).toBe(edit);
    expect(address.getAttribute('aria-expanded')).toBe('false');
    await user.clear(edit);
    await user.paste('[2001:db8::f]:8443');
    await user.keyboard('{Enter}');
    const replaced = screen.getByRole('button', { name: 'Edit [2001:db8::f]:8443' });
    expect(document.activeElement).toBe(replaced);
    expect(address.getAttribute('aria-expanded')).toBe('false');
    expect(save).not.toHaveBeenCalled();

    await user.keyboard('{Enter}');
    edit = screen.getByRole('textbox', { name: 'Edit [2001:db8::f]:8443' });
    await user.clear(edit);
    await user.type(edit, cidr);
    await user.keyboard('{Enter}');
    expect(await screen.findByText('This address is already in the list.')).not.toBeNull();
    expect(document.activeElement).toBe(edit);
    await user.clear(edit);
    await user.type(edit, 'cancelled.test');
    await user.keyboard('{Escape}');
    expect(screen.getByRole('dialog')).not.toBeNull();
    expect(document.activeElement).toBe(
      screen.getByRole('button', { name: 'Edit [2001:db8::f]:8443' }),
    );
    expect(screen.queryByText('cancelled.test')).toBeNull();

    fireEvent.paste(address, { clipboardData: { getData: () => 'append.test' } });
    await user.click(screen.getByRole('button', { name: 'Remove append.test' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save).toHaveBeenCalledWith(
      expect.objectContaining({ hosts: ['[2001:db8::f]:8443', cidr] }),
    );
  });

  it('saves the address being edited when the operator clicks Save', async () => {
    const user = userEvent.setup();
    const save = renderHost();
    await user.dblClick(screen.getByText(ipv6, { exact: true }));
    const editor = screen.getByRole('textbox', { name: `Edit ${ipv6}` });
    await user.clear(editor);
    await user.type(editor, 'replacement.test');
    await user.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save).toHaveBeenCalledWith(
      expect.objectContaining({ hosts: ['replacement.test', cidr] }),
    );
  });

  it('keeps an invalid draft and blocks saving until it is corrected', async () => {
    const user = userEvent.setup();
    const save = renderHost();
    await user.dblClick(screen.getByText(ipv6, { exact: true }));
    const editor = screen.getByRole<HTMLInputElement>('textbox', { name: `Edit ${ipv6}` });
    const saveButton = screen.getByRole('button', { name: 'Save' });
    await user.clear(editor);
    await user.type(editor, cidr);
    await user.click(saveButton);
    expect(await screen.findByText('This address is already in the list.')).not.toBeNull();
    expect(save).not.toHaveBeenCalled();
    expect(editor.value).toBe(cidr);
    expect(screen.getByRole('textbox', { name: `Edit ${ipv6}` })).toBe(editor);

    await user.clear(editor);
    await user.type(editor, 'corrected.test');
    await user.tab();
    const replacement = screen.getByRole('button', { name: 'Edit corrected.test' });
    expect(document.activeElement).not.toBe(replacement);
    await user.click(saveButton);
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save).toHaveBeenCalledWith(expect.objectContaining({ hosts: ['corrected.test', cidr] }));
  });

  it('keeps the inherited address of a host that also names one', async () => {
    const save = renderHost(inherited);
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]![0].hosts).toEqual(inherited);
  });

  it('removes the inherited address when its tag is removed', async () => {
    const save = renderHost(inherited);
    fireEvent.click(screen.getByRole('button', { name: 'Remove Inherits' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]![0].hosts).toEqual(['a.example:443']);
  });

  it('keeps an entry of a port alone when the port goes back to inherited', async () => {
    const save = renderHost([':8443', 'a.example:8443']);
    const port = screen.getByRole('spinbutton', { name: 'Port' });
    fireEvent.change(port, { target: { value: '1' } });
    fireEvent.change(port, { target: { value: '0' } });
    fireEvent.blur(port);
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]![0].hosts).toEqual(['', 'a.example']);
  });
});
