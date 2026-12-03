import { fireEvent, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import NodeFormModal from '@/pages/nodes/NodeFormModal';
import type { NodeRecord, ProbeResult } from '@/schemas/node';
import type { Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

/*
 * A browser password manager autofills the first password input it mounts, so
 * the edit modal used to open with the panel login password already in the API
 * token field. Test Connection and Save then sent it as a replacement token and
 * failed. The field must stay out of the DOM until the operator asks for it.
 */

const node: NodeRecord = {
  id: 7,
  name: 'edge-seven',
  scheme: 'https',
  address: '10.0.0.7',
  port: 2053,
  basePath: '/',
  hasApiToken: true,
  enable: true,
  tlsVerifyMode: 'verify',
  inboundSyncMode: 'all',
};

function ok<T>(obj: T): Msg<T> {
  return { success: true, msg: '', obj } as Msg<T>;
}

const onlineProbe: Msg<ProbeResult> = ok({ status: 'online', latencyMs: 3 });

function renderModal() {
  const handlers = {
    testConnection: vi.fn().mockResolvedValue(onlineProbe),
    fetchFingerprint: vi.fn().mockResolvedValue(ok('')),
    fetchInbounds: vi.fn().mockResolvedValue(ok([])),
    save: vi.fn().mockResolvedValue(ok(null)),
    onOpenChange: vi.fn(),
  };
  renderWithProviders(<NodeFormModal open mode="edit" node={node} {...handlers} />);
  return handlers;
}

function tokenInput(): HTMLInputElement | null {
  return document.querySelector('input[type="password"]');
}

afterEach(() => vi.restoreAllMocks());

describe('node edit modal API token field', () => {
  it('does not render a password input when the node already has a stored token', () => {
    renderModal();

    expect(tokenInput()).toBeNull();
    expect(screen.getByRole('button', { name: 'Replace API token' })).toBeTruthy();
  });

  it('never sends a credential the browser autofilled into the first password input', async () => {
    const handlers = renderModal();

    // A password manager writes into the first password field it mounts and
    // fires input events, which reach the form the same way typing does.
    for (const input of Array.from(document.querySelectorAll('input[type="password"]'))) {
      fireEvent.change(input, { target: { value: 'panel-login-password' } });
    }

    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }));

    await waitFor(() => expect(handlers.testConnection).toHaveBeenCalledTimes(1));
    expect(handlers.testConnection.mock.calls[0][0]).not.toHaveProperty('apiToken');
    expect(handlers.testConnection.mock.calls[0][0].id).toBe(7);
  });

  it('keeps the autofilled credential out of Save as well', async () => {
    const handlers = renderModal();

    for (const input of Array.from(document.querySelectorAll('input[type="password"]'))) {
      fireEvent.change(input, { target: { value: 'panel-login-password' } });
    }

    fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(handlers.save).toHaveBeenCalledTimes(1));
    expect(handlers.save.mock.calls[0][0]).not.toHaveProperty('apiToken');
    expect(handlers.save.mock.calls[0][0].id).toBe(7);
  });

  it('keeps the stored token out of the payload on save until replacement is requested', async () => {
    const handlers = renderModal();

    fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(handlers.save).toHaveBeenCalledTimes(1));
    expect(handlers.testConnection.mock.calls[0][0]).not.toHaveProperty('apiToken');
    expect(handlers.save.mock.calls[0][0]).not.toHaveProperty('apiToken');
    expect(handlers.save.mock.calls[0][0].id).toBe(7);
  });

  it('sends an explicitly entered replacement token', async () => {
    const handlers = renderModal();

    fireEvent.click(screen.getByRole('button', { name: 'Replace API token' }));
    const input = tokenInput();
    if (!input) throw new Error('token input did not appear');
    fireEvent.change(input, { target: { value: '  fresh-token  ' } });

    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }));

    await waitFor(() => expect(handlers.testConnection).toHaveBeenCalledTimes(1));
    expect(handlers.testConnection.mock.calls[0][0].apiToken).toBe('fresh-token');
  });

  it('keeps the token field mounted for a new node', () => {
    renderWithProviders(
      <NodeFormModal
        open
        mode="add"
        node={null}
        testConnection={vi.fn().mockResolvedValue(onlineProbe)}
        fetchFingerprint={vi.fn().mockResolvedValue(ok(''))}
        fetchInbounds={vi.fn().mockResolvedValue(ok([]))}
        save={vi.fn().mockResolvedValue(ok(null))}
        onOpenChange={vi.fn()}
      />,
    );

    expect(tokenInput()).not.toBeNull();
  });
});
