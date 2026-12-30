import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';

import GeodataSection from '@/pages/index/GeodataSection';
import { HttpUtil, Msg } from '@/utils';

const STANDARD_SOURCES = [
  {
    url: 'https://github.com/Loyalsoldier/v2ray-rules-dat/releases/latest/download/geoip.dat',
    file: 'geoip.dat',
  },
  {
    url: 'https://github.com/Loyalsoldier/v2ray-rules-dat/releases/latest/download/geosite.dat',
    file: 'geosite.dat',
  },
  {
    url: 'https://github.com/FDeghy/Iran-v2ray-rules/releases/latest/download/geoip.dat',
    file: 'geoip_IR.dat',
  },
  {
    url: 'https://github.com/FDeghy/Iran-v2ray-rules/releases/latest/download/geosite.dat',
    file: 'geosite_IR.dat',
  },
  {
    url: 'https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/geoip.dat',
    file: 'geoip_RU.dat',
  },
  {
    url: 'https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/geosite.dat',
    file: 'geosite_RU.dat',
  },
];

const CUSTOM_SOURCE = {
  url: 'https://example.com/geosite_custom.dat',
  file: 'geosite_custom.dat',
};

afterEach(() => {
  vi.restoreAllMocks();
});

describe('GeodataSection', () => {
  it('adds the standard sources without removing custom sources', async () => {
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(
      new Msg(
        true,
        '',
        JSON.stringify({
          xraySetting: { outbounds: [], geodata: { assets: [CUSTOM_SOURCE] } },
          geodataSources: STANDARD_SOURCES,
        }),
      ),
    );
    const user = userEvent.setup();

    render(<GeodataSection active onBusy={vi.fn()} onClose={vi.fn()} />);

    await screen.findByRole('button', {
      name: 'Use standard sources',
    });
    await waitFor(() =>
      expect(
        (screen.getByRole('button', { name: 'Use standard sources' }) as HTMLButtonElement)
          .disabled,
      ).toBe(false),
    );
    await user.click(screen.getByRole('button', { name: 'Use standard sources' }));

    await waitFor(() => {
      expect(screen.getByDisplayValue(CUSTOM_SOURCE.url)).toBeTruthy();
      for (const source of STANDARD_SOURCES) {
        expect(screen.getByDisplayValue(source.url)).toBeTruthy();
        expect(screen.getByDisplayValue(source.file)).toBeTruthy();
      }
    });
  });

  // xray-core 26.10.29 refuses a scheduled asset whose file is not .dat when it starts.
  it('refuses to save a scheduled asset whose file is not .dat', async () => {
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(
      new Msg(
        true,
        '',
        JSON.stringify({
          xraySetting: {
            outbounds: [],
            geodata: { cron: '0 4 * * *', assets: [CUSTOM_SOURCE] },
          },
          geodataSources: [],
        }),
      ),
    );
    const user = userEvent.setup();

    render(<GeodataSection active onBusy={vi.fn()} onClose={vi.fn()} />);

    const file = await screen.findByDisplayValue(CUSTOM_SOURCE.file);
    await user.clear(file);
    await user.type(file, 'geosite_custom.mmdb');
    await user.click(screen.getByRole('button', { name: 'Save & Restart Xray' }));

    expect(await screen.findByText(/File names must be/)).toBeTruthy();
    expect(screen.queryByText('Save geodata settings?')).toBeNull();
    expect(post).toHaveBeenCalledTimes(1);
  });

  async function saveGeodata(xraySetting: Record<string, unknown>) {
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockImplementation(async (url) =>
        url === '/panel/api/xray/'
          ? new Msg(true, '', JSON.stringify({ xraySetting, geodataSources: [] }))
          : new Msg(true, ''),
      );
    const user = userEvent.setup();
    render(<GeodataSection active onBusy={vi.fn()} onClose={vi.fn()} />);
    const saveButton = () =>
      screen.getByRole('button', { name: 'Save & Restart Xray' }) as HTMLButtonElement;
    await waitFor(() => expect(saveButton().disabled).toBe(false));
    await user.click(saveButton());
    await user.click(await screen.findByRole('button', { name: 'Confirm' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/xray/update', expect.anything()),
    );
    const [, sent] = post.mock.calls.find(([url]) => url === '/panel/api/xray/update') ?? [];
    return JSON.parse((sent as { xraySetting: string }).xraySetting);
  }

  // Without assets the core still reloads the files on disk at that time.
  it('keeps a schedule that has no files', async () => {
    const saved = await saveGeodata({ outbounds: [], geodata: { cron: '0 5 * * *' } });
    expect(saved.geodata).toEqual({ cron: '0 5 * * *' });
  });

  it('does not add a schedule to a template that has none', async () => {
    const saved = await saveGeodata({ outbounds: [] });
    expect(saved).not.toHaveProperty('geodata');
  });

  it.each(['@daily', '@every 12h', 'CRON_TZ=Asia/Tehran 0 4 * * *'])(
    'saves the schedule %s, which the core reads',
    async (cron) => {
      const geodata = { cron, assets: [CUSTOM_SOURCE] };
      expect((await saveGeodata({ outbounds: [], geodata })).geodata).toEqual(geodata);
    },
  );

  it('stays usable when another part of the template is in a shape the panel does not know', async () => {
    const xraySetting = {
      outbounds: [],
      routing: { rules: [{ type: 'future' }] },
      geodata: { cron: '0 4 * * *', assets: [CUSTOM_SOURCE] },
    };
    expect(await saveGeodata(xraySetting)).toEqual(xraySetting);
  });

  it('names the file of a compressed download, which the core unpacks', async () => {
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(
      new Msg(true, '', JSON.stringify({ xraySetting: { outbounds: [] }, geodataSources: [] })),
    );
    const user = userEvent.setup();
    render(<GeodataSection active onBusy={vi.fn()} onClose={vi.fn()} />);
    await waitFor(() => expect(document.querySelector('.ant-spin-spinning')).toBeNull());
    await user.click(screen.getByRole('button', { name: 'Add file' }));
    await user.type(
      screen.getByRole('textbox', { name: 'URL 1' }),
      'https://example.com/geosite_custom.dat.gz',
    );
    await user.tab();
    expect(await screen.findByDisplayValue('geosite_custom.dat')).toBeTruthy();
  });
});
