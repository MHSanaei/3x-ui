import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { useState } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import ClientInfoModal from '@/pages/clients/ClientInfoModal';
import ClientQrModal from '@/pages/clients/ClientQrModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const alice = { id: 1, email: 'alice@example.test', subId: 'a', enable: true } as ClientRecord;
const bob = { id: 2, email: 'bob@example.test', subId: 'b', enable: true } as ClientRecord;

function deferred() {
  let resolve!: (msg: Msg) => void;
  const promise = new Promise<Msg>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('Client info dialog', () => {
  function Subject() {
    const [client, setClient] = useState(alice);
    return (
      <>
        <button onClick={() => setClient(bob)}>Show Bob</button>
        <ClientInfoModal
          open
          client={client}
          inboundsById={{}}
          isOnline={false}
          onOpenChange={() => {}}
        />
      </>
    );
  }

  it.each([
    ['IP Log', '/panel/api/clients/ips/', ['203.0.113.7']],
    ['HWID Devices', '/panel/api/clients/hwids/', [{ id: 7, hwid: 'phone', blocked: false }]],
  ])('does not show the %s of the client before it', async (log, path, obj) => {
    const late = deferred();
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockImplementation(async (url) =>
        url === path + encodeURIComponent(alice.email) ? late.promise : new Msg(true, '', []),
      );
    renderWithProviders(<Subject />);
    const openLog = () => screen.getByRole('button', { name: new RegExp(log) });
    fireEvent.click(openLog());
    await waitFor(() => expect(post).toHaveBeenCalled());

    fireEvent.click(screen.getByText('Show Bob'));
    await screen.findByText(`Client Information — ${bob.email}`);
    await act(async () => late.resolve(new Msg(true, '', obj)));
    expect(openLog().textContent).toBe('');
  });
});

describe('Client QR dialog', () => {
  const inbound = {
    id: 9,
    tag: 'wg',
    remark: 'WG',
    port: 51820,
    protocol: 'wireguard',
    wgPublicKey: 'server==',
  } as InboundOption;
  const device = (id: string, name: string, enable: boolean) => ({
    id,
    name,
    enable,
    privateKey: `${id}==`,
    publicKey: `${id}-pub==`,
    preSharedKey: '',
    allowedIPs: ['10.0.0.2/32'],
  });

  function renderQr(client: ClientRecord) {
    renderWithProviders(
      <MemoryRouter>
        <ClientQrModal open client={client} inboundsById={{ 9: inbound }} onOpenChange={() => {}} />
      </MemoryRouter>,
    );
  }

  it('says that there is no link only once the links are read', async () => {
    const links = deferred();
    vi.spyOn(HttpUtil, 'get').mockReturnValue(links.promise);
    renderQr(alice);
    const none = 'No shareable links — attach this client to a protocol-capable inbound first.';
    expect(screen.queryByText(none)).toBeNull();
    await act(async () => links.resolve(new Msg(true, '', [])));
    expect(screen.getByText(none)).toBeTruthy();
  });

  it('marks a WireGuard device that is switched off', async () => {
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) =>
      url.startsWith('/panel/api/clients/wireguardDevices')
        ? new Msg(true, '', {
            limit: 5,
            inbounds: [
              {
                inboundId: 9,
                devices: [device('on', 'laptop', true), device('off', 'phone', false)],
              },
            ],
          })
        : new Msg(true, '', []),
    );
    renderQr({ ...alice, privateKey: 'k==', inboundIds: [9] } as ClientRecord);
    await screen.findAllByText(/phone/);
    const header = (name: string) =>
      [...document.querySelectorAll<HTMLElement>('.ant-collapse-header')].find((el) =>
        el.textContent?.includes(name),
      )!;
    expect(within(header('phone')).getByText('Disabled')).toBeTruthy();
    expect(within(header('laptop')).queryByText('Disabled')).toBeNull();
  });
});
