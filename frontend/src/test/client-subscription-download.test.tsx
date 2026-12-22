import { afterEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { http, HttpResponse } from 'msw';

import ClientInfoModal from '@/pages/clients/ClientInfoModal';
import type { ClientRecord } from '@/hooks/useClients';
import { FileManager } from '@/utils';

import { server } from './msw/server';
import { renderWithProviders } from './test-utils';

const SUB_URI = 'http://127.0.0.1:2096/sub/';
const SUB_ID = 'testsub';

const client = {
  id: 'c1',
  email: 'SUB-CLIENT',
  subId: SUB_ID,
  enable: true,
  inboundIds: [],
} as unknown as ClientRecord;

const baseSubSettings = {
  enable: true,
  subURI: SUB_URI,
  subJsonURI: '',
  subJsonEnable: false,
  subClashURI: '',
  subClashEnable: false,
};

function renderModal(subSettings = baseSubSettings) {
  return renderWithProviders(
    <ClientInfoModal
      open
      client={client}
      inboundsById={{}}
      isOnline={false}
      subSettings={subSettings}
      onOpenChange={() => {}}
    />,
  );
}

function mockSubLinks() {
  server.use(
    http.get('*/panel/api/clients/subLinks/*', () => HttpResponse.json({ success: true, obj: [] })),
  );
}

async function findDownloadButton() {
  return screen.findByRole('button', { name: /download/i });
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('ClientInfoModal subscription download', () => {
  it('shows the HTTP status when the subscription server rejects the download', async () => {
    mockSubLinks();
    const downloadTextFile = vi.spyOn(FileManager, 'downloadTextFile').mockImplementation(() => {});
    renderModal();
    const download = await findDownloadButton();
    const fetchMock = vi
      .fn()
      .mockResolvedValue({ ok: false, status: 503, text: async () => '' } as Response);
    vi.stubGlobal('fetch', fetchMock);
    fireEvent.click(download);

    const toast = await screen.findByText(/HTTP 503/);
    expect(fetchMock).toHaveBeenCalledWith(SUB_URI + SUB_ID);
    expect(toast.textContent).not.toContain(SUB_URI);
    expect(toast.textContent).not.toContain(SUB_ID);
    expect(downloadTextFile).not.toHaveBeenCalled();
    await waitFor(() => expect((download as HTMLButtonElement).disabled).toBe(false));
  });

  it('keeps the generic message when the request fails without a response', async () => {
    mockSubLinks();
    const downloadTextFile = vi.spyOn(FileManager, 'downloadTextFile').mockImplementation(() => {});
    renderModal();
    const download = await findDownloadButton();
    vi.stubGlobal(
      'fetch',
      vi.fn().mockRejectedValue(new Error(`secret-token ${SUB_URI}${SUB_ID}`)),
    );
    fireEvent.click(download);

    const toast = await screen.findByText(/something went wrong/i);
    expect(toast.textContent).not.toContain('secret-token');
    expect(toast.textContent).not.toContain(SUB_URI);
    expect(downloadTextFile).not.toHaveBeenCalled();
    await waitFor(() => expect((download as HTMLButtonElement).disabled).toBe(false));
  });

  const formats = [
    ['standard', baseSubSettings, 0, SUB_URI + SUB_ID, 'subscription-standard.txt'],
    [
      'json',
      { ...baseSubSettings, subJsonEnable: true, subJsonURI: 'http://127.0.0.1:2096/json/' },
      1,
      'http://127.0.0.1:2096/json/' + SUB_ID,
      'subscription-json.json',
    ],
    [
      'clash',
      { ...baseSubSettings, subClashEnable: true, subClashURI: 'http://127.0.0.1:2096/clash/' },
      1,
      'http://127.0.0.1:2096/clash/' + SUB_ID,
      'subscription-clash.yaml',
    ],
  ] as const;

  for (const [name, subSettings, index, url, filename] of formats) {
    it(`downloads the ${name} subscription with its content and filename`, async () => {
      mockSubLinks();
      const downloadTextFile = vi
        .spyOn(FileManager, 'downloadTextFile')
        .mockImplementation(() => {});
      renderModal(subSettings);
      const download = (await screen.findAllByRole('button', { name: /download/i }))[index];
      const fetchMock = vi
        .fn()
        .mockResolvedValue({ ok: true, status: 200, text: async () => 'payload' } as Response);
      vi.stubGlobal('fetch', fetchMock);
      fireEvent.click(download);

      await waitFor(() => expect(downloadTextFile).toHaveBeenCalledWith('payload', filename));
      expect(fetchMock).toHaveBeenCalledWith(url);
    });
  }
});
