import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, screen, waitFor } from '@testing-library/react';

import { setupHttp } from '@/api/http-init';
import DetachClientsModal from '@/pages/inbounds/clients/DetachClientsModal';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, Msg } from '@/utils';

import { CSRF_TOKEN } from './msw/handlers';
import { PageMessages, renderWithProviders } from './test-utils';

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
    const jsonOptions = expect.objectContaining({
      headers: { 'Content-Type': 'application/json' },
    });
    expect(post).toHaveBeenCalledWith(
      '/panel/api/clients/detachCandidates/freeze',
      { inboundId: 7 },
      jsonOptions,
    );
    expect(post).toHaveBeenCalledWith(
      '/panel/api/clients/bulkDetach',
      {
        requestId: expect.any(String),
        inboundIds: [7],
        selection: { mode: 'allMatching', scopeToken: 'frozen', excludedClientIds: [101] },
      },
      jsonOptions,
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

describe('DetachClientsModal HTTP requests', () => {
  const candidates = '/panel/api/clients/detachCandidates';
  const detach = '/panel/api/clients/bulkDetach';
  const rows = [
    { id: 12, email: 'first@test', comment: '', enable: true },
    { id: 101, email: 'second@test', comment: '', enable: true },
  ];
  const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;

  beforeAll(() => {
    vi.mocked(HttpUtil.get).mockRestore();
    vi.mocked(HttpUtil.post).mockRestore();
  });

  beforeEach(() => {
    window.X_UI_BASE_PATH = 'http://localhost';
    setupHttp();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    delete window.X_UI_BASE_PATH;
    setupHttp();
  });

  function mockNetwork({ total = 1, rejectFirst = false, holdDetach = false } = {}) {
    const posts: { path: string; init: RequestInit }[] = [];
    const status = vi.fn(() =>
      Response.json({
        success: true,
        obj: {
          running: false,
          processed: total,
          total,
          result: { detached: total, skipped: 0, errors: 0 },
        },
      }),
    );
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: string, init: RequestInit) => {
        const url = new URL(input);
        const path = url.pathname;
        if (path === '/csrf-token') return Response.json({ success: true, obj: CSRF_TOKEN });
        if (path === candidates && init.method === 'GET') {
          const inScope = url.searchParams.get('scopeToken') === 'frozen';
          return Response.json({
            success: true,
            obj: { items: rows.map((row) => ({ ...row, inScope })), total: 50000, attached: 50000 },
          });
        }
        if (path === detach + '/job-1' && init.method === 'GET') return status();
        if (path === candidates + '/freeze' || path === detach) {
          posts.push({ path, init });
          if (new Headers(init.headers).get('Content-Type') !== 'application/json') {
            return Response.json({ success: false, msg: 'Expected a JSON request' });
          }
          if (path.endsWith('/freeze')) {
            return Response.json({ success: true, obj: { scopeToken: 'frozen', total: 50000 } });
          }
          if (holdDetach) {
            return new Promise<Response>((_resolve, reject) => {
              const signal = init.signal!;
              signal.addEventListener('abort', () => reject(signal.reason), { once: true });
            });
          }
          if (rejectFirst && posts.length === 1) {
            return Response.json({ success: false, msg: 'Job was not accepted' });
          }
          return Response.json({ success: true, obj: { jobId: 'job-1' } });
        }
        return new Response(null, { status: 404 });
      }),
    );
    return { posts, status };
  }

  function expectJSONPost(post: { path: string; init: RequestInit }, path: string, body: unknown) {
    expect(post.path).toBe(path);
    expect(post.init.method).toBe('POST');
    const headers = new Headers(post.init.headers);
    expect(headers.get('Content-Type')).toBe('application/json');
    expect(headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);
    expect(JSON.parse(String(post.init.body))).toEqual(body);
  }

  async function openModal() {
    const detached = vi.fn();
    const close = vi.fn();
    const modal = renderWithProviders(
      <>
        <PageMessages />
        <DetachClientsModal open source={sourceInbound()} onClose={close} onDetached={detached} />
      </>,
    );
    await screen.findByText('first@test');
    return { detached, close, unmount: modal.unmount };
  }

  async function submit() {
    await waitFor(() => {
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Cancel' }).disabled).toBe(
        false,
      );
    });
    fireEvent.click(screen.getByRole('button', { name: /Detach Clients$/ }));
  }

  it.each([
    { name: 'one client', clientIds: [12] },
    { name: 'the whole visible page', clientIds: [12, 101] },
  ])('posts explicit selection as JSON for $name', async ({ clientIds }) => {
    const { posts, status } = mockNetwork({ total: clientIds.length });
    const { detached, close } = await openModal();
    if (clientIds.length === 1) {
      fireEvent.click(screen.getByRole('checkbox', { name: 'first@test' }));
    } else {
      fireEvent.click(screen.getByRole('button', { name: 'Select this page' }));
    }
    await submit();

    await waitFor(() => expect(posts).toHaveLength(1));
    expectJSONPost(posts[0], detach, {
      inboundIds: [7],
      selection: { mode: 'explicit', clientIds },
      requestId: expect.stringMatching(uuid),
    });
    await waitFor(() => expect(detached).toHaveBeenCalledTimes(1));
    expect(close).toHaveBeenCalledTimes(1);
    expect(status).toHaveBeenCalledTimes(1);
  });

  it('freezes all attached clients as JSON and submits only the scope and exclusions', async () => {
    const { posts, status } = mockNetwork({ total: 49999 });
    const { detached, close } = await openModal();
    fireEvent.click(screen.getByRole('button', { name: 'Select all attached clients' }));

    await waitFor(() => expect(posts).toHaveLength(1));
    expectJSONPost(posts[0], candidates + '/freeze', { inboundId: 7 });
    await screen.findByText('50000 selected');
    const choice = await screen.findByRole<HTMLInputElement>('checkbox', { name: 'second@test' });
    expect(choice.checked).toBe(true);
    fireEvent.click(choice);
    expect(screen.getByText('49999 selected')).toBeTruthy();
    await submit();

    await waitFor(() => expect(posts).toHaveLength(2));
    expectJSONPost(posts[1], detach, {
      inboundIds: [7],
      selection: { mode: 'allMatching', scopeToken: 'frozen', excludedClientIds: [101] },
      requestId: expect.stringMatching(uuid),
    });
    await waitFor(() => expect(detached).toHaveBeenCalledTimes(1));
    expect(close).toHaveBeenCalledTimes(1);
    expect(status).toHaveBeenCalledTimes(1);
  });

  it('keeps selection and request ID when job creation fails and the user retries', async () => {
    const { posts, status } = mockNetwork({ rejectFirst: true });
    const { detached, close } = await openModal();
    fireEvent.click(screen.getByRole('checkbox', { name: 'first@test' }));
    await submit();

    await screen.findByText('Job was not accepted');
    expect(posts).toHaveLength(1);
    expect(screen.getByText('1 selected')).toBeTruthy();
    expect(status).not.toHaveBeenCalled();
    expect(detached).not.toHaveBeenCalled();
    expect(close).not.toHaveBeenCalled();

    await submit();
    await waitFor(() => expect(detached).toHaveBeenCalledTimes(1));
    expect(posts).toHaveLength(2);
    expect(posts[1].init.body).toBe(posts[0].init.body);
    expect(status).toHaveBeenCalledTimes(1);
    expect(close).toHaveBeenCalledTimes(1);
  });

  it('aborts job creation on unmount', async () => {
    const { posts, status } = mockNetwork({ holdDetach: true });
    const { detached, close, unmount } = await openModal();
    fireEvent.click(screen.getByRole('checkbox', { name: 'first@test' }));
    await submit();

    await waitFor(() => expect(posts).toHaveLength(1));
    const signal = posts[0].init.signal;
    expect(signal?.aborted).toBe(false);
    await act(async () => unmount());
    expect(signal?.aborted).toBe(true);
    expect(status).not.toHaveBeenCalled();
    expect(detached).not.toHaveBeenCalled();
    expect(close).not.toHaveBeenCalled();
  });
});
