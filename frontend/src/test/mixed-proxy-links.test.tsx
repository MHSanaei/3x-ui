import '@testing-library/jest-dom/vitest';
import { fireEvent, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { DBInbound } from '@/models/dbinbound';
import MixedProxyLinks from '@/pages/inbounds/info/MixedProxyLinks';
import { ClipboardManager } from '@/utils';
import { renderWithProviders } from './test-utils';

const inbound = new DBInbound({
  id: 7,
  protocol: 'mixed',
  port: 1080,
  listen: '0.0.0.0',
  shareAddrStrategy: 'custom',
  shareAddr: 'proxy.test',
});
const host = {
  groupId: 'group',
  inboundIds: [7],
  hosts: ['one.test', 'two.test:8080'],
  remark: '',
};
const settings = { auth: 'password', accounts: [{ user: 'alice', pass: 'example@pass' }] };

afterEach(() => {
  vi.restoreAllMocks();
});

describe('Mixed proxy copy actions', () => {
  it('uses the selected endpoint and copies credentials without revealing them', async () => {
    const copy = vi.spyOn(ClipboardManager, 'copyText').mockResolvedValue(false);
    renderWithProviders(
      <dl>
        <MixedProxyLinks inbound={inbound} settings={settings} hosts={[host]} nodeAddress="" />
      </dl>,
    );
    const selector = screen.getByRole('combobox');
    fireEvent.change(selector, { target: { value: '1' } });
    for (const [label, expected] of [
      ['SOCKS5', 'socks5://alice:example%40pass@two.test:8080'],
      ['HTTP', 'http://alice:example%40pass@two.test:8080'],
      ['Telegram', 'https://t.me/socks?server=two.test&port=8080&user=alice&pass=example%40pass'],
      ['Copy', 'alice:example@pass'],
    ]) {
      fireEvent.click(screen.getByRole('button', { name: label }));
      expect(copy).toHaveBeenLastCalledWith(expected);
    }
    fireEvent.click(screen.getByRole('button', { name: 'more' }));
    fireEvent.click(await screen.findByText('host:port:username:password'));
    expect(copy).toHaveBeenLastCalledWith('two.test:8080:alice:example@pass');
    expect(document.body.innerHTML).not.toMatch(/alice|example(@|%40)pass/);
  });

  it('preserves stored account numbers and copies empty credentials without revealing them', () => {
    const copy = vi.spyOn(ClipboardManager, 'copyText').mockResolvedValue(false);
    const accounts = [
      { user: '', pass: 'p@ss' },
      { user: 'bob', pass: '' },
      null,
      ...settings.accounts,
    ];
    renderWithProviders(
      <dl>
        <MixedProxyLinks
          inbound={inbound}
          settings={{ ...settings, accounts }}
          hosts={[]}
          nodeAddress=""
        />
      </dl>,
    );
    expect(screen.queryByText('Username #3')).toBeNull();
    for (const [number, credentials] of [
      [1, ':p%40ss'],
      [2, 'bob:'],
      [4, 'alice:example%40pass'],
    ]) {
      const row = within(screen.getByText(`Username #${number}`).parentElement!);
      fireEvent.click(row.getByRole('button', { name: 'SOCKS5' }));
      expect(copy).toHaveBeenLastCalledWith(`socks5://${credentials}@proxy.test:1080`);
    }
    expect(document.body.innerHTML).not.toMatch(/p@ss|bob|alice/);
    fireEvent.click(screen.getAllByRole('button', { name: 'Show credentials' })[0]);
    expect(screen.getByText(':p@ss')).toBeVisible();
  });

  it('uses the custom address for anonymous links even if stale accounts are present', () => {
    const copy = vi.spyOn(ClipboardManager, 'copyText').mockResolvedValue(false);
    renderWithProviders(
      <dl>
        <MixedProxyLinks
          inbound={inbound}
          settings={{ ...settings, auth: 'noauth' }}
          hosts={[]}
          nodeAddress=""
        />
      </dl>,
    );
    fireEvent.click(screen.getByText('SOCKS5'));
    expect(copy).toHaveBeenCalledWith('socks5://proxy.test:1080');
    expect(screen.queryByText('••••:••••')).toBeNull();
  });

  it('never exposes a fallback link when Hosts exclude raw sharing', () => {
    renderWithProviders(
      <dl>
        <MixedProxyLinks
          inbound={inbound}
          settings={settings}
          hosts={[{ ...host, excludeFromSubTypes: ['raw'] }]}
          nodeAddress=""
        />
      </dl>,
    );
    expect(screen.queryByText('SOCKS5')).toBeNull();
    expect(screen.queryByText('HTTP')).toBeNull();
    expect(screen.queryByText('Telegram')).toBeNull();
  });
});
