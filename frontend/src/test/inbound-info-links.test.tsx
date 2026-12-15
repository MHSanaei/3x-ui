import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { DBInbound } from '@/models/dbinbound';
import InboundInfoModal from '@/pages/inbounds/info/InboundInfoModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

import masqueFixture from './golden/fixtures/inbound-full/masque-tls.json';

const IVY_PATH = '/panel/api/clients/links/ivy%40example.test';
const ZOE_PATH = '/panel/api/clients/links/zoe%40example.test';
const IVY_LINK =
  'masque://edge.example.com:443?type=masque&security=tls&sni=edge.example.com#ivy-masque-ivy%40example.test';
const ZOE_LINK =
  'masque://edge.example.com:443?type=masque&security=tls&sni=edge.example.com#zoe-masque-zoe%40example.test';
const OTHER_INBOUND_LINK =
  'masque://other.example.com:443?type=masque&security=tls&sni=other.example.com#ivy-other';
const NO_LINKS = 'This client has no share links on this inbound.';

function masqueInbound(id = masqueFixture.id) {
  const zoe = { ...masqueFixture.settings.clients[0], email: 'zoe@example.test', subId: 'z' };
  return new DBInbound({
    ...masqueFixture,
    id,
    settings: JSON.stringify({
      ...masqueFixture.settings,
      clients: [...masqueFixture.settings.clients, zoe],
    }),
    streamSettings: JSON.stringify(masqueFixture.streamSettings),
    sniffing: JSON.stringify(masqueFixture.sniffing),
    clientStats: [],
  });
}

// Queues each links request by path and inbound id, so a test decides when and
// with what each one settles.
function stubLinkRequests() {
  const pending = new Map<string, Array<(msg: Msg) => void>>();
  vi.spyOn(HttpUtil, 'get').mockImplementation(
    (url: string, params?: unknown) =>
      new Promise((resolve) => {
        const key = `${url}#${(params as { inboundId?: number })?.inboundId}`;
        pending.set(key, [...(pending.get(key) ?? []), resolve as (msg: Msg) => void]);
      }),
  );
  return async (url: string, inboundId: number, msg: Msg) => {
    const queue = () => pending.get(`${url}#${inboundId}`) ?? [];
    await waitFor(() => expect(queue().length).toBeGreaterThan(0));
    queue().shift()!(msg);
  };
}

const shownLinks = () =>
  [...document.querySelectorAll('.link-panel-text')].map((el) => el.textContent);

afterEach(() => {
  vi.restoreAllMocks();
});

describe('inbound info modal share links', () => {
  it('shows the links the subscription renders for the client on this inbound', async () => {
    const settle = stubLinkRequests();
    renderWithProviders(<InboundInfoModal open onClose={() => {}} dbInbound={masqueInbound()} />);

    await settle(IVY_PATH, masqueFixture.id, new Msg(true, '', [IVY_LINK]));
    await waitFor(() => expect(shownLinks()).toEqual([IVY_LINK]));
    expect(screen.getByText('ivy-masque-ivy@example.test')).toBeTruthy();
  });

  it('shows a spinner, not an empty section, while the links load', async () => {
    stubLinkRequests();
    renderWithProviders(<InboundInfoModal open onClose={() => {}} dbInbound={masqueInbound()} />);

    expect(await screen.findByLabelText('Loading...')).toBeTruthy();
    expect(shownLinks()).toEqual([]);
    expect(screen.queryByText(NO_LINKS)).toBeNull();
  });

  it('says so when the backend renders no link for the client', async () => {
    const settle = stubLinkRequests();
    renderWithProviders(<InboundInfoModal open onClose={() => {}} dbInbound={masqueInbound()} />);

    await settle(IVY_PATH, masqueFixture.id, new Msg(true, '', null));
    expect(await screen.findByText(NO_LINKS)).toBeTruthy();
    expect(shownLinks()).toEqual([]);
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('reports a failed request in place and loads the links on refresh', async () => {
    const settle = stubLinkRequests();
    renderWithProviders(<InboundInfoModal open onClose={() => {}} dbInbound={masqueInbound()} />);

    await settle(IVY_PATH, masqueFixture.id, new Msg(false, 'Failed to obtain (boom)'));
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Failed to obtain (boom)');
    expect(screen.queryByText(NO_LINKS)).toBeNull();

    await userEvent.click(within(alert).getByRole('button', { name: 'Refresh' }));
    await settle(IVY_PATH, masqueFixture.id, new Msg(true, '', [IVY_LINK]));
    await waitFor(() => expect(shownLinks()).toEqual([IVY_LINK]));
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('reports a response it cannot read as a failure, not as no links', async () => {
    const settle = stubLinkRequests();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    renderWithProviders(<InboundInfoModal open onClose={() => {}} dbInbound={masqueInbound()} />);

    await settle(IVY_PATH, masqueFixture.id, new Msg(true, '', { links: [IVY_LINK] }));
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Something went wrong');
    expect(alert.textContent).not.toContain('/panel/api');
    expect(screen.queryByText(NO_LINKS)).toBeNull();
  });

  it("never shows the previous client's links after switching client", async () => {
    const settle = stubLinkRequests();
    const inbound = masqueInbound();
    const view = renderWithProviders(
      <InboundInfoModal open onClose={() => {}} dbInbound={inbound} clientIndex={0} />,
    );
    await settle(IVY_PATH, masqueFixture.id, new Msg(true, '', [IVY_LINK]));
    await waitFor(() => expect(shownLinks()).toEqual([IVY_LINK]));

    view.rerender(<InboundInfoModal open onClose={() => {}} dbInbound={inbound} clientIndex={1} />);
    expect(shownLinks()).toEqual([]);
    expect(await screen.findByLabelText('Loading...')).toBeTruthy();

    await settle(ZOE_PATH, masqueFixture.id, new Msg(true, '', [ZOE_LINK]));
    await waitFor(() => expect(shownLinks()).toEqual([ZOE_LINK]));
  });

  it("never shows the previous inbound's links after switching inbound", async () => {
    const settle = stubLinkRequests();
    const view = renderWithProviders(
      <InboundInfoModal open onClose={() => {}} dbInbound={masqueInbound()} />,
    );
    await settle(IVY_PATH, masqueFixture.id, new Msg(true, '', [IVY_LINK]));
    await waitFor(() => expect(shownLinks()).toEqual([IVY_LINK]));

    const otherId = masqueFixture.id + 1;
    view.rerender(<InboundInfoModal open onClose={() => {}} dbInbound={masqueInbound(otherId)} />);
    expect(shownLinks()).toEqual([]);
    expect(await screen.findByLabelText('Loading...')).toBeTruthy();

    await settle(IVY_PATH, otherId, new Msg(true, '', [OTHER_INBOUND_LINK]));
    await waitFor(() => expect(shownLinks()).toEqual([OTHER_INBOUND_LINK]));
  });
});
