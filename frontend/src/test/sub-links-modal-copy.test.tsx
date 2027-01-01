import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { ClientRecord } from '@/hooks/useClients';
import SubLinksModal from '@/pages/clients/SubLinksModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const subSettings = {
  enable: true,
  subURI: 'https://sub.test/',
  subJsonURI: '',
  subJsonEnable: false,
};
const alice = { id: 1, email: 'alice', subId: 'vip#1' } as ClientRecord;
const noop = () => {};

const replaced = new Map<[object, string], PropertyDescriptor | undefined>();
function replace(target: object, key: string, value: unknown) {
  replaced.set([target, key], Object.getOwnPropertyDescriptor(target, key));
  Object.defineProperty(target, key, { value, configurable: true });
}

let copied: string[];

// A panel opened over plain http has no navigator.clipboard at all.
describe('copying subscription links on a plain http panel', () => {
  beforeEach(() => {
    copied = [];
    replace(window, 'isSecureContext', false);
    replace(navigator, 'clipboard', undefined);
    replace(document, 'execCommand', () => {
      copied.push(window.getSelection()?.toString() ?? '');
      return true;
    });
  });
  afterEach(() => {
    for (const [[target, key], descriptor] of replaced) {
      if (descriptor) Object.defineProperty(target, key, descriptor);
      else delete (target as Record<string, unknown>)[key];
    }
    replaced.clear();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('copies one link and the whole selection', async () => {
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', [alice]));
    renderWithProviders(
      <SubLinksModal
        open
        emails={['alice']}
        clients={[alice]}
        subSettings={subSettings}
        onOpenChange={noop}
      />,
    );
    const row = await screen.findByRole('row', { name: /sub\.test\/vip%231/ });
    fireEvent.click(within(row).getByRole('button', { name: 'Copy' }));
    await waitFor(() => expect(copied).toEqual(['https://sub.test/vip%231']));

    fireEvent.click(screen.getByRole('button', { name: 'Copy all' }));
    await waitFor(() => expect(copied[1]).toBe('alice\thttps://sub.test/vip%231'));
  });

  it('copies the export of a whole group', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(
      new Msg(true, '', { items: [alice], total: 1, page: 1, pageSize: 25 }),
    );
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response('alice\thttps://sub.test/vip%231', {
            headers: { 'Content-Type': 'text/plain' },
          }),
      ),
    );
    renderWithProviders(
      <SubLinksModal open group="vip" subSettings={subSettings} onOpenChange={noop} />,
    );
    await screen.findByText('https://sub.test/vip%231');
    fireEvent.click(screen.getByRole('button', { name: 'Copy all' }));
    await waitFor(() => expect(copied).toEqual(['alice\thttps://sub.test/vip%231']));
  });
});
