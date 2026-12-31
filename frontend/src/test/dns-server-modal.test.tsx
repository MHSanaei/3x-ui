import { describe, expect, it, vi } from 'vitest';
import { act, fireEvent, screen } from '@testing-library/react';

import DnsServerModal, { type DnsServerValue } from '@/pages/xray/dns/DnsServerModal';
import { renderWithProviders } from './test-utils';

describe('DnsServerModal', () => {
  it.each([
    'https://dns.example/dns-query',
    'quic+local://dns.example',
    { address: 'https://dns.example:8443/dns-query', port: 443, timeoutMs: 4000 },
    { address: 'quic+local://dns.example', port: 853, timeoutMs: 4000 },
    'udp+local://1.0.0.1',
    { address: 'udp://1.0.0.1:5353', port: 53, timeoutMs: 4000 },
  ])('uses the plain DNS default after editing %j into an IP', async (server) => {
    const onConfirm = vi.fn();
    renderWithProviders(
      <DnsServerModal open server={server} isEdit onClose={() => {}} onConfirm={onConfirm} />,
    );
    expect(screen.queryByLabelText('Port')).toBeNull();
    fireEvent.change(screen.getByLabelText('Address'), { target: { value: '1.1.1.1' } });
    expect((screen.getByLabelText('Port') as HTMLInputElement).value).toBe('53');
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
    });
    expect(onConfirm).toHaveBeenCalledWith('1.1.1.1');
  });

  it('offers the port for DoT, whose URL carries none', () => {
    renderWithProviders(
      <DnsServerModal
        open
        server="tls://dns.example.com"
        isEdit
        onClose={() => {}}
        onConfirm={() => {}}
      />,
    );

    expect(screen.getByLabelText('Port')).toBeTruthy();
  });

  it('retains the plain port across edits and saves only the URL port for DoH', async () => {
    const onConfirm = vi.fn();
    renderWithProviders(
      <DnsServerModal
        open
        server={{ address: '1.1.1.1', port: 5353, id: 'test', timeoutMs: 4000 }}
        isEdit
        onClose={() => {}}
        onConfirm={onConfirm}
      />,
    );
    const address = screen.getByLabelText('Address');
    fireEvent.change(address, { target: { value: '8.8.8.8' } });
    expect((screen.getByLabelText('Port') as HTMLInputElement).value).toBe('5353');
    const url = 'https://dns.example:8443/dns-query';
    fireEvent.change(address, { target: { value: url } });
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
    });
    expect(onConfirm.mock.calls[0][0]).toMatchObject({ address: url, id: 'test' });
    expect(onConfirm.mock.calls[0][0]).not.toHaveProperty('port');
  });

  // A Lua dns.script (xray-core 26.10.10) picks servers by id; the modal rebuilds the
  // server on save, and collapsing an otherwise plain one to its address lost the id.
  it('keeps the server id through an edit', async () => {
    const onConfirm = vi.fn();
    renderWithProviders(
      <DnsServerModal
        open
        server={{ address: '1.1.1.1', id: 'cf', timeoutMs: 4000 }}
        isEdit
        onClose={() => {}}
        onConfirm={onConfirm}
      />,
    );

    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0]).toMatchObject({ address: '1.1.1.1', id: 'cf' });
  });

  it('saves an id typed for a plain server', async () => {
    const onConfirm = vi.fn();
    renderWithProviders(
      <DnsServerModal open server="1.1.1.1" isEdit onClose={() => {}} onConfirm={onConfirm} />,
    );

    fireEvent.change(screen.getByLabelText('ID'), { target: { value: 'cf' } });
    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });

    expect(onConfirm.mock.calls[0][0]).toMatchObject({ address: '1.1.1.1', id: 'cf' });
  });

  async function saveUnchanged(server: DnsServerValue): Promise<unknown> {
    const onConfirm = vi.fn();
    renderWithProviders(
      <DnsServerModal open server={server} isEdit onClose={() => {}} onConfirm={onConfirm} />,
    );
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
    });
    return onConfirm.mock.calls[0][0];
  }

  // The core falls back to the global DNS setting only when the server has no key of its own.
  it('leaves the cache settings to the global ones unless the server sets them', async () => {
    const saved = await saveUnchanged({ address: '1.1.1.1', domains: ['a.com'], timeoutMs: 4000 });
    expect(saved).toMatchObject({ address: '1.1.1.1', domains: ['a.com'] });
    for (const key of ['disableCache', 'serveStale', 'serveExpiredTTL']) {
      expect(saved).not.toHaveProperty(key);
    }
  });

  it('keeps a cache setting the server switched off for itself', async () => {
    const server = {
      address: '1.1.1.1',
      disableCache: false,
      serveStale: false,
      serveExpiredTTL: 0,
      timeoutMs: 4000,
    };
    expect(await saveUnchanged(server)).toMatchObject(server);
  });

  it('writes a cache setting picked for one server', async () => {
    const onConfirm = vi.fn();
    renderWithProviders(
      <DnsServerModal open server="1.1.1.1" isEdit onClose={() => {}} onConfirm={onConfirm} />,
    );
    fireEvent.mouseDown(screen.getByRole('combobox', { name: 'Serve Stale' }));
    fireEvent.click(
      await screen.findByText('Disabled', { selector: '.ant-select-item-option-content' }),
    );
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
    });
    expect(onConfirm.mock.calls[0][0]).toMatchObject({ address: '1.1.1.1', serveStale: false });
    expect(onConfirm.mock.calls[0][0]).not.toHaveProperty('disableCache');
  });

  it('keeps an option the form has no field for', async () => {
    const saved = await saveUnchanged({ address: '1.1.1.1', timeoutMs: 4000, futureOption: 'x' });
    expect(saved).toMatchObject({ address: '1.1.1.1', futureOption: 'x' });
  });
});
