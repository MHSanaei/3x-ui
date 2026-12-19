import { useState } from 'react';
import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { expect, it, vi } from 'vitest';

import ClientBulkAdjustModal from '@/pages/clients/ClientBulkAdjustModal';
import ClientFormModal from '@/pages/clients/ClientFormModal';
import type { ClientRecord } from '@/schemas/client';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

async function submit() {
  const button = screen.getByRole('button', { name: /Confirm$/ });
  await waitFor(() => expect(button.classList.contains('ant-btn-loading')).toBe(false));
  await act(async () => {
    fireEvent.click(button);
  });
}

it('appends both link types with metadata and reports duplicates without sending hidden quota changes', async () => {
  const onSubmit = vi.fn().mockResolvedValue({
    adjusted: 2,
    externalLinks: { added: 3, skipped: 1, errors: 0 },
  });
  const onOpenChange = vi.fn();
  renderWithProviders(
    <ClientBulkAdjustModal open count={2} onSubmit={onSubmit} onOpenChange={onOpenChange} />,
  );
  fireEvent.change(screen.getByLabelText('Add days'), { target: { value: '30' } });
  fireEvent.click(screen.getByRole('tab', { name: 'Append external links' }));
  expect(screen.getByRole('dialog').textContent).toContain('2');
  fireEvent.click(screen.getByRole('button', { name: 'Add External Link' }));
  fireEvent.change(
    screen.getByPlaceholderText(
      'vless:// · vmess:// · trojan:// · ss:// · hysteria2:// · wireguard://',
    ),
    { target: { value: 'vless://uuid@example.com:443' } },
  );
  fireEvent.click(screen.getByRole('button', { name: 'Add External Subscription' }));
  fireEvent.change(screen.getByPlaceholderText('https://provider.example/sub/…'), {
    target: { value: 'ftp://invalid.example/sub' },
  });
  await submit();
  await waitFor(() =>
    expect(
      screen.getByPlaceholderText('https://provider.example/sub/…').closest('.ant-form-item')
        ?.textContent,
    ).toContain('Enter an http(s) subscription URL.'),
  );
  expect(onSubmit).not.toHaveBeenCalled();
  fireEvent.change(screen.getByPlaceholderText('https://provider.example/sub/…'), {
    target: { value: ' https://provider.example/sub ' },
  });
  fireEvent.change(screen.getByLabelText('Name prefix'), { target: { value: '[backup] ' } });
  fireEvent.click(screen.getAllByRole('switch', { name: 'Enabled' })[1]);
  await submit();
  await waitFor(() =>
    expect(onSubmit).toHaveBeenCalledWith(0, 0, '', null, '', [
      {
        kind: 'link',
        value: 'vless://uuid@example.com:443',
        remark: '',
        enable: true,
        expiryTime: 0,
        namePrefix: '',
      },
      {
        kind: 'subscription',
        value: 'https://provider.example/sub',
        remark: '',
        enable: false,
        expiryTime: 0,
        namePrefix: '[backup] ',
      },
    ]),
  );
  await waitFor(() =>
    expect(
      screen.getByText('2 clients updated: 3 added, 1 duplicates skipped, 0 clients not found.'),
    ).toBeTruthy(),
  );
  expect(onOpenChange).toHaveBeenCalledWith(false);
});

it('preserves existing quota adjustment submission and keeps a failed append open', async () => {
  const onSubmit = vi.fn().mockResolvedValue(null);
  const onOpenChange = vi.fn();
  renderWithProviders(
    <ClientBulkAdjustModal open count={3} onSubmit={onSubmit} onOpenChange={onOpenChange} />,
  );
  fireEvent.change(screen.getByLabelText('Add days'), { target: { value: '-7' } });
  await submit();
  await waitFor(() => expect(onSubmit).toHaveBeenCalledWith(-7, 0, '', null, '', undefined));
  expect(onOpenChange).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('tab', { name: 'Append external links' }));
  fireEvent.click(screen.getByRole('button', { name: 'Add External Link' }));
  fireEvent.change(
    screen.getByPlaceholderText(
      'vless:// · vmess:// · trojan:// · ss:// · hysteria2:// · wireguard://',
    ),
    { target: { value: 'not-a-link' } },
  );
  await submit();
  await waitFor(() =>
    expect(
      screen
        .getByPlaceholderText(
          'vless:// · vmess:// · trojan:// · ss:// · hysteria2:// · wireguard://',
        )
        .closest('.ant-form-item')?.textContent,
    ).toContain('Enter a supported share link.'),
  );
  expect(onSubmit).toHaveBeenCalledTimes(1);
  fireEvent.change(
    screen.getByPlaceholderText(
      'vless:// · vmess:// · trojan:// · ss:// · hysteria2:// · wireguard://',
    ),
    { target: { value: 'trojan://pw@example.com:443' } },
  );
  await submit();
  await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(2));
  expect(onOpenChange).not.toHaveBeenCalled();
});

