import '@testing-library/jest-dom/vitest';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, focusManager } from '@tanstack/react-query';
import { useState } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { invalidateInboundQueries } from '@/api/inboundInvalidation';
import type { MixedProxyLink, MixedProxyLinks } from '@/generated/zod';
import MixedProxyLinksView from '@/pages/inbounds/info/MixedProxyLinks';
import { ClipboardManager, HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

afterEach(() => {
  vi.restoreAllMocks();
});

function links(account: number, credentials: string, address: string, plain = ''): MixedProxyLink {
  const authority = (credentials ? credentials + '@' : '') + address;
  return {
    account,
    socks5: 'socks5://' + authority,
    socks5h: 'socks5h://' + authority,
    http: 'http://' + authority,
    telegram: 'tg:' + authority,
    plain,
  };
}

function serve(data: MixedProxyLinks) {
  return vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', data));
}

function linksView(revision = 'r1') {
  return (
    <dl>
      <MixedProxyLinksView inboundId={7} revision={revision} />
    </dl>
  );
}

function renderLinks(queryClient?: QueryClient) {
  return renderWithProviders(linksView(), { queryClient });
}

const alice = { number: 1, user: 'alice', pass: 'example@pass' };

describe('Mixed proxy copy actions', () => {
  it('copies the selected endpoint served by the panel without revealing credentials', async () => {
    const get = serve({
      accounts: [alice],
      endpoints: [
        { address: 'one.test:1080', links: [links(1, 'alice:example%40pass', 'one.test:1080')] },
        {
          address: 'two.test:8080',
          links: [
            links(1, 'alice:example%40pass', 'two.test:8080', 'two.test:8080:alice:example@pass'),
          ],
        },
      ],
    });
    const copy = vi.spyOn(ClipboardManager, 'copyText').mockResolvedValue(false);
    renderLinks();
    fireEvent.change(await screen.findByRole('combobox'), { target: { value: '1' } });
    expect(get).toHaveBeenCalledWith('/panel/api/inbounds/7/mixedLinks');
    for (const [label, expected] of [
      ['SOCKS5', 'socks5://alice:example%40pass@two.test:8080'],
      ['HTTP', 'http://alice:example%40pass@two.test:8080'],
      ['Telegram', 'tg:alice:example%40pass@two.test:8080'],
      ['Copy', 'alice:example@pass'],
    ]) {
      fireEvent.click(screen.getByRole('button', { name: label }));
      expect(copy).toHaveBeenLastCalledWith(expected);
    }
    fireEvent.click(screen.getByRole('button', { name: 'more' }));
    fireEvent.click(await screen.findByText('host:port:username:password'));
    expect(copy).toHaveBeenLastCalledWith('two.test:8080:alice:example@pass');
    expect(document.body.innerHTML).not.toMatch(/alice|example(@|%40)pass/);
  });

  it('keeps the served account numbers and reveals credentials on request', async () => {
    const accounts = [
      { number: 1, user: '', pass: 'p@ss' },
      { number: 2, user: 'bob', pass: '' },
      { ...alice, number: 4 },
    ];
    serve({
      accounts,
      endpoints: [
        {
          address: 'proxy.test:1080',
          links: [
            links(1, ':p%40ss', 'proxy.test:1080'),
            links(2, 'bob:', 'proxy.test:1080'),
            links(4, 'alice:example%40pass', 'proxy.test:1080'),
          ],
        },
      ],
    });
    const copy = vi.spyOn(ClipboardManager, 'copyText').mockResolvedValue(false);
    renderLinks();
    await screen.findByText('Username #4');
    expect(screen.queryByText('Username #3')).toBeNull();
    for (const [number, credentials] of [
      [1, ':p%40ss'],
      [2, 'bob:'],
      [4, 'alice:example%40pass'],
    ]) {
      const row = within(screen.getByText(`Username #${number}`).parentElement!);
      fireEvent.click(row.getByRole('button', { name: 'SOCKS5' }));
      expect(copy).toHaveBeenLastCalledWith(`socks5://${credentials}@proxy.test:1080`);
    }
    expect(document.body.innerHTML).not.toMatch(/p@ss|bob|alice/);
    fireEvent.click(screen.getAllByRole('button', { name: 'Show credentials' })[0]);
    expect(screen.getByText(':p@ss')).toBeVisible();
  });

  it('offers anonymous links without a credentials row', async () => {
    serve({
      accounts: [],
      endpoints: [{ address: 'proxy.test:1080', links: [links(0, '', 'proxy.test:1080')] }],
    });
    const copy = vi.spyOn(ClipboardManager, 'copyText').mockResolvedValue(false);
    renderLinks();
    fireEvent.click(await screen.findByText('SOCKS5'));
    expect(copy).toHaveBeenCalledWith('socks5://proxy.test:1080');
    expect(screen.queryByText('••••:••••')).toBeNull();
  });

  it('offers only the HTTPS link of an inbound behind TLS', async () => {
    const link = { account: 1, socks5: '', socks5h: '', telegram: '', plain: '' };
    serve({
      accounts: [alice],
      endpoints: [
        { address: 'tls.test:443', links: [{ ...link, http: 'https://alice:p@tls.test:443' }] },
      ],
    });
    const copy = vi.spyOn(ClipboardManager, 'copyText').mockResolvedValue(false);
    renderLinks();
    fireEvent.click(await screen.findByRole('button', { name: 'HTTPS' }));
    expect(copy).toHaveBeenCalledWith('https://alice:p@tls.test:443');
    for (const label of ['SOCKS5', 'HTTP', 'Telegram', 'more', 'SOCKS5H'])
      expect(screen.queryByText(label)).toBeNull();
  });

  it('lists the accounts but nothing to copy when Hosts close raw sharing', async () => {
    serve({ accounts: [alice], endpoints: [] });
    renderLinks();
    expect(await screen.findByText('Username #1')).toBeInTheDocument();
    expect(screen.queryByText('SOCKS5')).toBeNull();
    expect(screen.queryByText('HTTP')).toBeNull();
    expect(screen.queryByText('Telegram')).toBeNull();
    expect(screen.queryByText('SOCKS5H')).toBeNull();
  });

  it('asks on every open but keeps the shown addresses when the tab regains focus', async () => {
    const get = serve({
      accounts: [],
      endpoints: [{ address: 'proxy.test:1080', links: [links(0, '', 'proxy.test:1080')] }],
    });
    // The panel's defaults: queries stay fresh for 30 s and refetch on window focus.
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: 30_000, refetchOnWindowFocus: true } },
    });
    const first = renderLinks(queryClient);
    await screen.findByText('SOCKS5');
    try {
      await act(async () => {
        focusManager.setFocused(false);
        focusManager.setFocused(true);
      });
    } finally {
      focusManager.setFocused(undefined);
    }
    expect(get).toHaveBeenCalledTimes(1);
    first.unmount();
    renderLinks(queryClient);
    await waitFor(() => expect(get).toHaveBeenCalledTimes(2));
  });

  // The panel invalidates every inbound query when another admin edits one or traffic runs out.
  it('keeps the shown addresses when the inbounds are invalidated', async () => {
    const get = serve({
      accounts: [],
      endpoints: [{ address: 'proxy.test:1080', links: [links(0, '', 'proxy.test:1080')] }],
    });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    renderLinks(queryClient);
    await screen.findByText('SOCKS5');

    await act(() => invalidateInboundQueries(queryClient));

    expect(get).toHaveBeenCalledTimes(1);
  });

  it('asks again when the open inbound itself is edited', async () => {
    const endpoint = (address: string) => ({ address, links: [links(0, '', address)] });
    const get = vi
      .spyOn(HttpUtil, 'get')
      .mockResolvedValueOnce(
        new Msg(true, '', { accounts: [], endpoints: [endpoint('proxy.test:1080')] }),
      )
      .mockResolvedValueOnce(
        new Msg(true, '', { accounts: [], endpoints: [endpoint('proxy.test:2080')] }),
      );
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    function EditedInbound() {
      const [revision, setRevision] = useState('r1');
      return (
        <>
          <button onClick={() => setRevision('r2')}>edit</button>
          {linksView(revision)}
        </>
      );
    }
    renderWithProviders(<EditedInbound />, { queryClient });
    await screen.findByText('proxy.test:1080');

    fireEvent.click(screen.getByText('edit'));

    await screen.findByText('proxy.test:2080');
    expect(get).toHaveBeenCalledTimes(2);
  });

  it('drops the passwords from the cache once the window closes', async () => {
    serve({ accounts: [alice], endpoints: [] });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const view = renderLinks(queryClient);
    await screen.findByText('Username #1');

    view.unmount();

    await waitFor(() => expect(queryClient.getQueryCache().getAll()).toEqual([]));
  });
});
