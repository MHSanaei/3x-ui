import { describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';

import { ThemeProvider } from '@/hooks/useTheme';
import OutboundFormModal from '@/pages/xray/outbounds/OutboundFormModal';
import { makeTestQueryClient } from './test-utils';

// SHA-256 of "x" in the encodings an operator may paste.
const PIN_HEX = '2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881';
const PIN_OPENSSL = PIN_HEX.toUpperCase().match(/../g)!.join(':');
const PIN_BASE64 = 'LXEWQrcmsEQBYnyp+6wy9chTD7GQPMTbAiWHF5IaSIE=';

function tlsOutbound(tlsSettings: Record<string, unknown>) {
  return {
    protocol: 'vless',
    tag: 'pinned-out',
    settings: {
      vnext: [
        {
          address: '203.0.113.10',
          port: 8443,
          users: [{ id: 'c9f0c2d0-0000-4000-8000-000000000000', encryption: 'none' }],
        },
      ],
    },
    streamSettings: { network: 'tcp', security: 'tls', tlsSettings },
  };
}

async function flush() {
  await act(async () => {
    await new Promise((r) => setTimeout(r, 0));
  });
}

async function openModal(outbound: Record<string, unknown>) {
  const onConfirm = vi.fn();
  const queryClient = makeTestQueryClient();
  const tree = (open: boolean) => (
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
  const { rerender } = render(tree(false));
  rerender(tree(true));
  await flush();
  return onConfirm;
}

async function save() {
  const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
  await act(async () => {
    fireEvent.click(ok);
  });
  await flush();
}

describe('Outbound TLS pinned certificate format', () => {
  // xray-core hex-decodes each comma-separated pcs entry and refuses the whole config on
  // anything else, so a base64 pin accepted here fails the Xray settings save instead.
  it.each([
    ['base64', PIN_BASE64],
    ['31-byte hex', PIN_HEX.slice(0, 62)],
  ])('refuses a %s pin that xray-core cannot decode', async (_name, pin) => {
    const onConfirm = await openModal(
      tlsOutbound({ serverName: 'example.com', pinnedPeerCertSha256: pin }),
    );

    await save();

    expect(onConfirm).not.toHaveBeenCalled();
    expect(screen.getByText(/64-character hex SHA-256/)).toBeTruthy();
  });

  it('saves hex pins in the OpenSSL colon form and as a list', async () => {
    const pins = `${PIN_OPENSSL}, ${PIN_HEX},`;
    const onConfirm = await openModal(
      tlsOutbound({ serverName: 'example.com', pinnedPeerCertSha256: pins }),
    );

    await save();

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as {
      streamSettings: { tlsSettings: { pinnedPeerCertSha256?: string } };
    };
    expect(payload.streamSettings.tlsSettings.pinnedPeerCertSha256).toBe(pins);
  });
});
