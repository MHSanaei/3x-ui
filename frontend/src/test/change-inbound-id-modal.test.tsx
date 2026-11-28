import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import ChangeInboundIdModal from '@/pages/inbounds/ChangeInboundIdModal';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

const post = vi.mocked(HttpUtil.post);

const CONFLICT_MESSAGE = 'The hosting node already has an inbound with this name.';

function targetInbound() {
  return new DBInbound({
    id: 7,
    port: 443,
    listen: '',
    protocol: 'vless',
    remark: 'edge',
    enable: true,
    settings: JSON.stringify({ clients: [], decryption: 'none' }),
    streamSettings: JSON.stringify({ network: 'tcp', security: 'none' }),
    sniffing: '',
    tag: 'in-443-tcp',
    nodeId: 2,
    shareAddrStrategy: 'node',
    shareAddr: '',
  });
}

beforeEach(() => {
  post.mockReset();
  post.mockResolvedValue(
    new Msg(true, '', {
      unchanged: false,
      valid: false,
      reason: 'node-tag-conflict',
      routingRefs: 1,
      nodeTagConflict: true,
    }),
  );
});

describe('ChangeInboundIdModal', () => {
  it('shows the node conflict message and keeps Apply disabled', async () => {
    renderWithProviders(
      <ChangeInboundIdModal
        open
        dbInbound={targetInbound()}
        onClose={vi.fn()}
        onSaved={vi.fn()}
      />,
    );

    const input = screen.getByRole('textbox');
    await waitFor(() => expect((input as HTMLInputElement).value).toBe('in-443-tcp'));
    fireEvent.change(input, { target: { value: 'n2-in-443-tcp' } });

    await waitFor(() => expect(screen.getByText(CONFLICT_MESSAGE)).toBeTruthy());
    expect(screen.queryByText(/node-tag-conflict/)).toBeNull();
    const apply = screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement;
    expect(apply.disabled).toBe(true);
  });
});