it('opens the existing client Links tab and blocks all writes for an invalid entry', async () => {
  const save = vi.fn().mockResolvedValue(null);
  renderWithProviders(
    <ClientFormModal
      open
      mode="edit"
      client={{ email: 'editor', uuid: 'uuid', subId: 'editor', enable: true } as ClientRecord}
      inbounds={[]}
      attachedExternalLinks={[
        {
          id: 1,
          kind: 'link',
          value: 'invalid-link',
          remark: 'keep',
          enable: true,
          expiryTime: 0,
          namePrefix: '',
          lastFetchAt: 0,
          lastFetchError: '',
        },
      ]}
      save={save}
      onOpenChange={() => {}}
    />,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() =>
    expect(
      screen
        .getByPlaceholderText(
          'vless:// · vmess:// · trojan:// · ss:// · hysteria2:// · wireguard://',
        )
        .closest('.ant-form-item')?.textContent,
    ).toContain('Enter a supported share link.'),
  );
  expect(save).not.toHaveBeenCalled();
  fireEvent.change(
    screen.getByPlaceholderText(
      'vless:// · vmess:// · trojan:// · ss:// · hysteria2:// · wireguard://',
    ),
    { target: { value: 'trojan://pw@example.com:443' } },
  );
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
  expect(save.mock.calls[0][1]).toEqual(
    expect.objectContaining({
      externalLinks: [
        {
          kind: 'link',
          value: 'trojan://pw@example.com:443',
          remark: 'keep',
          enable: true,
          expiryTime: 0,
          namePrefix: '',
        },
      ],
    }),
  );
});

const BROKEN_LINK = 'vless://id@exa%zzmple.com:443';
const REFUSAL = 'Invalid share link (invalid URL escape "%zz")';

function linkRow(id: number, value: string) {
  return {
    id,
    kind: 'link' as const,
    value,
    remark: '',
    enable: true,
    expiryTime: 0,
    namePrefix: '',
    lastFetchAt: 0,
    lastFetchError: '',
  };
}

