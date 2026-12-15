import { afterEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import OutboundFormModal from '@/pages/xray/outbounds/OutboundFormModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const LINK = 'trojan://secret@example.com:8443?security=tls&sni=example.com#edge';

function renderModal() {
  renderWithProviders(
    <OutboundFormModal
      open
      outbound={null}
      existingTags={[]}
      onClose={() => {}}
      onConfirm={() => {}}
    />,
  );
}

function inputValue(label: string) {
  return (screen.getByLabelText(label) as HTMLInputElement).value;
}

function importLink(link: string) {
  fireEvent.click(screen.getByRole('tab', { name: 'JSON' }));
  fireEvent.change(screen.getByLabelText('Link'), { target: { value: link } });
  fireEvent.click(screen.getByRole('button', { name: 'Import' }));
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('OutboundFormModal link import', () => {
  it('fills the form with the outbound the server parsed from the link', async () => {
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(
      new Msg(true, '', {
        tag: 'edge',
        protocol: 'trojan',
        settings: { servers: [{ address: 'example.com', port: 8443, password: 'secret' }] },
        streamSettings: {
          network: 'tcp',
          security: 'tls',
          tcpSettings: { header: { type: 'none' } },
          tlsSettings: { serverName: 'example.com' },
        },
      }),
    );
    renderModal();

    importLink(`  ${LINK}  `);

    await waitFor(() => expect(inputValue('Tag')).toBe('edge'));
    expect(post).toHaveBeenCalledWith('/panel/api/xray/parseOutboundLink', { link: LINK });
    expect(screen.getByRole('tab', { name: 'Basics' }).getAttribute('aria-selected')).toBe('true');
    expect(inputValue('Address')).toBe('example.com');
    expect(inputValue('Password')).toBe('secret');
  });

  it('leaves the form and the link alone when the server refuses the link', async () => {
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockResolvedValue(new Msg(false, 'invalid share link (unsupported link scheme)'));
    renderModal();
    fireEvent.change(screen.getByLabelText('Tag'), { target: { value: 'kept' } });

    importLink('foo://example.com');

    await waitFor(() => expect(post).toHaveBeenCalledTimes(1));
    expect(inputValue('Link')).toBe('foo://example.com');
    fireEvent.click(screen.getByRole('tab', { name: 'Basics' }));
    expect(inputValue('Tag')).toBe('kept');
  });
});
