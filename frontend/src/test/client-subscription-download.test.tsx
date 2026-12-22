import { describe, expect, it, vi } from 'vitest';
import { fireEvent, screen } from '@testing-library/react';
import { http, HttpResponse } from 'msw';

import ClientInfoModal from '@/pages/clients/ClientInfoModal';
import type { ClientRecord } from '@/hooks/useClients';

import { server } from './msw/server';
import { renderWithProviders } from './test-utils';

const SUB_URI = 'http://127.0.0.1:2096/sub/';

const client = {
  id: 'c1',
  email: 'SUB-CLIENT',
  subId: 'testsub',
  enable: true,
  inboundIds: [],
} as unknown as ClientRecord;

const subSettings = {
  enable: true,
  subURI: SUB_URI,
  subJsonURI: '',
  subJsonEnable: false,
  subClashURI: '',
  subClashEnable: false,
};

describe('ClientInfoModal subscription download', () => {
  it('shows the HTTP status when the subscription server rejects the download', async () => {
    server.use(
      http.get('*/panel/api/clients/subLinks/*', () =>
        HttpResponse.json({ success: true, obj: [] }),
      ),
    );

    renderWithProviders(
      <ClientInfoModal
        open
        client={client}
        inboundsById={{}}
        isOnline={false}
        subSettings={subSettings}
        onOpenChange={() => {}}
      />,
    );

    const download = await screen.findByRole('button', { name: /download/i });
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue({ ok: false, status: 503, text: async () => '' } as Response),
    );
    fireEvent.click(download);

    expect(await screen.findByText(/HTTP 503/)).toBeTruthy();
  });

  it('does not show the browser network error when the request gets no answer', async () => {
    server.use(
      http.get('*/panel/api/clients/subLinks/*', () =>
        HttpResponse.json({ success: true, obj: [] }),
      ),
    );

    renderWithProviders(
      <ClientInfoModal
        open
        client={client}
        inboundsById={{}}
        isOnline={false}
        subSettings={subSettings}
        onOpenChange={() => {}}
      />,
    );

    const download = await screen.findByRole('button', { name: /download/i });
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')));
    fireEvent.click(download);

    expect(await screen.findByText(/something went wrong/i)).toBeTruthy();
    expect(screen.queryByText(/Failed to fetch/)).toBeNull();
  });
});
