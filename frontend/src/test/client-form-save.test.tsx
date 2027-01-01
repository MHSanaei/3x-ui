import { describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import ClientFormModal from '@/pages/clients/ClientFormModal';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import type { ExternalLink } from '@/schemas/client';
import type { ExternalLinkInput } from '@/schemas/external-link';
import { renderWithProviders } from './test-utils';

const inbound = (id: number, protocol: string, rest: Partial<InboundOption> = {}) =>
  ({ id, port: 40000 + id, protocol, tag: `in-${id}`, enable: true, ...rest }) as InboundOption;

const TROJAN = inbound(1, 'trojan');
const SS_2022 = inbound(2, 'shadowsocks', { ssMethod: '2022-blake3-aes-128-gcm' });
const REALITY = inbound(3, 'vless', { tlsFlowCapable: true });
const AWG = inbound(4, 'amneziawg');
const WG = inbound(5, 'wireguard');

function renderForm(
  client: Partial<ClientRecord>,
  inbounds: InboundOption[],
  externalLinks: ExternalLink[] = [],
) {
  const save = vi.fn().mockResolvedValue({ success: false });
  renderWithProviders(
    <ClientFormModal
      open
      mode="edit"
      client={{ email: 'alice', subId: 'alice-sub', enable: true, ...client } as ClientRecord}
      inbounds={inbounds}
      attachedIds={inbounds.map((row) => row.id)}
      attachedExternalLinks={externalLinks}
      save={save}
      onOpenChange={() => {}}
    />,
  );
  return save;
}

async function saved(save: ReturnType<typeof vi.fn>, call: number) {
  const button = screen.getByRole('button', { name: /save/i });
  fireEvent.click(button);
  await waitFor(() => expect(save).toHaveBeenCalledTimes(call));
  await waitFor(() => expect(button.className).not.toContain('loading'));
  return save.mock.calls[call - 1][0] as Record<string, unknown>;
}

const openCredentials = async () =>
  fireEvent.click(await screen.findByRole('tab', { name: 'Credentials' }));

async function pickFlow(label: string) {
  fireEvent.mouseDown(await screen.findByLabelText('Flow'));
  const option = await waitFor(() => {
    const found = [...document.querySelectorAll('.ant-select-item-option')].filter(
      (el) => el.textContent === label,
    );
    expect(found).not.toHaveLength(0);
    return found.at(-1)!;
  });
  fireEvent.click(option);
}

const activeTab = () => document.querySelector('.ant-tabs-tab-active')?.textContent;

describe('ClientFormModal save', () => {
  // The refused field sat on a tab out of sight, so the button looked dead.
  it('opens the tab of the field that stops a save', async () => {
    const save = renderForm({ privateKey: 'k', publicKey: 'p', keepAlive: '20-25' }, [AWG, WG]);
    await screen.findByRole('tab', { name: 'Credentials' });
    fireEvent.click(screen.getByRole('button', { name: /save/i }));
    await waitFor(() => expect(activeTab()).toBe('Credentials'));
    const keepAlive = await screen.findByLabelText('Keepalive (seconds)');
    expect(keepAlive.getAttribute('aria-invalid')).toBe('true');

    fireEvent.change(keepAlive, { target: { value: '25' } });
    const limit = screen.getByLabelText('WireGuard · Device limit');
    fireEvent.change(limit, { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: /save/i }));
    await waitFor(() => expect(activeTab()).toBe('Basics'));
    expect(save).not.toHaveBeenCalled();
  });

  // Trojan and Shadowsocks 2022 share the field, and the server gives the latter a key of its own.
  it('leaves the password of a client alone when one of its inbounds wants a 2022 key', async () => {
    const save = renderForm({ password: 'letters-of-alice' }, [TROJAN, SS_2022]);
    await openCredentials();
    const password = (await screen.findByLabelText('Password')) as HTMLInputElement;
    expect(password.value).toBe('letters-of-alice');
    expect((await saved(save, 1)).password).toBe('letters-of-alice');
  });

  // The prefix goes in front of every node name as it is, so its last space is part of the name.
  it('keeps the space at the end of a name prefix', async () => {
    const link = { id: 1, kind: 'subscription', value: 'https://sub.example/a', remark: '' };
    const save = renderForm(
      { password: 'p' },
      [TROJAN],
      [{ ...link, enable: true, expiryTime: 0, namePrefix: '[zjh] ' } as ExternalLink],
    );
    await saved(save, 1);
    const { externalLinks } = save.mock.calls[0][1] as { externalLinks: ExternalLinkInput[] };
    expect(externalLinks.map((row) => row.namePrefix)).toEqual(['[zjh] ']);
  });

  it('sends a flow again that was changed back after a save that failed halfway', async () => {
    const save = renderForm({ flow: '' }, [REALITY]);
    await openCredentials();
    await pickFlow('xtls-rprx-vision');
    expect((await saved(save, 1)).flow).toBe('xtls-rprx-vision');
    await pickFlow('None');
    expect((await saved(save, 2)).flow).toBe('');
  });

  it('sends a keepalive again that was emptied after a save that failed halfway', async () => {
    const save = renderForm({ privateKey: 'stored', publicKey: 'stored' }, [AWG]);
    await openCredentials();
    const keepAlive = await screen.findByLabelText('Keepalive (seconds)');
    fireEvent.change(keepAlive, { target: { value: '25' } });
    expect((await saved(save, 1)).keepAlive).toBe(25);
    fireEvent.change(keepAlive, { target: { value: '' } });
    expect((await saved(save, 2)).keepAlive).toBe(0);
  });
});
