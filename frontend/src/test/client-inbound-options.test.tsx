import { fireEvent, screen } from '@testing-library/react';
import { beforeEach, expect, it, vi } from 'vitest';

import type { InboundOption } from '@/hooks/useClients';
import BulkAttachInboundsModal from '@/pages/clients/BulkAttachInboundsModal';
import BulkDetachInboundsModal from '@/pages/clients/BulkDetachInboundsModal';
import ClientBulkAddModal from '@/pages/clients/ClientBulkAddModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const inbounds: InboundOption[] = [
  { id: 1, protocol: 'vless', tag: 'vless-in', enable: true },
  { id: 2, protocol: 'mtproto', tag: 'mtproto-in', enable: true },
  { id: 3, protocol: 'trojan', tag: 'switched-off', enable: false },
  { id: 4, protocol: 'tunnel', tag: 'no-clients', enable: true },
];

beforeEach(() => {
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', {}));
  vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', {}));
});

const noop = () => {};

it.each([
  [
    'bulk add',
    <ClientBulkAddModal key="add" open inbounds={inbounds} onOpenChange={noop} />,
    ['vless-in', 'mtproto-in'],
  ],
  [
    'bulk attach',
    <BulkAttachInboundsModal
      key="attach"
      open
      count={1}
      inbounds={inbounds}
      onOpenChange={noop}
      onSubmit={async () => null}
    />,
    ['vless-in', 'mtproto-in'],
  ],
  [
    'bulk detach',
    <BulkDetachInboundsModal
      key="detach"
      open
      count={1}
      inbounds={inbounds}
      onOpenChange={noop}
      onSubmit={async () => null}
    />,
    ['vless-in', 'mtproto-in', 'switched-off'],
  ],
])('%s offers the inbounds a client can be put on or taken off', (_name, modal, offered) => {
  renderWithProviders(modal);
  fireEvent.click(screen.getByRole('button', { name: 'Select all' }));
  const chosen = [...document.querySelectorAll('.ant-select-selection-item-content')].map(
    (el) => el.textContent,
  );
  expect(chosen).toEqual(offered);
});