it('lets the server refuse a share link with a known scheme before the client is written', async () => {
  const post = vi.mocked(HttpUtil.post);
  const previous = post.getMockImplementation();
  post.mockImplementation(async (url, data) => {
    if (url !== '/panel/api/xray/parseOutboundLink') return new Msg(true);
    return (data as { link: string }).link.includes('%zz')
      ? new Msg(false, REFUSAL)
      : new Msg(true, '', { protocol: 'vless' });
  });
  try {
    const save = vi.fn().mockResolvedValue(null);
    renderWithProviders(
      <ClientFormModal
        open
        mode="edit"
        client={{ email: 'editor', uuid: 'uuid', subId: 'editor', enable: true } as ClientRecord}
        inbounds={[]}
        attachedExternalLinks={[linkRow(1, BROKEN_LINK), linkRow(2, 'trojan://pw@example.com:443')]}
        save={save}
        onOpenChange={() => {}}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    const inputs = () =>
      screen.getAllByPlaceholderText(
        'vless:// · vmess:// · trojan:// · ss:// · hysteria2:// · wireguard://',
      ) as HTMLInputElement[];
    await waitFor(() =>
      expect(inputs()[0].closest('.ant-form-item')?.textContent).toContain(REFUSAL),
    );
    expect(save).not.toHaveBeenCalled();
    expect(inputs().map((input) => input.value)).toEqual([
      BROKEN_LINK,
      'trojan://pw@example.com:443',
    ]);
    expect(screen.getByRole('tab', { name: /Links/ }).getAttribute('aria-selected')).toBe('true');

    fireEvent.change(inputs()[0], { target: { value: 'vless://id@example.com:443' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(
      post.mock.calls
        .filter(([url]) => url === '/panel/api/xray/parseOutboundLink')
        .map(([, data]) => (data as { link: string }).link),
    ).toEqual([
      BROKEN_LINK,
      'trojan://pw@example.com:443',
      'vless://id@example.com:443',
      'trojan://pw@example.com:443',
    ]);
  } finally {
    post.mockImplementation(previous!);
  }
});

it('drops the share-link check and the save when the form closes mid-check', async () => {
  const post = vi.mocked(HttpUtil.post);
  const previous = post.getMockImplementation();
  let signal: AbortSignal | undefined;
  let answer: (msg: Msg) => void = () => {};
  post.mockImplementation((url, _data, config) => {
    if (url !== '/panel/api/xray/parseOutboundLink') return Promise.resolve(new Msg(true));
    signal = (config as { signal?: AbortSignal } | undefined)?.signal;
    return new Promise<Msg>((resolve) => {
      answer = resolve;
    });
  });
  try {
    const save = vi.fn().mockResolvedValue({ success: true });
    function Harness() {
      const [open, setOpen] = useState(true);
      return (
        <ClientFormModal
          open={open}
          mode="edit"
          client={{ email: 'editor', uuid: 'uuid', subId: 'editor', enable: true } as ClientRecord}
          inbounds={[]}
          attachedExternalLinks={[linkRow(1, 'trojan://pw@example.com:443')]}
          save={save}
          onOpenChange={setOpen}
        />
      );
    }
    renderWithProviders(<Harness />);
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(signal).toBeDefined());
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(signal?.aborted).toBe(true));
    await act(async () => {
      answer(new Msg(true, '', { protocol: 'trojan' }));
    });
    expect(save).not.toHaveBeenCalled();
  } finally {
    post.mockImplementation(previous!);
  }
});

it('keeps the typed links when the server refuses a bulk append', async () => {
  const onSubmit = vi.fn().mockResolvedValue(null);
  const onOpenChange = vi.fn();
  renderWithProviders(
    <ClientBulkAdjustModal open count={2} onSubmit={onSubmit} onOpenChange={onOpenChange} />,
  );
  fireEvent.click(screen.getByRole('tab', { name: 'Append external links' }));
  fireEvent.click(screen.getByRole('button', { name: 'Add External Link' }));
  const input = screen.getByPlaceholderText(
    'vless:// · vmess:// · trojan:// · ss:// · hysteria2:// · wireguard://',
  ) as HTMLInputElement;
  fireEvent.change(input, { target: { value: BROKEN_LINK } });
  await submit();
  await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
  expect(onSubmit.mock.calls[0][5]).toEqual([expect.objectContaining({ value: BROKEN_LINK })]);
  expect(onOpenChange).not.toHaveBeenCalled();
  expect(
    (
      screen.getByPlaceholderText(
        'vless:// · vmess:// · trojan:// · ss:// · hysteria2:// · wireguard://',
      ) as HTMLInputElement
    ).value,
  ).toBe(BROKEN_LINK);
});

it('shows a non-blocking warning for custom share link schemes and allows saving', async () => {
  const post = vi.mocked(HttpUtil.post);
  const previous = post.getMockImplementation();
  post.mockImplementation(async (url) => {
    if (url !== '/panel/api/xray/parseOutboundLink') return new Msg(true);
    return new Msg(false, 'unsupported link scheme');
  });
  try {
    const save = vi.fn().mockResolvedValue({ success: true });
    renderWithProviders(
      <ClientFormModal
        open
        mode="edit"
        client={{ email: 'editor', uuid: 'uuid', subId: 'editor', enable: true } as ClientRecord}
        inbounds={[]}
        attachedExternalLinks={[linkRow(1, 'dnst://payload?k=v#custom-node')]}
        save={save}
        onOpenChange={() => {}}
      />,
    );
    fireEvent.click(screen.getByRole('tab', { name: /Links/ }));
    expect(screen.getByText(/only be included in raw\/base64 subscriptions/i)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(
      post.mock.calls.filter(([url]) => url === '/panel/api/xray/parseOutboundLink'),
    ).toHaveLength(0);
  } finally {
    post.mockImplementation(previous!);
  }
});
