import '@testing-library/jest-dom/vitest';
import { ConfigProvider } from 'antd';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import i18n from 'i18next';
import faIR from '../../../internal/web/translation/fa-IR.json';
import NodeList from '@/pages/nodes/NodeList';
import NodePendingDeletesModal from '@/pages/nodes/NodePendingDeletesModal';
import type { NodeRecord } from '@/schemas/node';
import { HttpUtil, Msg } from '@/utils';
import * as messageBus from '@/utils/messageBus';
import { renderWithProviders } from './test-utils';

const noop = () => {};

function samplePage(
  nodeId: number,
  overrides: Partial<{
    items: Array<{
      email: string;
      reason: string;
      bindingStage: string;
      queuedAt: number | null;
      lastAttemptAt: number | null;
      nextRetryAfterAt: number | null;
    }>;
    nextCursor: string;
    hasMore: boolean;
    summary: {
      totalPending: number;
      quarantined: number;
      countsByReason: {
        ordinary: number;
        originalIdentityUnavailable: number;
        receiverIdentityMismatch: number;
        boundPeerRequired: number;
        other: number;
      };
      oldestQueuedAt: number | null;
      nextRetryAfterAt: number | null;
    } | null;
  }> = {},
) {
  return {
    nodeId,
    items: overrides.items ?? [
      {
        email: '<script>alert(1)</script>@example.test',
        reason: 'receiver_identity_mismatch',
        bindingStage: 'unbound',
        queuedAt: 1_700_000_000_000,
        lastAttemptAt: 1_700_000_060_000,
        nextRetryAfterAt: Date.now() + 120_000,
      },
    ],
    nextCursor: overrides.nextCursor ?? '<script>alert(1)</script>@example.test',
    hasMore: overrides.hasMore ?? false,
    ...(overrides.summary === undefined
      ? {
          summary: {
            totalPending: 1,
            quarantined: 1,
            countsByReason: {
              ordinary: 0,
              originalIdentityUnavailable: 0,
              receiverIdentityMismatch: 1,
              boundPeerRequired: 0,
              other: 0,
            },
            oldestQueuedAt: 1_700_000_000_000,
            nextRetryAfterAt: Date.now() + 120_000,
          },
        }
      : overrides.summary !== null
        ? { summary: overrides.summary }
        : {}),
  };
}

