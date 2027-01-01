import { describe, it, expect, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import ClientFormModal, { parseAllowedIPsList } from '@/pages/clients/ClientFormModal';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import { renderWithProviders } from './test-utils';

describe('parseAllowedIPsList', () => {
  it('splits, trims, and drops empty entries', () => {
    expect(parseAllowedIPsList(' 10.0.0.2/32 , 10.0.0.3/32,')).toEqual([
      '10.0.0.2/32',
      '10.0.0.3/32',
    ]);
  });

  it('returns an empty array for a blank string', () => {
    expect(parseAllowedIPsList('')).toEqual([]);
  });
});

const inbound = (id: number, protocol: string, remark: string) =>
  ({ id, port: 51820 + id, protocol, tag: `in-${id}`, remark, enable: true }) as InboundOption;

const WG_A = inbound(7, 'wireguard', 'Paris');
const WG_B = inbound(8, 'wireguard', 'Oslo');
const AWG = inbound(10, 'amneziawg', 'Rome');
const VLESS = {
  ...inbound(3, 'vless', 'Reality'),
  tlsFlowCapable: true,
} as InboundOption;

const TUNNEL_CLIENT = {
  email: 'peer',
  subId: 'peer-sub',
  privateKey: 'stored-private',
  publicKey: 'stored-public',
  preSharedKey: 'stored-psk',
  allowedIPs: '10.0.0.2/32',
  keepAlive: 25,
  enable: true,
} as unknown as ClientRecord;

function renderForm(options: {
  client?: ClientRecord;
  inbounds: InboundOption[];
  attachedIds: number[];
  tunnelAllowedIPs?: Record<number, string>;
}) {
  const save = vi.fn().mockResolvedValue({ success: true });
  renderWithProviders(
    <ClientFormModal
      open
      mode="edit"
      client={options.client ?? TUNNEL_CLIENT}
      inbounds={options.inbounds}
      attachedIds={options.attachedIds}
      tunnelAllowedIPs={options.tunnelAllowedIPs}
      save={save}
      onOpenChange={() => {}}
    />,
  );
  return save;
}

async function openCredentials() {
  fireEvent.click(await screen.findByRole('tab', { name: 'Credentials' }));
}

async function savedPayload(save: ReturnType<typeof vi.fn>) {
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(save).toHaveBeenCalled());
  return save.mock.calls[0][0] as Record<string, unknown>;
}

describe('ClientFormModal tunnel peers', () => {
  it('gives every tunnel inbound its own address field', async () => {
    const save = renderForm({
      inbounds: [WG_A, WG_B, AWG],
      attachedIds: [7, 8, 10],
      tunnelAllowedIPs: { 7: '10.0.0.2/32', 8: '10.0.1.2/32', 10: '10.8.1.2/32' },
    });
    await openCredentials();
    const oslo = await screen.findByLabelText(/WireGuard Allowed IPs.*Oslo/);
    expect((oslo as HTMLInputElement).value).toBe('10.0.1.2/32');
    fireEvent.change(oslo, { target: { value: '10.0.1.9/32, fd00::9/128' } });

    const payload = await savedPayload(save);
    expect(payload.allowedIPsByInbound).toEqual({
      7: ['10.0.0.2/32'],
      8: ['10.0.1.9/32', 'fd00::9/128'],
      10: ['10.8.1.2/32'],
    });
    expect(payload).not.toHaveProperty('allowedIPs');
  });

  it('sends the one address of a client on a single tunnel inbound', async () => {
    const save = renderForm({ inbounds: [WG_A, WG_B], attachedIds: [7] });
    await openCredentials();
    const field = await screen.findByLabelText('WireGuard Allowed IPs');
    fireEvent.change(field, { target: { value: '10.0.0.7/32' } });
    const payload = await savedPayload(save);
    expect(payload.allowedIPsByInbound).toEqual({ 7: ['10.0.0.7/32'] });
  });

  it('names the inbound of an address when the other tunnel inbound is detached', async () => {
    const save = renderForm({
      inbounds: [WG_A, AWG],
      attachedIds: [7, 10],
      tunnelAllowedIPs: { 7: '10.0.0.2/32', 10: '10.8.1.2/32' },
    });
    fireEvent.click(await screen.findByRole('button', { name: /remove.*in-10|remove.*Rome/i }));
    await openCredentials();
    fireEvent.change(await screen.findByLabelText('WireGuard Allowed IPs'), {
      target: { value: '10.0.0.7/32' },
    });
    const payload = await savedPayload(save);
    expect(payload.allowedIPsByInbound).toEqual({ 7: ['10.0.0.7/32'] });
    expect(payload).not.toHaveProperty('allowedIPs');
  });

  it('removes a preshared key and a keepalive that were emptied', async () => {
    const save = renderForm({ inbounds: [AWG], attachedIds: [10] });
    await openCredentials();
    fireEvent.change(await screen.findByLabelText('AmneziaWG Pre-Shared Key'), {
      target: { value: '' },
    });
    fireEvent.change(screen.getByLabelText('Keepalive (seconds)'), { target: { value: '' } });
    const payload = await savedPayload(save);
    expect(payload.preSharedKey).toBe('');
    expect(payload.keepAlive).toBe(0);
  });
});

describe('ClientFormModal fields that depend on the inbounds', () => {
  const client = {
    email: 'reality',
    subId: 'reality-sub',
    uuid: '11111111-1111-1111-1111-111111111111',
    flow: 'xtls-rprx-vision',
    security: 'aes-128-gcm',
    reverse: { tag: 'bridge' },
    enable: true,
  } as unknown as ClientRecord;

  it('keeps them when the inbound options did not load', async () => {
    const save = renderForm({ client, inbounds: [], attachedIds: [3] });
    await screen.findByRole('button', { name: 'Save' });
    const payload = await savedPayload(save);
    expect(payload).not.toHaveProperty('flow');
    expect(payload).toMatchObject({ security: 'aes-128-gcm', reverse: { tag: 'bridge' } });
  });

  it('leaves each inbound its own flow unless the flow was changed', async () => {
    const save = renderForm({ client, inbounds: [VLESS], attachedIds: [3] });
    await screen.findByRole('button', { name: 'Save' });
    const payload = await savedPayload(save);
    expect(payload).not.toHaveProperty('flow');
    expect(payload.reverse).toEqual({ tag: 'bridge' });
  });
});
