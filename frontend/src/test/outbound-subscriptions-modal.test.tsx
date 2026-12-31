import { ConfigProvider } from 'antd';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { XraySettingsValue } from '@/hooks/useXraySetting';
import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';

import { PageMessages, renderWithProviders } from './test-utils';

const SUBS = '/panel/api/xray/outbound-subs';

interface Reply {
  success: boolean;
  msg?: string;
  obj?: unknown;
}
type Row = { id: number; remark: string; url: string } & Record<string, unknown>;

const row = (id: number, remark: string): Row => ({
  id,
  remark,
  url: `https://${remark}.example/sub`,
  enabled: true,
  allowPrivate: false,
  allowInsecure: false,
  userAgent: '',
  tagPrefix: `${remark}-`,
  updateInterval: 600,
  priority: id,
  prepend: false,
  lastUpdated: 0,
  lastError: '',
  outboundCount: 0,
});

let rows: Row[];
let replies: Record<string, Reply | Promise<Reply>>;
let posts: Array<{ path: string; body: URLSearchParams }>;

beforeEach(() => {
  // The shared setup stubs HttpUtil; its own toasts are part of what is checked here.
  vi.restoreAllMocks();
  rows = [row(1, 'alpha'), row(2, 'beta')];
  replies = {};
  posts = [];
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'http://panel').pathname;
    if (path === '/csrf-token') return Response.json({ success: true, obj: 'token' });
    if (!path.startsWith(SUBS)) return Response.json({ success: true, obj: {} });
    const method = init?.method ?? 'GET';
    if (method === 'POST') posts.push({ path, body: new URLSearchParams(String(init?.body)) });
    const fallback: Reply =
      path === SUBS && method === 'GET' ? { success: true, obj: rows } : { success: true, obj: '' };
    const reply = await (replies[`${method} ${path}`] ?? fallback);
    return Response.json({ msg: '', obj: null, ...reply });
  });
});
afterEach(() => {
  vi.unstubAllGlobals();
});

function held() {
  let release: (reply: Reply) => void = () => {};
  const reply = new Promise<Reply>((resolve) => {
    release = resolve;
  });
  return { reply, release: (value: Reply) => act(async () => release(value)) };
}

async function openManager() {
  renderWithProviders(
    <ConfigProvider theme={{ token: { motion: false } }}>
      <PageMessages />
      <OutboundsTab
        templateSettings={{ outbounds: [] } as unknown as XraySettingsValue}
        setTemplateSettings={vi.fn()}
        outboundsTraffic={[]}
        outboundTestStates={{}}
        testingAll={false}
        inboundTags={[]}
        isMobile={false}
        onResetTraffic={vi.fn()}
        onTest={vi.fn()}
        onTestAll={vi.fn()}
        onShowWarp={vi.fn()}
        onShowNord={vi.fn()}
        onShowPia={vi.fn()}
      />
    </ConfigProvider>,
  );
  await reopen();
}

async function reopen() {
  fireEvent.click(screen.getByRole('button', { name: 'Subscriptions' }));
  await screen.findByRole('dialog');
}

const urlInput = () => screen.getByLabelText<HTMLInputElement>('Subscription URL');
const button = (name: string) => within(screen.getByRole('dialog')).getByRole('button', { name });
const inRow = async (remark: string, name: string) =>
  within((await screen.findByRole('cell', { name: new RegExp(remark) })).closest('tr')!).getByRole(
    'button',
    { name },
  );
const toasts = () =>
  Array.from(document.querySelectorAll('.ant-message-notice')).map((el) => el.textContent);