describe('NodePendingDeletesModal', () => {
  afterEach(async () => {
    vi.restoreAllMocks();
    await act(async () => {
      await i18n.changeLanguage('en-US');
    });
  });

  it('fetches only on explicit open from NodeList (even for offline/disabled/clean nodes) and never for transitive nodes', async () => {
    const getSpy = vi.spyOn(HttpUtil, 'get');
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', samplePage(7)));

    const nodes: NodeRecord[] = [
      {
        id: 7,
        name: 'edge-offline',
        guid: 'g-7',
        key: 'g-7',
        enable: false,
        status: 'offline',
        configDirty: false,
      },
      {
        id: 0,
        name: 'sub-node',
        guid: 'g-sub',
        key: 'g-sub',
        parentKey: 'g-7',
        transitive: true,
        enable: true,
        status: 'online',
      },
    ];

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <NodeList
          nodes={nodes}
          selectedIds={[]}
          onSelectionChange={noop}
          onAdd={noop}
          onMtls={noop}
          onEdit={noop}
          onDelete={noop}
          onProbe={noop}
          onToggleEnable={noop}
          onUpdateNode={noop}
          onUpdateSelected={noop}
          onRestart={noop}
        />
      </ConfigProvider>,
    );

    expect(post).not.toHaveBeenCalled();
    expect(getSpy).not.toHaveBeenCalled();

    // Only one More button (directly enrolled node, never transitive child).
    const moreButtons = screen.getAllByRole('button', { name: /^more$/i });
    expect(moreButtons).toHaveLength(1);
    fireEvent.click(moreButtons[0]);

    const item = await screen.findByRole('menuitem', { name: 'Pending Deletes' });
    expect(item.getAttribute('aria-disabled')).not.toBe('true');
    fireEvent.click(item);

    const dialog = await screen.findByRole('dialog');
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith(
        '/panel/api/nodes/pendingDeletes/7',
        { limit: 50, includeSummary: true },
        expect.objectContaining({
          headers: { 'Content-Type': 'application/json' },
          silent: true,
        }),
      ),
    );
    expect(getSpy).not.toHaveBeenCalled();
    expect(dialog).toHaveTextContent('edge-offline');
    // Literal text rendering (no HTML interpretation) and no destructive action buttons.
    expect(dialog).toHaveTextContent('<script>alert(1)</script>@example.test');
    expect(dialog.querySelector('script')).toBeNull();
    expect(within(dialog).queryByRole('button', { name: /delete|clear|force|drop/i })).toBeNull();
  });

  it('paginates with exact cursor, copies literal email, and ignores stale responses after node switch', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    const origSecure = Object.getOwnPropertyDescriptor(window, 'isSecureContext');
    const origClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
    Object.defineProperty(window, 'isSecureContext', { value: true, configurable: true });
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });
    const successToast = vi.fn();
    vi.spyOn(messageBus, 'getMessage').mockReturnValue({
      success: successToast,
      warning: vi.fn(),
    } as unknown as ReturnType<typeof messageBus.getMessage>);

    try {
      let resolveNodeA!: (msg: Msg<unknown>) => void;
      const post = vi.spyOn(HttpUtil, 'post').mockImplementation((url, body) => {
        if (url === '/panel/api/nodes/pendingDeletes/1') {
          return new Promise((resolve) => {
            resolveNodeA = resolve;
          });
        }
        const p = body as { afterEmail?: string };
        if (p?.afterEmail === 'first@example.test') {
          return Promise.resolve(
            new Msg(
              true,
              '',
              samplePage(2, {
                items: [
                  {
                    email: 'second@example.test',
                    reason: 'bound_peer_required',
                    bindingStage: 'verification_only',
                    queuedAt: null,
                    lastAttemptAt: null,
                    nextRetryAfterAt: null,
                  },
                ],
                nextCursor: 'second@example.test',
                hasMore: false,
                summary: null,
              }),
            ),
          );
        }
        return Promise.resolve(
          new Msg(
            true,
            '',
            samplePage(2, {
              items: [
                {
                  email: 'first@example.test',
                  reason: 'receiver_identity_mismatch',
                  bindingStage: 'unbound',
                  queuedAt: 1_700_000_000_000,
                  lastAttemptAt: null,
                  nextRetryAfterAt: null,
                },
              ],
              nextCursor: 'first@example.test',
              hasMore: true,
            }),
          ),
        );
      });

      const { rerender } = renderWithProviders(
        <ConfigProvider theme={{ token: { motion: false } }}>
          <NodePendingDeletesModal node={{ id: 1, name: 'node-a' }} onClose={noop} />
        </ConfigProvider>,
      );
      await waitFor(() =>
        expect(post).toHaveBeenCalledWith(
          '/panel/api/nodes/pendingDeletes/1',
          { limit: 50, includeSummary: true },
          expect.objectContaining({
            headers: { 'Content-Type': 'application/json' },
            silent: true,
          }),
        ),
      );

      // Switch to node 2 before node 1 resolves; node 1's late response must be ignored.
      rerender(
        <ConfigProvider theme={{ token: { motion: false } }}>
          <NodePendingDeletesModal node={{ id: 2, name: 'node-b' }} onClose={noop} />
        </ConfigProvider>,
      );
      const dialog = await screen.findByRole('dialog');
      await waitFor(() => expect(dialog).toHaveTextContent('first@example.test'));

      resolveNodeA(
        new Msg(
          true,
          '',
          samplePage(1, {
            items: [
              {
                email: 'stale-node-a@example.test',
                reason: 'ordinary',
                bindingStage: 'bound',
                queuedAt: 1_700_000_000_000,
                lastAttemptAt: 1_700_000_010_000,
                nextRetryAfterAt: 1_700_000_040_000,
              },
            ],
          }),
        ),
      );
      await waitFor(() => expect(dialog).toHaveTextContent('first@example.test'));
      expect(dialog).not.toHaveTextContent('stale-node-a@example.test');

      // Copy literal email.
      fireEvent.click(
        within(dialog).getByRole('button', { name: /copy email: first@example\.test/i }),
      );
      await waitFor(() => expect(writeText).toHaveBeenCalledWith('first@example.test'));
      expect(successToast).toHaveBeenCalledWith('Client email copied');

      // Next page passes exact afterEmail cursor in JSON body with includeSummary=false.
      fireEvent.click(within(dialog).getByRole('button', { name: /next/i }));
      await waitFor(() =>
        expect(post).toHaveBeenCalledWith(
          '/panel/api/nodes/pendingDeletes/2',
          { limit: 50, includeSummary: false, afterEmail: 'first@example.test' },
          expect.objectContaining({
            headers: { 'Content-Type': 'application/json' },
            silent: true,
          }),
        ),
      );
      await waitFor(() => expect(dialog).toHaveTextContent('second@example.test'));

      // Previous returns to page 1.
      fireEvent.click(within(dialog).getByRole('button', { name: /previous/i }));
      await waitFor(() => expect(dialog).toHaveTextContent('first@example.test'));
    } finally {
      if (origSecure) Object.defineProperty(window, 'isSecureContext', origSecure);
      if (origClipboard) Object.defineProperty(navigator, 'clipboard', origClipboard);
    }
  });

  it('copies literal email over plain HTTP via legacy clipboard fallback', async () => {
    const origSecure = Object.getOwnPropertyDescriptor(window, 'isSecureContext');
    const origClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
    const origExec = Object.getOwnPropertyDescriptor(document, 'execCommand');
    Object.defineProperty(window, 'isSecureContext', { value: false, configurable: true });
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });

    let copiedSelection = '';
    const execCommand = vi.fn((cmd: string) => {
      if (cmd === 'copy') {
        copiedSelection = window.getSelection()?.toString() ?? '';
        return true;
      }
      return false;
    });
    Object.defineProperty(document, 'execCommand', { value: execCommand, configurable: true });

    const successToast = vi.fn();
    const warningToast = vi.fn();
    vi.spyOn(messageBus, 'getMessage').mockReturnValue({
      success: successToast,
      warning: warningToast,
    } as unknown as ReturnType<typeof messageBus.getMessage>);
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', samplePage(11)));

    try {
      renderWithProviders(
        <ConfigProvider theme={{ token: { motion: false } }}>
          <NodePendingDeletesModal node={{ id: 11, name: 'plain-http-node' }} onClose={noop} />
        </ConfigProvider>,
      );
      const dialog = await screen.findByRole('dialog');
      await waitFor(() =>
        expect(dialog).toHaveTextContent('<script>alert(1)</script>@example.test'),
      );

      fireEvent.click(
        within(dialog).getByRole('button', {
          name: /copy email: <script>alert\(1\)<\/script>@example\.test/i,
        }),
      );
      await waitFor(() => expect(execCommand).toHaveBeenCalledWith('copy'));
      expect(copiedSelection).toBe('<script>alert(1)</script>@example.test');
      expect(successToast).toHaveBeenCalledWith('Client email copied');
      expect(warningToast).not.toHaveBeenCalled();
    } finally {
      if (origSecure) Object.defineProperty(window, 'isSecureContext', origSecure);
      if (origClipboard) Object.defineProperty(navigator, 'clipboard', origClipboard);
      if (origExec) {
        Object.defineProperty(document, 'execCommand', origExec);
      } else {
        delete (document as unknown as Record<string, unknown>)['execCommand'];
      }
    }
  });

  it('preserves page number and cursor history when Next or Previous fails', async () => {
    const mkPage = (email: string, hasMore: boolean) =>
      new Msg(
        true,
        '',
        samplePage(5, {
          items: [
            {
              email,
              reason: 'receiver_identity_mismatch',
              bindingStage: 'unbound',
              queuedAt: 1_700_000_000_000,
              lastAttemptAt: null,
              nextRetryAfterAt: null,
            },
          ],
          nextCursor: hasMore ? email : '',
          hasMore,
          summary: email === 'p1@example.test' ? undefined : null,
        }),
      );

    let failNextOnce = true;
    let failPrevOnce = true;
    const post = vi.spyOn(HttpUtil, 'post').mockImplementation((_url, body) => {
      const after = (body as { afterEmail?: string })?.afterEmail ?? '';
      if (after === '') return Promise.resolve(mkPage('p1@example.test', true));
      if (after === 'p1@example.test') {
        if (failNextOnce) {
          failNextOnce = false;
          return Promise.resolve(new Msg(false, 'temporary error', null));
        }
        if (failPrevOnce && post.mock.calls.length > 4) {
          failPrevOnce = false;
          return Promise.resolve(new Msg(false, 'prev failed', null));
        }
        return Promise.resolve(mkPage('p2@example.test', true));
      }
      if (after === 'p2@example.test') return Promise.resolve(mkPage('p3@example.test', true));
      if (after === 'p3@example.test') return Promise.resolve(mkPage('p4@example.test', false));
      return Promise.resolve(new Msg(false, 'unexpected cursor', null));
    });

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <NodePendingDeletesModal node={{ id: 5, name: 'paged-node' }} onClose={noop} />
      </ConfigProvider>,
    );
    const dialog = await screen.findByRole('dialog');
    await waitFor(() => expect(dialog).toHaveTextContent('p1@example.test'));
    expect(dialog).toHaveTextContent('Page 1');

    // Failing Next on page 1 must keep page 1 rows and label "Page 1".
    fireEvent.click(within(dialog).getByRole('button', { name: /next/i }));
    await waitFor(() => expect(dialog).toHaveTextContent('temporary error'));
    expect(dialog).toHaveTextContent('p1@example.test');
    expect(dialog).toHaveTextContent('Page 1');

    // Retrying Next succeeds and lands on "Page 2" (never duplicating cursor into "Page 3").
    fireEvent.click(within(dialog).getByRole('button', { name: /next/i }));
    await waitFor(() => expect(dialog).toHaveTextContent('p2@example.test'));
    expect(dialog).toHaveTextContent('Page 2');

    // Advance to Page 3.
    fireEvent.click(within(dialog).getByRole('button', { name: /next/i }));
    await waitFor(() => expect(dialog).toHaveTextContent('p3@example.test'));
    expect(dialog).toHaveTextContent('Page 3');

    // Failing Previous on page 3 must keep "Page 3" and page 3 rows.
    fireEvent.click(within(dialog).getByRole('button', { name: /previous/i }));
    await waitFor(() => expect(dialog).toHaveTextContent('prev failed'));
    expect(dialog).toHaveTextContent('p3@example.test');
    expect(dialog).toHaveTextContent('Page 3');

    // Clicking Next now loads Page 4 labelled "Page 4", and Previous returns to Page 3 without skipping it.
    fireEvent.click(within(dialog).getByRole('button', { name: /next/i }));
    await waitFor(() => expect(dialog).toHaveTextContent('p4@example.test'));
    expect(dialog).toHaveTextContent('Page 4');

    fireEvent.click(within(dialog).getByRole('button', { name: /previous/i }));
    await waitFor(() => expect(dialog).toHaveTextContent('p3@example.test'));
    expect(dialog).toHaveTextContent('Page 3');
  });

  it('never shows "No pending client deletes" while loading, after a failed first load, or on an emptied later page', async () => {
    let resolveFirst!: (msg: Msg<unknown>) => void;
    vi.spyOn(HttpUtil, 'post')
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveFirst = resolve;
          }),
      )
      .mockResolvedValueOnce(
        new Msg(
          true,
          '',
          samplePage(12, {
            items: [
              {
                email: 'first@example.test',
                reason: 'ordinary',
                bindingStage: 'unbound',
                queuedAt: 1_700_000_000_000,
                lastAttemptAt: null,
                nextRetryAfterAt: null,
              },
            ],
            nextCursor: 'first@example.test',
            hasMore: true,
          }),
        ),
      )
      .mockResolvedValueOnce(
        new Msg(
          true,
          '',
          samplePage(12, {
            items: [],
            nextCursor: '',
            hasMore: false,
            summary: null,
          }),
        ),
      );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <NodePendingDeletesModal node={{ id: 12, name: 'truthful-node' }} onClose={noop} />
      </ConfigProvider>,
    );
    const dialog = await screen.findByRole('dialog');

    // 1. First load in progress: spinner only, never "No pending client deletes".
    expect(dialog.querySelector('.ant-spin')).not.toBeNull();
    expect(dialog).not.toHaveTextContent('No pending client deletes');

    // 2. Failed first load: red error alert only, never "No pending client deletes".
    resolveFirst(new Msg(false, 'node not found', null));
    await waitFor(() => expect(dialog).toHaveTextContent('node not found'));
    expect(dialog).not.toHaveTextContent('No pending client deletes');

    // 3. Refresh loads Page 1 with items, then Next reaches an emptied Page 2.
    fireEvent.click(within(dialog).getAllByRole('button', { name: 'Refresh' })[0]);
    await waitFor(() => expect(dialog).toHaveTextContent('first@example.test'));

    fireEvent.click(within(dialog).getByRole('button', { name: /next/i }));
    await waitFor(() =>
      expect(dialog).toHaveTextContent('No pending client deletes after this page'),
    );
    expect(dialog).toHaveTextContent('Page 2');
    expect(dialog).not.toHaveTextContent('does not guarantee all other configuration sync work');
    expect(within(dialog).getByRole('button', { name: /previous/i })).toBeEnabled();
  });

  it('serializes JSON POST with Content-Type, CSRF header, clean URL, and >512-byte cursor through real fetch', async () => {
    const meta = document.createElement('meta');
    meta.name = 'csrf-token';
    meta.content = 'csrf-token-7848';
    document.head.appendChild(meta);

    const longCursor = `long-${'x'.repeat(540)}-ت@example.test`;
    const fetchCalls: Array<{ url: string; method: string; headers: Headers; body: string }> = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = typeof input === 'string' ? input : input.toString();
      const headers = new Headers(init?.headers);
      const body = typeof init?.body === 'string' ? init.body : '';
      fetchCalls.push({ url, method: init?.method ?? 'GET', headers, body });

      const payload = body ? (JSON.parse(body) as { afterEmail?: string }) : {};
      const pageObj =
        payload.afterEmail === longCursor
          ? samplePage(15, {
              items: [
                {
                  email: 'after-long@example.test',
                  reason: 'ordinary',
                  bindingStage: 'bound',
                  queuedAt: 1_700_000_000_000,
                  lastAttemptAt: null,
                  nextRetryAfterAt: null,
                },
              ],
              nextCursor: 'after-long@example.test',
              hasMore: false,
              summary: null,
            })
          : samplePage(15, {
              items: [
                {
                  email: longCursor,
                  reason: 'receiver_identity_mismatch',
                  bindingStage: 'unbound',
                  queuedAt: 1_700_000_000_000,
                  lastAttemptAt: null,
                  nextRetryAfterAt: null,
                },
              ],
              nextCursor: longCursor,
              hasMore: true,
            });
      return new Response(JSON.stringify({ success: true, msg: '', obj: pageObj }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    });

    try {
      renderWithProviders(
        <ConfigProvider theme={{ token: { motion: false } }}>
          <NodePendingDeletesModal node={{ id: 15, name: 'json-post-node' }} onClose={noop} />
        </ConfigProvider>,
      );
      const dialog = await screen.findByRole('dialog');
      await waitFor(() => expect(dialog).toHaveTextContent(longCursor));

      fireEvent.click(within(dialog).getByRole('button', { name: /next/i }));
      await waitFor(() => expect(dialog).toHaveTextContent('after-long@example.test'));

      expect(fetchCalls).toHaveLength(2);
      for (const call of fetchCalls) {
        expect(call.method).toBe('POST');
        expect(call.url).toBe('/panel/api/nodes/pendingDeletes/15');
        expect(call.url).not.toContain('?');
        expect(call.url).not.toContain('long-');
        expect(call.headers.get('content-type')).toBe('application/json');
        expect(call.headers.get('x-csrf-token')).toBeTruthy();
      }
      expect(JSON.parse(fetchCalls[0].body)).toEqual({ limit: 50, includeSummary: true });
      expect(JSON.parse(fetchCalls[1].body)).toEqual({
        limit: 50,
        includeSummary: false,
        afterEmail: longCursor,
      });
    } finally {
      meta.remove();
    }
  });

  it('renders empty state, sanitized error state, and RTL Persian i18n cleanly', async () => {
    const postSpy = vi
      .spyOn(HttpUtil, 'post')
      .mockResolvedValueOnce(
        new Msg(
          true,
          '',
          samplePage(9, {
            items: [],
            nextCursor: '',
            hasMore: false,
            summary: {
              totalPending: 0,
              quarantined: 0,
              countsByReason: {
                ordinary: 0,
                originalIdentityUnavailable: 0,
                receiverIdentityMismatch: 0,
                boundPeerRequired: 0,
                other: 0,
              },
              oldestQueuedAt: null,
              nextRetryAfterAt: null,
            },
          }),
        ),
      )
      .mockResolvedValueOnce(new Msg(false, 'node not found', null))
      .mockResolvedValueOnce(new Msg(false, 'node not found', null));

    const { unmount } = renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <NodePendingDeletesModal node={{ id: 9, name: 'clean-node' }} onClose={noop} />
      </ConfigProvider>,
    );
    const dialog = await screen.findByRole('dialog');
    await waitFor(() => expect(dialog).toHaveTextContent('No pending client deletes'));
    expect(dialog).toHaveTextContent('does not guarantee all other configuration sync work');

    // Refresh triggers error state and hides the stale "No pending client deletes" empty message.
    fireEvent.click(within(dialog).getByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect(dialog).toHaveTextContent('node not found'));
    expect(dialog).not.toHaveTextContent('No pending client deletes');

    // Switching language updates visible labels without issuing an extra network request.
    i18n.addResourceBundle('fa-IR', 'translation', faIR, true, true);
    await act(async () => {
      await i18n.changeLanguage('fa-IR');
    });
    await waitFor(() => expect(dialog).toHaveTextContent('حذف‌های در انتظار کلاینت'));
    expect(within(dialog).getByRole('button', { name: 'بستن' })).toBeInTheDocument();
    expect(postSpy).toHaveBeenCalledTimes(2);

    // Mount in RTL direction and verify AntD RTL classes plus preserved sanitized error message.
    unmount();
    renderWithProviders(
      <ConfigProvider direction="rtl" theme={{ token: { motion: false } }}>
        <NodePendingDeletesModal node={{ id: 9, name: 'clean-node' }} onClose={noop} />
      </ConfigProvider>,
    );
    const rtlDialog = await screen.findByRole('dialog');
    await waitFor(() =>
      expect(rtlDialog.querySelector('.ant-alert-error.ant-alert-rtl')).toHaveTextContent(
        'node not found',
      ),
    );
    expect(rtlDialog.closest('.ant-modal-wrap-rtl')).not.toBeNull();
  });
});
