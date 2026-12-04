import { it, expect, vi } from 'vitest';
import '@testing-library/jest-dom/vitest';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';

import MoveInboundModal from '@/pages/inbounds/MoveInboundModal';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

it('previews a move before reserving it and refreshes the inbound after completion', async () => {
  const endpoint = '/panel/api/inbounds/move/11';
  const operation = '/panel/api/inbounds/move/operation/test-operation';
  const outcome = {
    operationId: 'test-operation',
    inboundId: 11,
    phase: 'reserved',
    sourceNodeId: 0,
    targetNodeId: 2,
    step: '',
  };
  let started = false;
  const onMoved = vi.fn(async () => {});
  const get = vi
    .spyOn(HttpUtil, 'get')
    .mockImplementation(
      async () => new Msg(true, '', started ? { ...outcome, phase: 'completed' } : null),
    );
  const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url === `${endpoint}/preview`) {
      return new Msg(true, '', {
        ...outcome,
        clientCount: 4,
        port: 443,
        wasEnabled: true,
        sourceName: 'Master',
        targetName: 'Edge',
        snapshotDigest: 'confirmed-preview',
        sourceAddress: '',
        targetAddress: 'edge.example.test',
      });
    }
    if (url === `${endpoint}/reserve`) return new Msg(true, '', outcome);
    if (url === `${operation}/start`) {
      started = true;
      return new Msg(true);
    }
    return new Msg(false, 'Unexpected move request');
  });
  try {
    const user = userEvent.setup();
    renderWithProviders(
      <MoveInboundModal
        record={new DBInbound({ id: 11, protocol: 'vless', port: 443, enable: true })}
        nodes={[{ id: 2, name: 'Edge', enable: true } as NodeRecord]}
        onClose={() => {}}
        onMoved={onMoved}
      />,
    );
    expect(await screen.findByRole('button', { name: 'Preview move' })).toBeDisabled();
    await user.selectOptions(
      await screen.findByRole('combobox', { name: 'Destination' }),
      screen.getByRole('option', { name: 'Edge' }),
    );
    await user.click(screen.getByRole('button', { name: 'Preview move' }));
    expect(await screen.findByText(/edge\.example\.test:443/)).toBeVisible();
    expect(post).not.toHaveBeenCalledWith(
      `${endpoint}/reserve`,
      expect.anything(),
      expect.anything(),
    );
    await user.click(screen.getByRole('button', { name: 'Reserve move' }));
    expect(post).toHaveBeenCalledWith(
      `${endpoint}/reserve`,
      { destinationId: 2, snapshotDigest: 'confirmed-preview' },
      expect.anything(),
    );
    await user.click(await screen.findByRole('button', { name: 'Start move' }));
    expect(await screen.findByText(/Moved to Edge\./, {}, { timeout: 4000 })).toBeVisible();
    await waitFor(() => expect(onMoved).toHaveBeenCalledTimes(1));
  } finally {
    get.mockRestore();
    post.mockRestore();
  }
}, 8000);