describe('outbound subscriptions dialog', () => {
  it('drops a preview that answers after another subscription was opened', async () => {
    const preview = held();
    replies[`POST ${SUBS}/parse`] = preview.reply;
    await openManager();
    fireEvent.click(await inRow('alpha', 'Edit'));
    fireEvent.click(button('Preview'));
    await waitFor(() => expect(posts.map((p) => p.path)).toEqual([`${SUBS}/parse`]));

    fireEvent.click(await inRow('beta', 'Edit'));
    await preview.release({ success: true, obj: [{ tag: 'alpha-1', protocol: 'vless' }] });

    expect(urlInput().value).toBe('https://beta.example/sub');
    expect(screen.queryByText(/alpha-1/)).toBeNull();
  });

  it('keeps the subscription opened while an earlier save was on its way', async () => {
    const save = held();
    replies[`POST ${SUBS}/1`] = save.reply;
    await openManager();
    fireEvent.click(await inRow('alpha', 'Edit'));
    fireEvent.click(button('Save'));
    await waitFor(() => expect(posts.map((p) => p.path)).toEqual([`${SUBS}/1`]));

    fireEvent.click(await inRow('beta', 'Edit'));
    await save.release({ success: true, obj: '' });
    await screen.findByText('Subscription updated');

    expect(urlInput().value).toBe('https://beta.example/sub');
    expect(button('Save')).toBeTruthy();
  });

  it('names the subscriptions that "Refresh all" could not fetch', async () => {
    replies[`POST ${SUBS}/2/refresh`] = { success: false, msg: 'Refresh failed: HTTP 502' };
    await openManager();
    await inRow('beta', 'Edit');
    fireEvent.click(button('Refresh all'));

    await screen.findByText('Refresh failed: beta');
    expect(toasts()).toEqual(['Refresh failed: beta']);
  });

  it('says that the list could not be loaded instead of showing it empty', async () => {
    replies[`GET ${SUBS}`] = { success: false, msg: 'database is locked' };
    await openManager();

    expect(await screen.findByText('Failed to load subscriptions')).toBeTruthy();
    expect(screen.getByText('database is locked')).toBeTruthy();
    expect(screen.queryByText('No subscriptions yet. Add one above.')).toBeNull();
  });

  it('leaves the edit form when the subscription in it is deleted', async () => {
    await openManager();
    fireEvent.click(await inRow('alpha', 'Edit'));
    fireEvent.click(await inRow('alpha', 'Delete'));
    rows = [row(2, 'beta')];
    const confirm = await screen.findByRole('tooltip');
    fireEvent.click(within(confirm).getByRole('button', { name: 'Delete' }));
    await screen.findByText('Deleted');

    expect(urlInput().value).toBe('');
    expect(button('Add')).toBeTruthy();
  });

  it('starts with an empty form when it is opened again', async () => {
    await openManager();
    fireEvent.click(await inRow('alpha', 'Edit'));
    fireEvent.click(button('Close'));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await reopen();

    expect(urlInput().value).toBe('');
    expect(button('Add')).toBeTruthy();
  });

  it('reports a refused save once and keeps what was typed', async () => {
    replies[`POST ${SUBS}`] = { success: false, msg: 'invalid subscription URL' };
    await openManager();
    fireEvent.change(urlInput(), { target: { value: 'https://gamma.example/sub' } });
    fireEvent.click(button('Add'));
    await waitFor(() => expect(toasts()).not.toEqual([]));

    expect(toasts()).toEqual(['invalid subscription URL']);
    expect(urlInput().value).toBe('https://gamma.example/sub');
  });

  it('adds a subscription with the chosen interval and fetches it', async () => {
    replies[`POST ${SUBS}`] = { success: true, obj: { id: 9 } };
    await openManager();
    fireEvent.change(urlInput(), { target: { value: 'https://gamma.example/sub' } });
    fireEvent.change(screen.getByLabelText('Update interval'), { target: { value: '2' } });
    fireEvent.click(button('Add'));
    await screen.findByText('Refreshed');

    expect(posts.map((p) => p.path)).toEqual([SUBS, `${SUBS}/9/refresh`]);
    expect(Object.fromEntries(posts[0].body)).toEqual({
      remark: '',
      url: 'https://gamma.example/sub',
      tagPrefix: '',
      userAgent: '',
      updateInterval: '7800',
      enabled: 'true',
      allowPrivate: 'false',
      allowInsecure: 'false',
      prepend: 'false',
    });
  });
});
