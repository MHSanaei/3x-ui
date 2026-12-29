import { screen } from '@testing-library/react';
import { expect, it, vi } from 'vitest';

import type { HostRecord } from '@/api/queries/useHostsQuery';
import HostFormModal from '@/pages/hosts/HostFormModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

it('names every copy of a server a host is marked for, as they share one GUID', async () => {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (path) => {
    const nodes = [
      { id: 1, name: 'tokyo', guid: 'copied', key: 'node:1' },
      { id: 2, name: 'osaka', guid: 'copied', key: 'node:2' },
    ];
    return new Msg(true, '', path === '/panel/api/nodes/list' ? nodes : []);
  });
  renderWithProviders(
    <HostFormModal
      open
      mode="edit"
      host={{ groupId: 'g', remark: 'r', inboundIds: [1], nodeGuids: ['copied'] } as HostRecord}
      inboundOptions={[{ id: 1, remark: 'in', tag: 'in', protocol: 'vless' }]}
      existingHosts={[]}
      save={vi.fn()}
      onOpenChange={() => {}}
    />,
  );
  expect(await screen.findByText('tokyo, osaka')).toBeTruthy();
});
