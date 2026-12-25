import { fireEvent, screen } from '@testing-library/react';
import { ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router';
import { afterEach, expect, it, vi } from 'vitest';

import ClientsPage from '@/pages/clients/ClientsPage';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const cells = vi.hoisted(() => ({ renders: 0 }));

vi.mock('@/pages/clients/RowCells', async (original) => {
  const actual = await original<typeof import('@/pages/clients/RowCells')>();
  return {
    ...actual,
    // Not memoised, so it renders whenever the table asks the column for its cells again.
    ClientInboundChips: (props: Parameters<typeof actual.ClientInboundChips>[0]) => {
      cells.renders++;
      return <actual.ClientInboundChips {...props} />;
    },
  };
});

const API = '/panel/api/clients';
const rows = [
  { id: 1, email: 'first@example.test', enable: true, inboundIds: [4] },
  { id: 2, email: 'second@example.test', enable: true, inboundIds: [4] },
];

afterEach(() => {
  localStorage.clear();
  document.body.classList.remove('is-col-resizing');
  vi.restoreAllMocks();
});

it('does not ask a column for its cells again while another gesture only moves a width', async () => {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
    if (url.startsWith(API + '/list/paged?')) {
      return new Msg(true, '', { items: rows, page: 1, pageSize: 25, total: 2, filtered: 2 });
    }
    if (url === '/panel/api/inbounds/options') {
      return new Msg(true, '', [
        { id: 4, port: 443, tag: 'vless-4', protocol: 'vless', enable: true },
      ]);
    }
    return new Msg(true, '', url === '/panel/api/setting/all' ? {} : []);
  });
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url === '/panel/api/setting/defaultSettings') return new Msg(true, '', { pageSize: 25 });
    return new Msg(true, '', url === '/panel/api/setting/all' ? {} : []);
  });
  renderWithProviders(
    <MemoryRouter initialEntries={['/panel/clients']}>
      <ConfigProvider theme={{ token: { motion: false } }}>
        <ClientsPage />
      </ConfigProvider>
    </MemoryRouter>,
  );
  await screen.findByRole('row', { name: /first@example\.test/ });

  const handle = screen.getByRole('button', { name: 'Resize Attached inbounds column' });
  const header = handle.closest('th')!;
  vi.spyOn(header, 'getBoundingClientRect').mockReturnValue({
    ...new DOMRect(0, 0, 196, 40).toJSON(),
    toJSON: () => ({}),
  });

  fireEvent.pointerDown(handle, { button: 0, pointerId: 1, clientX: 500 });
  const before = cells.renders;
  for (let dx = 10; dx <= 80; dx += 10) {
    fireEvent.pointerMove(window, { pointerId: 1, clientX: 500 + dx });
  }
  expect(cells.renders - before).toBe(0);

  fireEvent.pointerUp(window, { pointerId: 1 });
  expect(JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}')).toEqual({
    inboundIds: 276,
  });
});
