import { afterEach, beforeEach, describe, expect, it, vi, type MockInstance } from 'vitest';
import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';

import ClientInfoModal from '@/pages/clients/ClientInfoModal';
import type { ClientRecord } from '@/hooks/useClients';
import { FileManager, HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

const SUB_URI = 'http://127.0.0.1:2096/sub/';
const SUB_ID = 'testsub';
const DOWNLOAD_PATH = `/panel/api/clients/subscription/download/${encodeURIComponent(SUB_ID)}`;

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

function renderModalHarness(initialClient: ClientRecord = client) {
  const controls = {
    setOpen: (_open: boolean) => {},
    setClient: (_client: ClientRecord) => {},
  };
  function Harness() {
    const [open, setOpen] = useState(true);
    const [current, setCurrent] = useState<ClientRecord>(initialClient);
    controls.setOpen = setOpen;
    controls.setClient = setCurrent;
    return (
      <ClientInfoModal
        open={open}
        client={current}
        inboundsById={{}}
        isOnline={false}
        subSettings={baseSubSettings}
        onOpenChange={setOpen}
      />
    );
  }
  renderWithProviders(<Harness />);
  return controls;
}

const secondClient = {
  ...client,
  id: 2,
  email: 'SECOND-CLIENT',
  subId: 'secondsub',
} as ClientRecord;

async function findDownloadButton() {
  return screen.findByRole('button', { name: /download/i });
}

let downloadTextFile: MockInstance<typeof FileManager.downloadTextFile>;
let consoleErrorSpy: MockInstance<typeof console.error>;
let defaultGetImpl: ReturnType<
  ReturnType<typeof vi.mocked<typeof HttpUtil.get>>['getMockImplementation']
>;

beforeEach(() => {
  downloadTextFile = vi.spyOn(FileManager, 'downloadTextFile').mockImplementation(() => {});
  consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
  defaultGetImpl = vi.mocked(HttpUtil.get).getMockImplementation();
});

// restoreAllMocks would also drop the HttpUtil mocks setup.components.ts installs once per file.
afterEach(() => {
  vi.unstubAllGlobals();
  downloadTextFile.mockRestore();
  consoleErrorSpy.mockRestore();
  if (defaultGetImpl) {
    vi.mocked(HttpUtil.get).mockImplementation(defaultGetImpl);
  }
});

describe('ClientInfoModal subscription download', () => {
  it('shows the HTTP status when the panel download endpoint returns an HTTP error', async () => {
    renderModal();
    const download = await findDownloadButton();
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
    vi.mocked(HttpUtil.get).mockImplementation(async (url: string) => {
      if (url === DOWNLOAD_PATH) {
        return new Msg(false, 'Request failed with status 503', null);
      }
      return new Msg(true, '', {});
    });

    fireEvent.click(download);

    const toast = await screen.findByText(/HTTP 503/);
    expect(HttpUtil.get).toHaveBeenCalledWith(
      DOWNLOAD_PATH,
      { format: 'standard' },
      expect.objectContaining({ silent: true, signal: expect.any(AbortSignal) }),
    );
    expect(fetchMock).not.toHaveBeenCalled();
    expect(toast.textContent).not.toContain(SUB_URI);
    expect(toast.textContent).not.toContain(SUB_ID);
    expect(consoleErrorSpy).not.toHaveBeenCalled();
    expect(downloadTextFile).not.toHaveBeenCalled();
    await waitFor(() => expect((download as HTMLButtonElement).disabled).toBe(false));
  });

  it('surfaces a safe server message without logging sensitive details', async () => {
    renderModal();
    const download = await findDownloadButton();
    vi.mocked(HttpUtil.get).mockImplementation(async (url: string) => {
      if (url === DOWNLOAD_PATH) {
        return new Msg(false, 'subscription requires a device HWID', null);
      }
      return new Msg(true, '', {});
    });

    fireEvent.click(download);

    const toast = await screen.findByText(/subscription requires a device HWID/);
    expect(toast.textContent).not.toContain(SUB_URI);
    expect(toast.textContent).not.toContain(SUB_ID);
    expect(consoleErrorSpy).not.toHaveBeenCalled();
    expect(downloadTextFile).not.toHaveBeenCalled();
    await waitFor(() => expect((download as HTMLButtonElement).disabled).toBe(false));
  });

  it('keeps the generic message when the request fails without a message', async () => {
    renderModal();
    const download = await findDownloadButton();
    vi.mocked(HttpUtil.get).mockImplementation(async (url: string) => {
      if (url === DOWNLOAD_PATH) {
        throw new Error(`secret-token ${SUB_URI}${SUB_ID}`);
      }
      return new Msg(true, '', {});
    });

    fireEvent.click(download);

    const toast = await screen.findByText(/something went wrong/i);
    expect(toast.textContent).not.toContain('secret-token');
    expect(toast.textContent).not.toContain(SUB_URI);
    expect(consoleErrorSpy).not.toHaveBeenCalled();
    expect(downloadTextFile).not.toHaveBeenCalled();
    await waitFor(() => expect((download as HTMLButtonElement).disabled).toBe(false));
  });

  const formats = [
    ['standard', baseSubSettings, 0, 'subscription-standard.txt'],
    [
      'json',
      { ...baseSubSettings, subJsonEnable: true, subJsonURI: 'http://127.0.0.1:2096/json/' },
      1,
      'subscription-json.json',
    ],
    [
      'clash',
      { ...baseSubSettings, subClashEnable: true, subClashURI: 'http://127.0.0.1:2096/clash/' },
      1,
      'subscription-clash.yaml',
    ],
  ] as const;

  for (const [name, subSettings, index, filename] of formats) {
    it(`downloads the ${name} subscription through the panel origin with its filename`, async () => {
      renderModal(subSettings);
      const download = (await screen.findAllByRole('button', { name: /download/i }))[index];
      const fetchMock = vi.fn();
      vi.stubGlobal('fetch', fetchMock);
      vi.mocked(HttpUtil.get).mockImplementation(async (url: string) => {
        if (url === DOWNLOAD_PATH) {
          return new Msg(true, '', { content: 'payload' });
        }
        return new Msg(true, '', {});
      });

      fireEvent.click(download);

      await waitFor(() => expect(downloadTextFile).toHaveBeenCalledWith('payload', filename));
      expect(HttpUtil.get).toHaveBeenCalledWith(
        DOWNLOAD_PATH,
        { format: name },
        expect.objectContaining({ silent: true, signal: expect.any(AbortSignal) }),
      );
      expect(fetchMock).not.toHaveBeenCalled();
    });
  }

  it('ignores a stale download response after closing and reopening for another client', async () => {
    const controls = renderModalHarness();

    const calls: { url: string; format?: string; signal?: AbortSignal }[] = [];
    let resolveFirst!: (msg: Msg<{ content?: string }>) => void;
    let resolveSecond!: (msg: Msg<{ content?: string }>) => void;
    const first = new Promise<Msg<{ content?: string }>>((resolve) => {
      resolveFirst = resolve;
    });
    const second = new Promise<Msg<{ content?: string }>>((resolve) => {
      resolveSecond = resolve;
    });
    vi.mocked(HttpUtil.get).mockImplementation(
      async (url: string, params?: unknown, options?: { signal?: AbortSignal }) => {
        if (url.includes('/subscription/download/')) {
          calls.push({
            url,
            format: (params as { format?: string } | undefined)?.format,
            signal: options?.signal,
          });
          return (await (calls.length === 1 ? first : second)) as never;
        }
        return new Msg(true, '', []) as never;
      },
    );

    const downloadA = await findDownloadButton();
    fireEvent.click(downloadA);
    await waitFor(() => expect(calls).toHaveLength(1));
    expect(calls[0].url).toBe(DOWNLOAD_PATH);
    expect(calls[0].signal?.aborted).toBe(false);

    act(() => controls.setOpen(false));
    expect(calls[0].signal?.aborted).toBe(true);
    act(() => {
      controls.setClient(secondClient);
      controls.setOpen(true);
    });

    const downloadB = await findDownloadButton();
    fireEvent.click(downloadB);
    await waitFor(() => expect(calls).toHaveLength(2));
    expect(calls[1].url).toBe(
      `/panel/api/clients/subscription/download/${encodeURIComponent('secondsub')}`,
    );
    expect(calls[1].signal).not.toBe(calls[0].signal);
    expect(calls[1].signal?.aborted).toBe(false);

    await act(async () => {
      resolveFirst(new Msg(true, '', { content: 'stale-A' }));
      await Promise.resolve();
    });
    expect(downloadTextFile).not.toHaveBeenCalled();
    expect((downloadB as HTMLButtonElement).disabled).toBe(true);

    await act(async () => {
      resolveSecond(new Msg(true, '', { content: 'fresh-B' }));
      await Promise.resolve();
    });
    await waitFor(() =>
      expect(downloadTextFile).toHaveBeenCalledWith('fresh-B', 'subscription-standard.txt'),
    );
    expect(downloadTextFile).toHaveBeenCalledTimes(1);
  });

  it('ignores a stale failure toast after closing and reopening for another client', async () => {
    const controls = renderModalHarness();
    const deferreds: ((msg: Msg<{ content?: string }>) => void)[] = [];
    vi.mocked(HttpUtil.get).mockImplementation(async (url: string) => {
      if (url.includes('/subscription/download/')) {
        return (await new Promise<Msg<{ content?: string }>>((resolve) => {
          deferreds.push(resolve);
        })) as never;
      }
      return new Msg(true, '', []) as never;
    });

    const downloadA = await findDownloadButton();
    fireEvent.click(downloadA);
    await waitFor(() => expect(deferreds).toHaveLength(1));

    act(() => controls.setOpen(false));
    act(() => {
      controls.setClient(secondClient);
      controls.setOpen(true);
    });
    const downloadB = await findDownloadButton();
    fireEvent.click(downloadB);
    await waitFor(() => expect(deferreds).toHaveLength(2));

    await act(async () => {
      deferreds[0](new Msg<{ content?: string }>(false, 'stale-A-secret-error', null));
      await Promise.resolve();
    });
    expect(screen.queryByText(/stale-A-secret-error/)).toBeNull();
    expect((downloadB as HTMLButtonElement).disabled).toBe(true);

    await act(async () => {
      deferreds[1](new Msg(true, '', { content: 'fresh-B' }));
      await Promise.resolve();
    });
    await waitFor(() =>
      expect(downloadTextFile).toHaveBeenCalledWith('fresh-B', 'subscription-standard.txt'),
    );
    expect(screen.queryByText(/stale-A-secret-error/)).toBeNull();
  });
});
