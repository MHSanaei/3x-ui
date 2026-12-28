import '@testing-library/jest-dom/vitest';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ConfigProvider } from 'antd';
import { describe, expect, it, vi, beforeEach } from 'vitest';

import TsubasaMeshPreview from '@/pages/mesh/TsubasaMeshPreview';
import { httpRequest } from '@/api/http-init';
import { renderWithProviders } from './test-utils';

vi.mock('@/api/http-init', () => ({ httpRequest: vi.fn() }));
const request = vi.mocked(httpRequest);
const id = '0123456789abcdef';
const peer = 'fedcba9876543210';
const expiry = '2030-01-01T00:00:00Z';
const line = 'tsubasa-join:abcdefghijklmnopqrstuvwxyz123456789';
const map = {
  selfId: id,
  digest: 'abc',
  nodes: [
    { id, name: 'anchor', role: 'anchor', local: true, active: true, revoked: false },
    { id: peer, name: 'relay-one', role: 'relay', local: false, active: true, revoked: false },
  ],
  pending: [],
};
const reply = (obj: unknown) => ({
  ok: true,
  status: 200,
  statusText: 'OK',
  data: { success: true, obj },
});

beforeEach(() => request.mockReset());

describe('isolated Tsubasa Mesh preview', () => {
  it('does not mount or request without explicit admission', () => {
    renderWithProviders(<TsubasaMeshPreview admitted={false} />);
    expect(screen.queryByText('Isolated Tsubasa Mesh')).toBeNull();
    expect(request).not.toHaveBeenCalled();
  });

  it('requires successful explicit status before showing mutations', async () => {
    const user = userEvent.setup();
    request.mockResolvedValueOnce(reply({ available: false }));
    renderWithProviders(<TsubasaMeshPreview admitted />);
    expect(screen.queryByRole('button', { name: 'Invite relay' })).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(await screen.findByText('Not available or status not yet loaded')).toBeVisible();
    expect(screen.queryByRole('button', { name: 'Invite relay' })).toBeNull();
  });

  it('creates only exact relay invite after confirmation and clears the secret on close', async () => {
    const user = userEvent.setup();
    request
      .mockResolvedValueOnce(reply({ available: true, map }))
      .mockResolvedValueOnce(reply({ id: peer, role: 'relay', expiresAt: expiry, line }));
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <TsubasaMeshPreview admitted />
      </ConfigProvider>,
    );
    await user.click(screen.getByRole('button', { name: 'Refresh' }));
    await user.click(await screen.findByRole('button', { name: 'Invite relay' }));
    expect(request).toHaveBeenCalledTimes(1);
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    await waitFor(() => expect(screen.getByDisplayValue(line)).toBeVisible());
    expect(request).toHaveBeenLastCalledWith(
      'POST',
      '/panel/api/tsubasaMesh/inviteRelay',
      {},
      expect.objectContaining({ retryCsrf: false }),
    );
    await user.click(screen.getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(screen.queryByDisplayValue(line)).toBeNull());
    expect(screen.queryByRole('button', { name: 'Invite relay' })).toBeNull();
    expect(request).toHaveBeenCalledTimes(2);
  });

  it('does not retry failed mutations or expose upstream error details', async () => {
    const user = userEvent.setup();
    request
      .mockResolvedValueOnce(reply({ available: true, map }))
      .mockRejectedValueOnce(new Error(line));
    renderWithProviders(<TsubasaMeshPreview admitted />);
    await user.click(screen.getByRole('button', { name: 'Refresh' }));
    await user.click(await screen.findByRole('button', { name: 'Invite relay' }));
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    expect(await screen.findByText(/Operation could not be confirmed/)).toBeVisible();
    expect(screen.queryByText(line)).toBeNull();
    expect(screen.queryByRole('button', { name: 'Invite relay' })).toBeNull();
    expect(request).toHaveBeenCalledTimes(2);
  });

  it('disables further invitations with a pending entry and never offers to revoke self', async () => {
    const user = userEvent.setup();
    request.mockResolvedValueOnce(
      reply({
        available: true,
        map: { ...map, pending: [{ id: peer, role: 'relay', expiresAt: expiry }] },
      }),
    );
    renderWithProviders(<TsubasaMeshPreview admitted />);
    await user.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(await screen.findByRole('button', { name: 'Invite relay' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Share TCP service' })).toBeDisabled();
    expect(screen.getAllByRole('button', { name: 'Revoke access' })).toHaveLength(1);
  });
});
