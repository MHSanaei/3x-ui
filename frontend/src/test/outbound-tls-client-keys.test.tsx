import { describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';

import { ThemeProvider } from '@/hooks/useTheme';
import OutboundFormModal from '@/pages/xray/outbounds/OutboundFormModal';
import { chooseSelectOption, makeTestQueryClient } from './test-utils';

const NEEDS_UNSAFE = /only with the uTLS fingerprint "unsafe"/;

async function openModal(tlsSettings: Record<string, unknown>, rest = {}) {
  const onConfirm = vi.fn();
  const queryClient = makeTestQueryClient();
  const outbound = {
    protocol: 'vless',
    tag: 'tls-out',
    settings: { address: 'a.test', port: 443, id: 'c9f0c2d0-0000-4000-8000-000000000000' },
    streamSettings: { network: 'tcp', security: 'tls', tlsSettings },
    ...rest,
  };
  const modal = (open: boolean) => (
    <QueryClientProvider client={queryClient}>
      <ThemeProvider>
        <OutboundFormModal
          open={open}
          outbound={outbound}
          existingTags={[]}
          onClose={() => {}}
          onConfirm={onConfirm}
        />
      </ThemeProvider>
    </QueryClientProvider>
  );
  const { rerender } = render(modal(false));
  rerender(modal(true));
  await act(async () => {});
  return onConfirm;
}

async function savedTls(onConfirm: ReturnType<typeof vi.fn>) {
  await act(async () => {
    fireEvent.click(document.querySelector('.ant-modal-footer .ant-btn-primary')!);
  });
  const saved = onConfirm.mock.lastCall?.[0];
  return saved && JSON.parse(JSON.stringify(saved.streamSettings.tlsSettings));
}

const click = (label: string) => fireEvent.click(screen.getByLabelText(label));
const type = (label: string, value: string) =>
  fireEvent.change(screen.getByLabelText(label), { target: { value } });

describe('outbound TLS client keys', () => {
  it('writes the keys that are set and no default for the others', async () => {
    const onConfirm = await openModal({ serverName: 'a.test', fingerprint: 'unsafe' });
    chooseSelectOption(screen.getByLabelText('Min/Max Version').id, '1.3');
    click('Session Resumption');
    click('Disable System Root');
    click('Add trusted CA');
    type('Public Key', '/etc/ssl/private-ca.pem');

    expect(await savedTls(onConfirm)).toEqual({
      serverName: 'a.test',
      fingerprint: 'unsafe',
      minVersion: '1.3',
      enableSessionResumption: true,
      disableSystemRoot: true,
      certificates: [{ usage: 'verify', certificateFile: '/etc/ssl/private-ca.pem' }],
    });
  });

  it('drops a version bound set back to Auto', async () => {
    const onConfirm = await openModal({ minVersion: '1.2', maxVersion: '1.3' });
    chooseSelectOption(screen.getByLabelText('Min/Max Version').id, 'Auto');
    expect(await savedTls(onConfirm)).toEqual({ maxVersion: '1.3' });
  });

  it('takes a CA as text and leaves the stored ones alone', async () => {
    const stored = { usage: 'verify', certificateFile: '/ca.pem' };
    const onConfirm = await openModal({ certificates: [stored] });
    click('Add trusted CA');
    fireEvent.click(screen.getAllByRole('radio', { name: 'File Content' })[1]);
    fireEvent.change(screen.getAllByLabelText('Public Key')[1], {
      target: { value: '-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----' },
    });

    expect((await savedTls(onConfirm)).certificates).toEqual([
      stored,
      {
        usage: 'verify',
        certificate: ['-----BEGIN CERTIFICATE-----', 'AAAA', '-----END CERTIFICATE-----'],
      },
    ]);
  });

  // The core refuses the whole config: "both file and bytes are empty".
  it('does not save a CA without a certificate', async () => {
    const onConfirm = await openModal({});
    click('Add trusted CA');
    expect(await savedTls(onConfirm)).toBeUndefined();
  });

  // Over TCP a missing fingerprint means Chrome, whose hello replaces these keys (tls.go
  // copyConfig). QUIC reads them from the plain Go config.
  it.each([
    ['tcp without a fingerprint', { minVersion: '1.3' }, {}, 1],
    ['tcp with chrome', { curvePreferences: ['X25519'], fingerprint: 'chrome' }, {}, 1],
    ['tcp with unsafe', { cipherSuites: 'TLS_AES_128_GCM_SHA256', fingerprint: 'unsafe' }, {}, 0],
    ['tcp with none of the keys', { fingerprint: 'chrome' }, {}, 0],
    [
      'hysteria',
      { minVersion: '1.3' },
      {
        protocol: 'hysteria',
        settings: { address: 'a.test', port: 443, version: 2 },
        streamSettings: {
          network: 'hysteria',
          security: 'tls',
          hysteriaSettings: { version: 2, auth: 'x' },
          tlsSettings: { minVersion: '1.3' },
        },
      },
      0,
    ],
  ])('warns when the fingerprint ignores them: %s', async (_name, tls, rest, warnings) => {
    await openModal(tls, rest);
    expect(screen.getAllByLabelText('Min/Max Version')).toHaveLength(1);
    expect(screen.queryAllByText(NEEDS_UNSAFE)).toHaveLength(warnings);
  });

  it('routes the ECH config lookup through another outbound', async () => {
    const onConfirm = await openModal({ echConfigList: 'a.test+udp://1.1.1.1' });
    click('ECH Sockopt');
    type('Dialer Proxy', 'warp');
    expect(await savedTls(onConfirm)).toMatchObject({
      echConfigList: 'a.test+udp://1.1.1.1',
      echSockopt: { dialerProxy: 'warp' },
    });
  });
});
