import '@testing-library/jest-dom/vitest';
import { act, screen } from '@testing-library/react';
import { ConfigProvider } from 'antd';
import { expect, it, vi } from 'vitest';

import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { DBInbound } from '@/models/dbinbound';
import MoveInboundModal from '@/pages/inbounds/MoveInboundModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

// A file of its own: antd keeps the elements of later tests hidden once one has run on fake timers.
it('does not take a status it could not read for a move that is stuck', async () => {
  vi.useFakeTimers();
  try {
    const status = {
      operationId: 'healthy',
      inboundId: 11,
      sourceNodeId: 0,
      targetNodeId: 2,
      phase: 'reserved',
      step: '',
    };
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', status));
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <MoveInboundModal
          record={new DBInbound({ id: 11, protocol: 'vless', port: 443 })}
          nodes={[{ id: 2, name: 'Edge', enable: true } as NodeRecord]}
          onClose={() => {}}
          onMoved={async () => {}}
        />
      </ConfigProvider>,
    );
    const nextPoll = () => act(() => vi.advanceTimersByTimeAsync(2000));
    await nextPoll();
    get.mockResolvedValue(new Msg(false, 'no answer'));
    await nextPoll();
    expect(screen.getByText('no answer')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Give up on this move' })).toBeNull();
    get.mockResolvedValue(new Msg(true, '', status));
    await nextPoll();
    expect(screen.queryByText('no answer')).toBeNull();
    expect(screen.getByRole('button', { name: 'Start move' })).toBeInTheDocument();
  } finally {
    vi.useRealTimers();
  }
});
