import { screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { DBInbound } from '@/models/dbinbound';
import InboundInfoModal from '@/pages/inbounds/info/InboundInfoModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

import masqueFixture from './golden/fixtures/inbound-full/masque-tls.json';

const LINKS_PATH = '/panel/api/clients/links/ivy%40example.test';
const BACKEND_LINK =
  'masque://edge.example.com:443?type=masque&security=tls&sni=edge.example.com#ivy-masque-ivy%40example.test';

function masqueInbound() {
  return new DBInbound({
    ...masqueFixture,
    settings: JSON.stringify(masqueFixture.settings),
    streamSettings: JSON.stringify(masqueFixture.streamSettings),
    sniffing: JSON.stringify(masqueFixture.sniffing),
    clientStats: [],
  });
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('inbound info modal', () => {
  it('shows the share links the subscription renders for the client on this inbound', async () => {
    const get = vi
      .spyOn(HttpUtil, 'get')
      .mockImplementation(async (url: string, params?: unknown) =>
        url === LINKS_PATH && (params as { inboundId?: number })?.inboundId === masqueFixture.id
          ? new Msg(true, '', [BACKEND_LINK])
          : new Msg(false, 'unexpected request', null),
      );

    renderWithProviders(<InboundInfoModal open onClose={() => {}} dbInbound={masqueInbound()} />);

    await waitFor(() => {
      const links = [...document.querySelectorAll('.link-panel-text')].map((el) => el.textContent);
      expect(links).toEqual([BACKEND_LINK]);
    });
    expect(screen.getByText('ivy-masque-ivy@example.test')).toBeTruthy();
    expect(get).toHaveBeenCalledTimes(1);
  });

  it('shows no client links when the backend renders none', async () => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', null));

    renderWithProviders(<InboundInfoModal open onClose={() => {}} dbInbound={masqueInbound()} />);

    await waitFor(() => expect(get).toHaveBeenCalledTimes(1));
    expect(document.querySelectorAll('.link-panel-text')).toHaveLength(0);
  });
});
