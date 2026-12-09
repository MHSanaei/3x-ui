import { describe, it, expect, vi } from 'vitest';
import { render, fireEvent, waitFor, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

import { ThemeProvider } from '@/hooks/useTheme';
import ClientFormModal from '@/pages/clients/ClientFormModal';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';

const INBOUND = {
  id: 4,
  port: 10443,
  protocol: 'vless',
  tag: 'in-10443-tcp',
  tlsFlowCapable: true,
  enable: true,
} as unknown as InboundOption;

const SOURCE = {
  email: 'alice',
  flow: 'xtls-rprx-vision',
  uuid: '11111111-1111-1111-1111-111111111111',
  subId: 'subid-alice',
  password: 'secret-pass',
  tgId: 424242,
  totalGB: 5 * 1024 * 1024 * 1024,
  expiryTime: 1893456000000,
  limitIp: 3,
  group: 'team-a',
  comment: 'office',
  enable: true,
} as unknown as ClientRecord;

describe('ClientFormModal clone', () => {
  it('seeds limits and attachments from the source but generates a fresh identity', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const save = vi.fn().mockResolvedValue({ success: true });
    render(
      <ThemeProvider>
        <QueryClientProvider client={qc}>
          <ClientFormModal
            open
            mode="add"
            client={null}
            cloneOf={SOURCE}
            inbounds={[INBOUND]}
            attachedIds={[4]}
            save={save}
            onOpenChange={() => {}}
          />
        </QueryClientProvider>
      </ThemeProvider>,
    );

    fireEvent.click(await screen.findByRole('button', { name: /create/i }));
    await waitFor(() => expect(save).toHaveBeenCalled());

    const [payload, meta] = save.mock.calls[0] as [
      { client: Record<string, unknown>; inboundIds: number[] },
      { isEdit: boolean },
    ];
    expect(meta.isEdit).toBe(false);
    expect(payload.inboundIds).toEqual([4]);
    expect(payload.client).toMatchObject({
      flow: 'xtls-rprx-vision',
      totalGB: SOURCE.totalGB,
      expiryTime: SOURCE.expiryTime,
      limitIp: 3,
      group: 'team-a',
      comment: 'office',
      enable: true,
    });
    expect(payload.client.email).not.toBe('alice');
    expect(payload.client.uuid).not.toBe(SOURCE.uuid);
    expect(payload.client.subId).not.toBe('subid-alice');
    expect(payload.client.password).not.toBe('secret-pass');
    expect(payload.client.tgId).not.toBe(424242);
  });
});
