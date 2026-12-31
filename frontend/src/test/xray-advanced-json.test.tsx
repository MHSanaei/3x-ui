import { ConfigProvider } from 'antd';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import XrayPage from '@/pages/xray/XrayPage';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

vi.mock('@/components/form/JsonEditor', () => ({
  default: ({ value, onChange }: { value: string; onChange: (value: string) => void }) => (
    <textarea
      aria-label="json-editor"
      value={value}
      onChange={(event) => onChange(event.target.value)}
    />
  ),
}));

const template = {
  inbounds: [{ tag: 'api' }],
  outbounds: [{ tag: 'direct', protocol: 'freedom' }],
  routing: { rules: [{ type: 'field', outboundTag: 'direct' }] },
};

const saves: string[] = [];
const editor = () => screen.getByLabelText<HTMLTextAreaElement>('json-editor');
const saveButton = () => screen.getByRole<HTMLButtonElement>('button', { name: 'Save' });
const type = (value: string) => fireEvent.change(editor(), { target: { value } });

async function openAdvanced(view: string) {
  saves.length = 0;
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url, body) => {
    if (url === '/panel/api/xray/') {
      return new Msg(true, '', JSON.stringify({ xraySetting: template, inboundTags: [] }));
    }
    if (url === '/panel/api/xray/update') saves.push((body as { xraySetting: string }).xraySetting);
    return new Msg(true, '', {});
  });
  const router = createMemoryRouter([{ path: '/xray', element: <XrayPage /> }], {
    initialEntries: ['/xray#advanced'],
  });
  renderWithProviders(
    <ConfigProvider theme={{ token: { motion: false } }}>
      <RouterProvider router={router} />
    </ConfigProvider>,
  );
  await screen.findByLabelText('json-editor');
  fireEvent.click(screen.getByRole('radio', { name: view }));
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('Advanced JSON views', () => {
  it.each([
    ['Inbounds', '[{"tag": "api"},]'],
    ['Outbounds', '[{"tag": "direct"'],
    ['Outbounds', '{"tag": "direct"}'],
    ['Routing Rules', '[{]'],
    ['All', '{"outbounds": {"tag": "direct"}}'],
    ['All', '{"routing": {"balancers": {}}}'],
  ])('refuses to save %s that Xray could not read: %s', async (view, text) => {
    await openAdvanced(view);
    expect(saveButton().disabled).toBe(true);

    type(text);
    await waitFor(() => expect(saveButton().disabled).toBe(false));
    fireEvent.click(saveButton());
    expect(await screen.findByText(/^Advanced JSON:/)).toBeTruthy();
    expect(saves).toEqual([]);
    expect(editor().value).toBe(text);
  });

  it('keeps unreadable text on screen instead of switching the view', async () => {
    await openAdvanced('Outbounds');
    type('[{');
    fireEvent.click(screen.getByRole('radio', { name: 'Routing Rules' }));
    expect(await screen.findByText(/^Advanced JSON:/)).toBeTruthy();
    expect(editor().value).toBe('[{');
  });

  it('saves the view once its text reads again', async () => {
    await openAdvanced('Outbounds');
    type('[{');
    type('[{"tag":"exit","protocol":"freedom"}]');
    fireEvent.click(saveButton());
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(JSON.parse(saves[0]).outbounds).toEqual([{ tag: 'exit', protocol: 'freedom' }]);
  });
});
