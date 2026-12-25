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
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', samplePage(7)));

    const nodes: NodeRecord[] = [
      {
        id: 7,
        name: 'edge-offline',
        guid: 'g-7',
        enable: false,
        status: 'offline',
        configDirty: false,
      },
      {
        id: 0,
        name: 'sub-node',
        guid: 'g-sub',
        parentGuid: 'g-7',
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

    expect(get).not.toHaveBeenCalled();

    // Only one More button (directly enrolled node, never transitive child).
    const moreButtons = screen.getAllByRole('button', { name: /^more$/i });
    expect(moreButtons).toHaveLength(1);
    fireEvent.click(moreButtons[0]);

    const item = await screen.findByRole('menuitem', { name: 'Pending Deletes' });
    expect(item.getAttribute('aria-disabled')).not.toBe('true');
    fireEvent.click(item);

    const dialog = await screen.findByRole('dialog');
    await waitFor(() =>
      expect(get).toHaveBeenCalledWith(
        '/panel/api/nodes/pendingDeletes/7',
        { limit: 50, includeSummary: true },
        expect.objectContaining({ silent: true }),
      ),
    );
    expect(dialog).toHaveTextContent('edge-offline');
    // Literal text rendering (no HTML interpretation) and no destructive action buttons.
    expect(dialog).toHaveTextContent('<script>alert(1)</script>@example.test');
    expect(dialog.querySelector('script')).toBeNull();
    expect(within(dialog).queryByRole('button', { name: /delete|clear|force|drop/i })).toBeNull();
  });

  it('paginates with exact cursor, copies literal email, and ignores stale responses after node switch', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    let resolveNodeA!: (msg: Msg<unknown>) => void;
    const get = vi.spyOn(HttpUtil, 'get').mockImplementation((url, params) => {
      if (url === '/panel/api/nodes/pendingDeletes/1') {
        return new Promise((resolve) => {
          resolveNodeA = resolve;
        });
      }
      const p = params as { afterEmail?: string };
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
      expect(get).toHaveBeenCalledWith(
        '/panel/api/nodes/pendingDeletes/1',
        { limit: 50, includeSummary: true },
        expect.anything(),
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

    // Next page passes exact afterEmail cursor with includeSummary=false.
    fireEvent.click(within(dialog).getByRole('button', { name: /next/i }));
    await waitFor(() =>
      expect(get).toHaveBeenCalledWith(
        '/panel/api/nodes/pendingDeletes/2',
        { limit: 50, includeSummary: false, afterEmail: 'first@example.test' },
        expect.anything(),
      ),
    );
    await waitFor(() => expect(dialog).toHaveTextContent('second@example.test'));

    // Previous returns to page 1.
    fireEvent.click(within(dialog).getByRole('button', { name: /previous/i }));
    await waitFor(() => expect(dialog).toHaveTextContent('first@example.test'));
  });

  it('renders empty state, sanitized error state, and RTL Persian i18n cleanly', async () => {
    const getSpy = vi
      .spyOn(HttpUtil, 'get')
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

    // Refresh triggers error state.
    fireEvent.click(within(dialog).getByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect(dialog).toHaveTextContent('node not found'));

    // Switching language updates visible labels without issuing an extra network request.
    i18n.addResourceBundle('fa-IR', 'translation', faIR, true, true);
    await act(async () => {
      await i18n.changeLanguage('fa-IR');
    });
    await waitFor(() => expect(dialog).toHaveTextContent('حذف‌های در انتظار کلاینت'));
    expect(within(dialog).getByRole('button', { name: 'بستن' })).toBeInTheDocument();
    expect(getSpy).toHaveBeenCalledTimes(2);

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
