import { render, waitFor } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { DBInbound } from '@/models/dbinbound';
import InboundInfoModal from '@/pages/inbounds/info/InboundInfoModal';

import masqueFixture from './golden/fixtures/inbound-full/masque-tls.json';

describe('inbound info modal', () => {
  it("shows a MASQUE client's share link", async () => {
    const dbInbound = new DBInbound({
      ...masqueFixture,
      settings: JSON.stringify(masqueFixture.settings),
      streamSettings: JSON.stringify(masqueFixture.streamSettings),
      sniffing: JSON.stringify(masqueFixture.sniffing),
      clientStats: [],
    });

    render(<InboundInfoModal open onClose={() => {}} dbInbound={dbInbound} />);

    await waitFor(() => {
      const links = [...document.querySelectorAll('.link-panel-text')].map((el) => el.textContent);
      expect(links).toHaveLength(1);
      expect(links[0]).toMatch(/^masque:\/\/[^@?]+:8443\?type=masque&security=tls&/);
    });
  });
});
