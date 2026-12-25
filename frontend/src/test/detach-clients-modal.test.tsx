import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, screen, waitFor } from '@testing-library/react';

import DetachClientsModal from '@/pages/inbounds/clients/DetachClientsModal';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

function sourceInbound() {
  return new DBInbound({
    id: 7,
    port: 443,
    listen: '',
    protocol: 'vless',
    remark: 'edge',
    enable: true,
    settings: JSON.stringify({
      clients: [
        { id: 'uuid-1', email: 'alice@test' },
        { id: 'uuid-2', email: 'bob@test' },
      ],
      decryption: 'none',
    }),
    streamSettings: JSON.stringify({ network: 'tcp', security: 'none' }),
    sniffing: '',
  });
}

describe('DetachClientsModal', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('sends freeze and detach as JSON bodies through the real HTTP client', async () => {
    vi.mocked(HttpUtil.post).mockRestore();
    const sent: { url: string; type: string | null; body: unknown }[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init: RequestInit) => {
        const reply = (obj: unknown) =>
          new Response(JSON.stringify({ success: true, msg: '', obj }), {
            headers: { 'content-type': 'application/json' },
          });
        if (url.endsWith('/csrf-token')) return reply('token');
        const type = new Headers(init.headers).get('Content-Type');
        let body: unknown = init.body;
        try {
          body = JSON.parse(String(init.body));
        } catch {
          return new Response(
            JSON.stringify({ success: false, msg: 'invalid character', obj: null }),
            { headers: { 'content-type': 'application/json' } },
          );
        }
        sent.push({ url, type, body });
        return reply(
          url.endsWith('/freeze') ? { scopeToken: 'frozen', total: 2 } : { jobId: 'job-1' },
        );
      }),
    );
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url, params) => {
      if (url === '/panel/api/clients/bulkDetach/job-1') {
        return new Msg(true, '', {
          running: false,
          processed: 1,
          total: 1,
          result: { detached: 1, skipped: 0, errors: 0 },
        });
      }
      const scoped = Boolean((params as { scopeToken?: string }).scopeToken);
      return new Msg(true, '', {
        items: [
          { id: 12, email: 'a@test', comment: '', enable: true, inScope: scoped },
          { id: 13, email: 'b@test', comment: '', enable: true, inScope: scoped },
        ],
        total: 2,
        attached: 2,
      });
    });
    const detached = vi.fn();
    renderWithProviders(
      <DetachClientsModal open source={sourceInbound()} onClose={() => {}} onDetached={detached} />,
    );
    await screen.findByText('a@test');
    fireEvent.click(screen.getByRole('button', { name: 'Select all attached clients' }));
    const choice = () => screen.getByRole<HTMLInputElement>('checkbox', { name: 'b@test' });
    await waitFor(() => expect(choice().checked).toBe(true));
    fireEvent.click(choice());
    fireEvent.click(screen.getByRole('button', { name: 'Detach Clients' }));
    await waitFor(() => expect(detached).toHaveBeenCalledTimes(1));

    expect(sent).toEqual([
      {
        url: '/panel/api/clients/detachCandidates/freeze',
        type: 'application/json',
        body: { inboundId: 7 },
      },
      {
        url: '/panel/api/clients/bulkDetach',
        type: 'application/json',
        body: {
          inboundIds: [7],
          selection: { mode: 'allMatching', scopeToken: 'frozen', excludedClientIds: [13] },
          requestId: expect.any(String),
        },
      },
    ]);
  });

  it('uses the bounded server page instead of rendering embedded settings clients', async () => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(
      new Msg(true, '', {
        items: [{ id: 12, email: 'server@test', comment: '', enable: true, inScope: false }],
        total: 50000,
        attached: 50000,
      }),
    );
    renderWithProviders(<DetachClientsModal open source={sourceInbound()} onClose={() => {}} />);

    expect(await screen.findByText('server@test')).toBeTruthy();
    expect(screen.queryByText('alice@test')).toBeNull();
    expect(get).toHaveBeenCalledWith(
      '/panel/api/clients/detachCandidates',
      expect.objectContaining({ inboundId: 7, page: 1 }),
      expect.anything(),
    );
  });

  it('keeps page and frozen selections separate and sends only the scope and exclusions', async () => {
    const status = '/panel/api/clients/bulkDetach/job-1';
    const get = vi.spyOn(HttpUtil, 'get').mockImplementation(async (url, params) => {
      if (url === status) {
        return new Msg(true, '', {
          running: false,
          processed: 49999,
          total: 49999,
          result: { detached: 49998, skipped: 1, errors: 0 },
        });
      }
      const { page, search, scopeToken } = params as {
        page: number;
        search: string;
        scopeToken?: string;
      };
      const id = page === 2 || search ? 101 : 1;
      return new Msg(true, '', {
        items: [
          {
            id,
            email: 'client-' + id + '@test',
            comment: '',
            enable: true,
            inScope: Boolean(scopeToken),
          },
        ],
        total: search ? 1 : 50000,
        attached: 50000,
      });
    });
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockImplementation(
        async (url) =>
          new Msg(
            true,
            '',
            url.endsWith('/freeze') ? { scopeToken: 'frozen', total: 50000 } : { jobId: 'job-1' },
          ),
      );
    const detached = vi.fn();
    const close = vi.fn();
    renderWithProviders(
      <DetachClientsModal open source={sourceInbound()} onClose={close} onDetached={detached} />,
    );
    await screen.findByText('client-1@test');
    fireEvent.click(screen.getByRole('button', { name: 'Select this page' }));
    expect(screen.getByText('1 selected')).toBeTruthy();
    fireEvent.click(screen.getByText('2', { exact: true }));
    await waitFor(() =>
      expect(get).toHaveBeenCalledWith(
        expect.any(String),
        expect.objectContaining({ page: 2 }),
        expect.anything(),
      ),
    );
    await screen.findByText('client-101@test');
    expect(screen.getByText('1 selected')).toBeTruthy();
    expect(
      screen.getByRole<HTMLInputElement>('checkbox', { name: 'client-101@test' }).checked,
    ).toBe(false);
    fireEvent.click(screen.getByRole('button', { name: 'Select all attached clients' }));
    const choice = () =>
      screen.getByRole<HTMLInputElement>('checkbox', { name: 'client-101@test' });
    await waitFor(() => expect(choice().checked).toBe(true));
    fireEvent.click(choice());
    expect(screen.getByText('49999 selected')).toBeTruthy();
    fireEvent.change(screen.getByRole('searchbox', { name: 'Search' }), {
      target: { value: '101' },
    });
    await waitFor(() => expect(choice().checked).toBe(false));
    fireEvent.click(choice());
    expect(screen.getByText('50000 selected')).toBeTruthy();
    fireEvent.click(choice());
    fireEvent.click(screen.getByRole('button', { name: 'Detach Clients' }));
    await waitFor(() => expect(detached).toHaveBeenCalledTimes(1));
    expect(close).toHaveBeenCalledTimes(1);
    expect(post).toHaveBeenCalledWith(
      '/panel/api/clients/bulkDetach',
      {
        requestId: expect.any(String),
        inboundIds: [7],
        selection: { mode: 'allMatching', scopeToken: 'frozen', excludedClientIds: [101] },
      },
      expect.objectContaining({ headers: { 'Content-Type': 'application/json' } }),
    );
  });

  it('ignores an older search response after the server page has changed', async () => {
    let release!: (value: Msg) => void;
    const old = new Promise<Msg>((resolve) => {
      release = resolve;
    });
    const get = vi.spyOn(HttpUtil, 'get').mockImplementation(async (_url, params) => {
      const { search } = params as { search: string };
      if (search === 'old') return old;
      return new Msg(true, '', {
        items: [
          { id: 2, email: search + '-current@test', comment: '', enable: true, inScope: false },
        ],
        total: 1,
        attached: 2,
      });
    });
    renderWithProviders(<DetachClientsModal open source={sourceInbound()} onClose={() => {}} />);
    await screen.findByText('-current@test');
    const search = screen.getByRole('searchbox', { name: 'Search' });
    fireEvent.change(search, { target: { value: 'old' } });
    await waitFor(() =>
      expect(get).toHaveBeenCalledWith(
        expect.any(String),
        expect.objectContaining({ search: 'old' }),
        expect.anything(),
      ),
    );
    fireEvent.change(search, { target: { value: 'new' } });
    await screen.findByText('new-current@test');
    await act(async () =>
      release(
        new Msg(true, '', {
          items: [{ id: 3, email: 'stale@test', comment: '', enable: true }],
          total: 1,
          attached: 2,
        }),
      ),
    );
    expect(screen.queryByText('stale@test')).toBeNull();
    expect(screen.getByText('new-current@test')).toBeTruthy();
  });
});
