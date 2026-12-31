import { describe, it, expect, vi } from 'vitest';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { EditorView } from '@codemirror/view';
import { QueryClientProvider } from '@tanstack/react-query';

import { ThemeProvider } from '@/hooks/useTheme';
import { rawOutboundToFormValues } from '@/lib/xray/outbound-form-adapter';
import OutboundFormModal from '@/pages/xray/outbounds/OutboundFormModal';
import { HttpUtil, Msg } from '@/utils';
import {
  renderWithProviders,
  fieldLabels,
  listSelectOptions,
  chooseSelectOption,
  makeTestQueryClient,
} from './test-utils';

function renderModal(outbound: Record<string, unknown> | null = null, openvpnEnabled = false) {
  return renderWithProviders(
    <OutboundFormModal
      open
      openvpnEnabled={openvpnEnabled}
      outbound={outbound}
      existingTags={[]}
      onClose={() => {}}
      onConfirm={() => {}}
    />,
  );
}

function formItemByLabel(label: string): Element | undefined {
  return Array.from(document.querySelectorAll('.ant-form-item')).find(
    (el) => (el.querySelector('.ant-form-item-label label')?.textContent ?? '').trim() === label,
  );
}

function chooseOptionByLabel(label: string, optionText: string) {
  const native = formItemByLabel(label)?.querySelector('select');
  if (native) {
    const option = Array.from(native.options).find((item) => item.text === optionText);
    if (!option) throw new Error(`Option '${optionText}' not found for ${label}`);
    fireEvent.change(native, { target: { value: option.value } });
    return;
  }
  const select = formItemByLabel(label)?.querySelector('.ant-select');
  if (!select) throw new Error(`${label} select not found`);
  fireEvent.mouseDown(select.querySelector('.ant-select-selector') ?? select);
  const option = Array.from(document.querySelectorAll('.ant-select-item-option')).find(
    (o) => (o.getAttribute('title') ?? o.textContent ?? '').trim() === optionText,
  );
  if (!option) throw new Error(`Option '${optionText}' not found for ${label}`);
  fireEvent.click(option);
}

function toggleSwitch(label: string) {
  const item = Array.from(document.querySelectorAll('.ant-form-item')).find(
    (el) => (el.querySelector('.ant-form-item-label label')?.textContent ?? '').trim() === label,
  );
  const control = item?.querySelector('.ant-switch');
  if (!control) throw new Error(`${label} switch not found`);
  fireEvent.click(control);
}

describe('OutboundFormModal', () => {
  it('leaves OpenVPN out of generic creation', () => {
    renderModal(null, true);
    const protocols = listSelectOptions('protocol');
    expect(protocols).toContain('vless');
    expect(protocols).not.toContain('openvpn');
  }, 15_000);

  it('imports OpenVPN files into the paste field and saves the exact profile', async () => {
    const save = vi.fn();
    renderWithProviders(
      <OutboundFormModal
        open
        openvpnEnabled
        initialProtocol="openvpn"
        outbound={null}
        existingTags={[]}
        onClose={() => {}}
        onConfirm={save}
      />,
    );
    const profile = await screen.findByLabelText('OpenVPN profile');
    const lines = ['client', 'dev tun', ...Array<string>(126).fill('# Synthetic UTF-8 É')];
    for (const directive of ['ca', 'cert', 'key', 'tls-auth']) {
      lines.push(`<${directive}>`, 'synthetic placeholder', `</${directive}>`);
    }
    const original = lines.join('\r\n') + '\r\n';
    const file = new File([original], 'example.ovpn', { type: 'text/plain' });
    Object.defineProperty(file, 'arrayBuffer', {
      value: async () => new TextEncoder().encode(original).buffer,
    });
    fireEvent.click(screen.getByText('Import .ovpn file'));
    const upload = document.querySelector('input[type="file"]');
    expect(upload).toBeTruthy();
    fireEvent.change(upload!, { target: { files: [file] } });
    await act(async () => {});
    expect((profile as HTMLTextAreaElement).value).toBe(original.replaceAll('\r\n', '\n'));
    fireEvent.click(screen.getByText('Paste profile'));
    expect((profile as HTMLTextAreaElement).value).toBe(original.replaceAll('\r\n', '\n'));
    fireEvent.change(screen.getByLabelText('Tag'), {
      target: { value: 'vpn' },
    });
    fireEvent.change(screen.getByLabelText('Username'), { target: { value: 'fixture' } });
    const password = screen.getByLabelText('Password');
    expect(password.getAttribute('type')).toBe('password');
    fireEvent.change(password, { target: { value: ' fixture-password ' } });
    fireEvent.change(screen.getByLabelText('Server certificate name (optional)'), {
      target: { value: 'node-az-41.protonvpn.net' },
    });
    toggleSwitch('Disabled');
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    });
    expect(save).toHaveBeenCalledWith({
      tag: 'vpn',
      protocol: 'openvpn',
      settings: {
        profile: original,
        username: 'fixture',
        password: ' fixture-password ',
        disabled: true,
        serverName: 'node-az-41.protonvpn.net',
      },
    });
    expect(rawOutboundToFormValues(save.mock.calls[0][0]).settings).toEqual(
      save.mock.calls[0][0].settings,
    );
  });

  it.each([
    { name: 'oversized raw name', input: ' ' + 'a'.repeat(255), valid: false },
    {
      name: 'padded valid name',
      input: '  node-az-41.protonvpn.net  ',
      valid: true,
      expected: 'node-az-41.protonvpn.net',
    },
    { name: 'blank name', input: '   ', valid: true },
  ])('handles $name consistently in Check profile and Save', async ({ input, valid, expected }) => {
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockResolvedValue(
        new Msg(true, '', { entries: [], inspected: true, validated: true, truncated: false }),
      );
    const save = vi.fn();
    try {
      renderWithProviders(
        <OutboundFormModal
          open
          openvpnEnabled
          initialProtocol="openvpn"
          outbound={null}
          existingTags={[]}
          onClose={() => {}}
          onConfirm={save}
        />,
      );
      const profile = 'client\ndev tun\n';
      fireEvent.change(await screen.findByLabelText('OpenVPN profile'), {
        target: { value: profile },
      });
      fireEvent.change(screen.getByLabelText('Tag'), { target: { value: 'vpn' } });
      fireEvent.change(screen.getByLabelText('Server certificate name (optional)'), {
        target: { value: input },
      });
      await act(async () => {
        fireEvent.click(screen.getByRole('button', { name: 'Check profile' }));
      });
      await act(async () => {
        fireEvent.click(screen.getByRole('button', { name: 'Create' }));
      });
      if (!valid) {
        expect(post).not.toHaveBeenCalled();
        expect(save).not.toHaveBeenCalled();
        return;
      }
      const settings = {
        profile,
        username: '',
        password: '',
        ...(expected && { serverName: expected }),
      };
      expect(post).toHaveBeenCalledWith(
        '/panel/api/xray/openvpnPreflight',
        settings,
        expect.anything(),
      );
      expect(save).toHaveBeenCalledWith({
        tag: 'vpn',
        protocol: 'openvpn',
        settings: { ...settings, disabled: false },
      });
    } finally {
      post.mockRestore();
    }
  });

  it('aborts stale preflight requests and shows warnings alongside failures', async () => {
    let resolveFirst!: (value: Msg) => void;
    const result = new Msg(true, '', {
      entries: [
        { line: 2, directive: 'verb', code: 'ignored_directive', capability: 'ignored' },
        { line: 3, code: 'unsupported_directive', capability: 'rejected' },
      ],
      inspected: true,
      truncated: false,
      validated: false,
      terminal: { line: 5, directive: 'ca', code: 'invalid_material', capability: 'rejected' },
    });
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveFirst = resolve;
          }),
      )
      .mockResolvedValueOnce(result);
    try {
      renderWithProviders(
        <OutboundFormModal
          open
          openvpnEnabled
          initialProtocol="openvpn"
          outbound={null}
          existingTags={[]}
          onClose={() => {}}
          onConfirm={() => {}}
        />,
      );
      const input = await screen.findByLabelText('OpenVPN profile');
      const check = screen.getByRole('button', { name: 'Check profile' });
      fireEvent.change(input, { target: { value: 'client\nverb 3\n' } });
      fireEvent.click(check);
      expect(post.mock.calls[0][2]?.signal?.aborted).toBe(false);
      fireEvent.change(input, { target: { value: 'client\nverb 3\nunknown\n' } });
      expect(post.mock.calls[0][2]?.signal?.aborted).toBe(true);
      await act(async () => resolveFirst(result));
      expect(screen.queryByText('Profile validation failed')).toBeNull();
      fireEvent.click(check);
      expect(await screen.findByText('Profile validation failed')).toBeTruthy();
      expect(screen.getByText(/Ignored hint/)).toBeTruthy();
      expect(screen.getByText('Line 2 · verb · ignored_directive')).toBeTruthy();
      expect(screen.getByText(/invalid_material/)).toBeTruthy();
      expect(post.mock.calls[1][1]).toMatchObject({ profile: 'client\nverb 3\nunknown\n' });
    } finally {
      post.mockRestore();
    }
  });

  it('directs users to the WireGuard outbound when profile check detects a WireGuard config', async () => {
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValueOnce(
      new Msg(true, '', {
        entries: [],
        inspected: true,
        truncated: false,
        validated: false,
        terminal: { line: 0, code: 'wireguard_profile_detected', capability: 'rejected' },
      }),
    );
    try {
      renderWithProviders(
        <OutboundFormModal
          open
          openvpnEnabled
          initialProtocol="openvpn"
          outbound={null}
          existingTags={[]}
          onClose={() => {}}
          onConfirm={() => {}}
        />,
      );
      const input = await screen.findByLabelText('OpenVPN profile');
      fireEvent.change(input, { target: { value: '[Interface]\n[Peer]\n' } });
      fireEvent.click(screen.getByRole('button', { name: 'Check profile' }));
      expect(await screen.findByText(/Use the WireGuard outbound protocol/)).toBeTruthy();
    } finally {
      post.mockRestore();
    }
  });

  it('opens a legacy profileMode OpenVPN outbound and saves without profileMode', async () => {
    const save = vi.fn();
    renderWithProviders(
      <OutboundFormModal
        open
        openvpnEnabled
        existingTags={[]}
        onClose={() => {}}
        onConfirm={save}
        outbound={{
          tag: 'legacy-vpn',
          protocol: 'openvpn',
          settings: {
            profile: 'client\ndev tun\n',
            username: 'u',
            password: 'p',
            profileMode: 'expressvpn-manual',
          },
        }}
      />,
    );
    await screen.findByLabelText('OpenVPN profile');
    expect(screen.queryByLabelText('Profile compatibility')).toBeNull();
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    });
    expect(save).toHaveBeenCalledWith({
      tag: 'legacy-vpn',
      protocol: 'openvpn',
      settings: {
        profile: 'client\ndev tun\n',
        username: 'u',
        password: 'p',
        disabled: false,
      },
    });
  });

  it('keeps OpenVPN credentials on edit and supports explicitly clearing them', async () => {
    const save = vi.fn();
    renderWithProviders(
      <OutboundFormModal
        open
        openvpnEnabled
        existingTags={[]}
        onClose={() => {}}
        onConfirm={save}
        outbound={{
          tag: 'vpn',
          protocol: 'openvpn',
          settings: {
            profile: 'client\ndev tun\nauth-user-pass\n',
            username: 'fixture',
            password: 'private',
          },
        }}
      />,
    );
    const password = await screen.findByLabelText('Password');
    expect(password.getAttribute('type')).toBe('password');
    expect((password as HTMLInputElement).value).toBe('private');
    const visibilityToggle = password
      .closest('.ant-input-affix-wrapper')
      ?.querySelector('[aria-label="eye-invisible"]');
    expect(visibilityToggle).toBeTruthy();
    fireEvent.click(visibilityToggle!);
    expect(password.getAttribute('type')).toBe('text');
    fireEvent.change(password, { target: { value: '' } });
    fireEvent.change(screen.getByLabelText('Username'), { target: { value: '' } });
    fireEvent.change(screen.getByLabelText('OpenVPN profile'), {
      target: { value: 'client\ndev tun\n' },
    });
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    });
    expect(save).toHaveBeenCalledWith({
      tag: 'vpn',
      protocol: 'openvpn',
      settings: { profile: 'client\ndev tun\n', username: '', password: '', disabled: false },
    });
  });

  it('hides OpenVPN in create mode when disabled but still allows editing an existing profile', async () => {
    const save = vi.fn();
    const { unmount } = renderWithProviders(
      <OutboundFormModal
        open
        openvpnEnabled={false}
        outbound={null}
        existingTags={[]}
        onClose={() => {}}
        onConfirm={save}
      />,
    );
    const select = document.getElementById('protocol');
    expect(select).toBeTruthy();
    fireEvent.mouseDown(select!.closest('.ant-select-selector') ?? select!);
    expect(screen.queryByTitle('openvpn')).toBeNull();
    unmount();

    renderWithProviders(
      <OutboundFormModal
        open
        openvpnEnabled={false}
        existingTags={[]}
        onClose={() => {}}
        onConfirm={save}
        outbound={{
          tag: 'vpn',
          protocol: 'OpenVPN',
          settings: {
            profile: 'client\ndev tun\n',
            username: '',
            password: '',
            disabled: false,
          },
        }}
      />,
    );
    await screen.findByLabelText('OpenVPN profile');
    toggleSwitch('Disabled');
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    });
    expect(save).toHaveBeenCalledWith({
      tag: 'vpn',
      protocol: 'openvpn',
      settings: { profile: 'client\ndev tun\n', username: '', password: '', disabled: true },
    });
  });

  it('shows sanitized line/category JSON validation feedback without leaking secrets', async () => {
    const save = vi.fn();
    renderWithProviders(
      <OutboundFormModal
        open
        openvpnEnabled
        outbound={null}
        existingTags={[]}
        onClose={() => {}}
        onConfirm={save}
      />,
    );
    fireEvent.click(screen.getByRole('tab', { name: 'JSON' }));
    const content = await screen.findByRole('textbox', { name: 'JSON editor' });
    const view = EditorView.findFromDOM(content);
    if (!view) throw new Error('CodeMirror editor not mounted');
    const secret = 'SUPER_SECRET_OVPN_PASS_42';
    const malformed = `{\n  "tag": "vpn",\n  "protocol": "openvpn",\n  "settings": {\n    "password": ${secret}\n  }\n}`;
    act(() => {
      view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: malformed } });
    });
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    });
    expect(save).not.toHaveBeenCalled();
    await waitFor(() => expect(document.body.textContent ?? '').toContain('JSON:'));
    const messageText = document.querySelector('.ant-message')?.textContent ?? '';
    expect(messageText).toContain('JSON:');
    expect(messageText).not.toContain(secret);
    expect(messageText).not.toContain('SUPER_SECRET');
  });

  it('field structure differs per protocol (not a vacuous snapshot loop)', async () => {
    renderModal(null);
    const protocols = listSelectOptions('protocol');
    expect(protocols.length).toBeGreaterThan(3);

    const labelsByProto: Record<string, string[]> = {};
    for (const proto of protocols) {
      chooseSelectOption('protocol', proto);
      // Flush antd Form.useWatch('protocol') so protocol-specific fields render before
      // reading; otherwise every iteration sees the same default (vless) DOM.
      await act(async () => {
        await new Promise((r) => setTimeout(r, 0));
      });
      labelsByProto[proto] = fieldLabels();
    }

    // Distinct protocols must yield distinct field sets (a vacuous loop is all-identical).
    const distinctShapes = new Set(Object.values(labelsByProto).map((l) => l.join('|')));
    expect(distinctShapes.size).toBeGreaterThan(1);

    // vless carries an Encryption field; wireguard does not — proves real protocol switching.
    if (labelsByProto.vless) {
      expect(labelsByProto.vless).toContain('Encryption');
    }
    if (labelsByProto.wireguard) {
      expect(labelsByProto.wireguard).not.toContain('Encryption');
    }
  }, 30000); // iterates every protocol, re-rendering a heavy modal each time — slow on CI runners

  // Freedom's card and the Transport tab's Sockopts block both write
  // sockopt.domainStrategy, so freedom must show only one control for it.
  it('hides the Transport sockopt strategy for freedom', () => {
    renderModal({ protocol: 'freedom', tag: 'direct', settings: {} });
    toggleSwitch('Sockopts');

    expect(fieldLabels()).toContain('Sockopts');
    expect(fieldLabels()).not.toContain('Domain Strategy');
    expect(fieldLabels()).toContain('Strategy');
  });

  it('keeps the Transport sockopt strategy for protocols without a card field', () => {
    renderModal({ protocol: 'vless', tag: 'proxy', settings: {} });
    toggleSwitch('Sockopts');

    expect(fieldLabels()).toContain('Domain Strategy');
    expect(fieldLabels()).toContain('Address+port strategy');
  });

  // Xray does not start with a freedom outbound that carries this key.
  it('neither offers nor saves an address and port strategy for freedom', async () => {
    const save = vi.fn();
    renderWithProviders(
      <OutboundFormModal
        open
        outbound={{
          protocol: 'freedom',
          tag: 'direct',
          settings: {},
          streamSettings: { sockopt: { mark: 7, addressPortStrategy: 'SrvPortOnly' } },
        }}
        existingTags={[]}
        onClose={() => {}}
        onConfirm={save}
      />,
    );
    await waitFor(() => expect(fieldLabels()).toContain('Sockopts'));
    expect(fieldLabels()).not.toContain('Address+port strategy');

    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() => expect(save).toHaveBeenCalled());
    expect(save.mock.lastCall?.[0].streamSettings).toEqual({ sockopt: { mark: 7 } });
  });

  // The core reads a lone number as a range of one, and counts packets from 1.
  it.each([
    ['1', true],
    ['1-3', true],
    ['0', false],
    ['0-3', false],
    ['x', false],
  ])('answers a freedom fragment of %s packets with %s', async (packets, accepted) => {
    const save = vi.fn();
    renderWithProviders(
      <OutboundFormModal
        open
        outbound={{
          protocol: 'freedom',
          tag: 'direct',
          settings: { fragment: { packets, length: '100-200', interval: '10-20' } },
        }}
        existingTags={[]}
        onClose={() => {}}
        onConfirm={save}
      />,
    );
    fireEvent.click(await screen.findByRole('button', { name: 'Save Changes' }));

    if (accepted) await waitFor(() => expect(save).toHaveBeenCalled());
    else expect(await screen.findByText('Use "tlshello" or a packet range like 1-3')).toBeTruthy();
    expect(save).toHaveBeenCalledTimes(accepted ? 1 : 0);
  });

  // The core migrates freedom's outbound-root targetStrategy into the very same
  // sockopt.domainStrategy the card writes, so the modal must not offer both.
  it('offers freedom one strategy knob and other protocols the root one', async () => {
    renderModal(null);

    chooseSelectOption('protocol', 'freedom');
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    const freedomLabels = fieldLabels();
    expect(freedomLabels).toContain('Strategy');
    expect(freedomLabels).not.toContain('Target Strategy');

    chooseSelectOption('protocol', 'vless');
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(fieldLabels()).toContain('Target Strategy');
  });

  it('saves a vless reverse outbound while reverse sniffing stays disabled', async () => {
    const onConfirm = vi.fn();
    renderWithProviders(
      <OutboundFormModal
        open
        outbound={{
          protocol: 'vless',
          tag: 'reverse-out',
          settings: {
            address: 'example.com',
            port: 443,
            id: 'c9f0c2d0-0000-4000-8000-000000000000',
            encryption: 'none',
            reverse: { tag: 'r1', sniffing: {} },
          },
          streamSettings: { network: 'tcp', security: 'none' },
        }}
        existingTags={[]}
        onClose={() => {}}
        onConfirm={onConfirm}
      />,
    );
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    expect(ok).toBeTruthy();
    await act(async () => {
      fireEvent.click(ok);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as {
      settings: { reverse?: { tag?: string } };
    };
    expect(payload.settings.reverse?.tag).toBe('r1');
  });

  // xray-core 26.10.10 reads a 26.9.30 xdns mask as no domain at all, so the mask editor
  // lifts it to names/addrs on open and must keep those keys registered through the save.
  it('saves a legacy xdns mask in the names/addrs shape', async () => {
    const onConfirm = vi.fn();
    const queryClient = makeTestQueryClient();
    const outbound = {
      protocol: 'vless',
      tag: 'dns-tunnel',
      settings: {
        address: 'example.com',
        port: 53,
        id: 'c9f0c2d0-0000-4000-8000-000000000000',
        encryption: 'none',
      },
      streamSettings: {
        network: 'kcp',
        security: 'none',
        kcpSettings: { mtu: 130, tti: 50 },
        finalmask: {
          udp: [
            {
              type: 'xdns',
              settings: {
                domains: [{ name: 't.example.com', types: [16], edns0: 1232 }],
                resolvers: [{ type: 'udp', settings: { addr: '8.8.8.8:53' } }],
              },
            },
          ],
        },
      },
    };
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
    // The panel keeps the modal mounted and flips `open`; mounting it already open lets
    // the add-mode transport seed replace the edited outbound's kcp stream with tcp.
    const { rerender } = render(tree(false));
    rerender(tree(true));
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as {
      streamSettings: { finalmask: { udp: Array<{ type: string; settings: unknown }> } };
    };
    expect(payload.streamSettings.finalmask.udp).toEqual([
      {
        type: 'xdns',
        settings: {
          domains: [{ names: ['t.example.com'], types: [16], edns0: 1232 }],
          resolvers: [{ addrs: ['udp://8.8.8.8:53'] }],
        },
      },
    ]);
  });

  // xray-core 26.10.10 verifies TLS against its bundled roots, not the OS store, so an
  // outbound to a server signed by a privately installed CA needs useSystemCA set.
  it('saves useSystemCA from the TLS switch', async () => {
    const onConfirm = vi.fn();
    const queryClient = makeTestQueryClient();
    const outbound = {
      protocol: 'vless',
      tag: 'tls-out',
      settings: {
        address: 'example.com',
        port: 443,
        id: 'c9f0c2d0-0000-4000-8000-000000000000',
        encryption: 'none',
      },
      streamSettings: {
        network: 'tcp',
        security: 'tls',
        tlsSettings: { serverName: 'example.com' },
      },
    };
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
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    toggleSwitch('Use system CA');
    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as {
      streamSettings: { tlsSettings: { serverName?: string; useSystemCA?: boolean } };
    };
    expect(payload.streamSettings.tlsSettings).toMatchObject({
      serverName: 'example.com',
      useSystemCA: true,
    });
  });

  // xray-core reads Google Drive's three secrets by position (ClientID, ClientSecret,
  // RefreshToken); a misordered list fails OAuth only when the tunnel first dials.
  it('gates Flow and Multiplex on the flow the transport can actually carry', async () => {
    const vless = (encryption: string, streamSettings: Record<string, unknown>) => ({
      protocol: 'vless',
      tag: 'flow-out',
      settings: {
        address: 'example.com',
        port: 443,
        id: 'c9f0c2d0-0000-4000-8000-000000000000',
        flow: 'xtls-rprx-vision',
        encryption,
      },
      streamSettings,
    });
    const openModal = async (outbound: Record<string, unknown>) => {
      const queryClient = makeTestQueryClient();
      const tree = (open: boolean) => (
        <QueryClientProvider client={queryClient}>
          <ThemeProvider>
            <OutboundFormModal
              open={open}
              outbound={outbound}
              existingTags={[]}
              onClose={() => {}}
              onConfirm={() => {}}
            />
          </ThemeProvider>
        </QueryClientProvider>
      );
      const view = render(tree(false));
      view.rerender(tree(true));
      await act(async () => {
        await new Promise((r) => setTimeout(r, 0));
      });
      return view;
    };

    const ws = await openModal(
      vless('none', { network: 'ws', security: 'tls', wsSettings: { path: '/' } }),
    );
    expect(formItemByLabel('Transmission')?.textContent).toContain('WebSocket');
    expect(formItemByLabel('Flow')).toBeUndefined();
    expect(formItemByLabel('Multiplex')).toBeDefined();
    ws.unmount();

    const xhttp = await openModal(
      vless('mlkem768x25519plus.native.0rtt.key', {
        network: 'xhttp',
        security: 'none',
        xhttpSettings: { path: '/', mode: 'auto' },
      }),
    );
    expect(formItemByLabel('Flow')).toBeDefined();
    xhttp.unmount();

    // xray-core 26.10.17 (#7182) refuses a flow on XDRIVE even inside VLESS encryption.
    await openModal(
      vless('mlkem768x25519plus.native.0rtt.key', {
        network: 'xdrive',
        security: 'none',
        xdriveSettings: { service: 'local', remoteFolder: '/srv/drive' },
      }),
    );
    expect(formItemByLabel('Transmission')?.textContent).toContain('XDRIVE');
    expect(formItemByLabel('Flow')).toBeUndefined();
  });

  // xray-core 26.10.17 (#7182) carries only VLESS over XDRIVE.
  it('offers XDRIVE only to a VLESS outbound', async () => {
    const transmissionOptions = async (protocol: string) => {
      const queryClient = makeTestQueryClient();
      const outbound = {
        protocol,
        tag: 'out',
        settings: {
          address: 'example.com',
          port: 443,
          id: 'c9f0c2d0-0000-4000-8000-000000000000',
          encryption: 'none',
        },
        streamSettings: { network: 'tcp', security: 'none' },
      };
      const tree = (open: boolean) => (
        <QueryClientProvider client={queryClient}>
          <ThemeProvider>
            <OutboundFormModal
              open={open}
              outbound={outbound}
              existingTags={[]}
              onClose={() => {}}
              onConfirm={() => {}}
            />
          </ThemeProvider>
        </QueryClientProvider>
      );
      const view = render(tree(false));
      view.rerender(tree(true));
      await act(async () => {
        await new Promise((r) => setTimeout(r, 0));
      });
      const select = formItemByLabel('Transmission')?.querySelector('.ant-select');
      if (!select) throw new Error('Transmission select not found');
      fireEvent.mouseDown(select.querySelector('.ant-select-selector') ?? select);
      const options = Array.from(document.querySelectorAll('.ant-select-item-option')).map((o) =>
        (o.getAttribute('title') ?? o.textContent ?? '').trim(),
      );
      view.unmount();
      return options;
    };

    expect(await transmissionOptions('vmess')).not.toContain('XDRIVE');
    expect(await transmissionOptions('vless')).toContain('XDRIVE');
  });

  it('saves an XDRIVE stream picked in the transmission selector', async () => {
    const onConfirm = vi.fn();
    const queryClient = makeTestQueryClient();
    const outbound = {
      protocol: 'vless',
      tag: 'drive-out',
      settings: {
        address: 'example.com',
        port: 443,
        id: 'c9f0c2d0-0000-4000-8000-000000000000',
        encryption: 'none',
        multiplex: {
          maxInnerConns: 32,
          xudpMaxInnerConns: 16,
          xudpProxyUDP443: 'skip',
          maxReuseTimes: 256,
          xudpMaxReuseTimes: 512,
        },
      },
      streamSettings: { network: 'tcp', security: 'none' },
    };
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
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    chooseOptionByLabel('Transmission', 'XDRIVE');
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    for (const [label, value] of [
      ['Remote folder', 'xray-tunnel'],
      ['Client ID', 'id.apps.googleusercontent.com'],
      ['Client secret', 'client-secret'],
      ['Refresh token', 'refresh-token'],
    ]) {
      fireEvent.change(screen.getByLabelText(label), { target: { value } });
    }
    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as {
      settings: Record<string, unknown>;
      streamSettings: Record<string, unknown>;
    };
    expect(payload.streamSettings).toMatchObject({
      network: 'xdrive',
      xdriveSettings: {
        service: 'google-drive',
        remoteFolder: 'xray-tunnel',
        secrets: ['id.apps.googleusercontent.com', 'client-secret', 'refresh-token'],
      },
    });
    // The core refuses "skip" on XDRIVE (validateXDrive), so choosing the transport drops it.
    expect(payload.settings.multiplex).toEqual({
      maxInnerConns: 32,
      xudpMaxInnerConns: 16,
      xudpProxyUDP443: 'reject',
      maxReuseTimes: 256,
      xudpMaxReuseTimes: 512,
    });
  });
});

// Each finalRules key needs a registered field, or the save drops it and the rule changes meaning.
describe('OutboundFormModal freedom firewall', () => {
  it('opens a pasted firewall and saves its replies', async () => {
    const onConfirm = vi.fn();
    const outbound = {
      protocol: 'freedom',
      tag: 'direct',
      settings: {
        firewall: [
          { action: 'block', ip: ['geoip:private'], logLevel: 'info', reply: { type: 'http' } },
          {
            action: 'block',
            port: '25',
            reply: { type: 'custom', customResponseData: 'SFRUUA==' },
          },
        ],
      },
    };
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
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    fireEvent.change(screen.getByLabelText('Custom response (base64)'), {
      target: { value: 'T0s=' },
    });
    await act(async () => {
      fireEvent.click(document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0].settings).toEqual({
      finalRules: [
        { action: 'block', ip: ['geoip:private'], logLevel: 'info', reply: { type: 'http' } },
        { action: 'block', port: '25', reply: { type: 'custom', customResponseData: 'T0s=' } },
      ],
    });
  });
});

// xray-core 26.12.22 (#7532, #7281) runs a direct outbound's sockets through finalmask: "turn"
// relays its UDP and "proxy-protocol" replaces settings.proxyProtocol on its TCP.
describe('OutboundFormModal freedom finalmask', () => {
  it('keeps every turn and proxy-protocol key across an edit', async () => {
    const onConfirm = vi.fn();
    const turn = {
      servers: [
        { server: 'turn-a.test:3478', username: 'u1', password: 'p1' },
        { server: 'turn-b.test:3478', username: 'u2', password: 'p2' },
      ],
      timeout: 5000,
      lifetime: 600,
      idle: 300,
      noChannelBind: true,
    };
    const outbound = {
      protocol: 'freedom',
      tag: 'direct',
      settings: {},
      streamSettings: {
        finalmask: {
          tcp: [{ type: 'proxy-protocol', settings: { version: 1 } }],
          udp: [{ type: 'turn', settings: turn }],
        },
      },
    };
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
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    fireEvent.change(document.getElementById('finalmask_udp_0_settings_servers_1_username')!, {
      target: { value: 'u3' },
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    await act(async () => {
      fireEvent.click(document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0].streamSettings).toEqual({
      finalmask: {
        tcp: [{ type: 'proxy-protocol', settings: { version: 1 } }],
        udp: [
          {
            type: 'turn',
            settings: {
              ...turn,
              servers: [turn.servers[0], { ...turn.servers[1], username: 'u3' }],
            },
          },
        ],
      },
    });
  });
});

// xray-core 26.10.17 (#7182) renamed the service "google-drive"; an outbound saved before still
// says "Google Drive", which the editor lifts so its secrets stay editable.
describe('OutboundFormModal XDRIVE service name', () => {
  it('opens a stored "Google Drive" outbound under the new service name', async () => {
    const onConfirm = vi.fn();
    const queryClient = makeTestQueryClient();
    const outbound = {
      protocol: 'vless',
      tag: 'drive-out',
      settings: {
        address: 'example.com',
        port: 443,
        id: 'c9f0c2d0-0000-4000-8000-000000000000',
        encryption: 'mlkem768x25519plus.native.0rtt.key',
      },
      streamSettings: {
        network: 'xdrive',
        security: 'none',
        xdriveSettings: {
          service: 'Google Drive',
          remoteFolder: 'xray-tunnel',
          secrets: ['id', 'secret', 'token'],
        },
      },
    };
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
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect((screen.getByLabelText('Client ID') as HTMLInputElement).value).toBe('id');
    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as { streamSettings: Record<string, unknown> };
    expect(payload.streamSettings.xdriveSettings).toMatchObject({
      service: 'google-drive',
      secrets: ['id', 'secret', 'token'],
    });
  });
});

// xray-core 26.10.31 (#7231): every S3 key needs a registered field or the editor drops it on save.
describe('OutboundFormModal XDRIVE S3 storage', () => {
  it('opens and saves a stored S3 outbound unchanged', async () => {
    const onConfirm = vi.fn();
    const queryClient = makeTestQueryClient();
    const xdriveSettings = {
      service: 's3',
      remoteFolder: 'xdrive',
      secrets: ['AKID', 'SECRET', 'TOKEN'],
      s3: {
        endpoint: 'https://storage.yandexcloud.net',
        region: 'ru-central1',
        bucket: 'example-bucket',
        pathStyle: false,
      },
    };
    const outbound = {
      protocol: 'vless',
      tag: 's3-out',
      settings: {
        address: 'example.com',
        port: 443,
        id: 'c9f0c2d0-0000-4000-8000-000000000000',
        encryption: 'mlkem768x25519plus.native.0rtt.key',
      },
      streamSettings: { network: 'xdrive', security: 'none', xdriveSettings },
    };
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
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect((screen.getByLabelText('Bucket') as HTMLInputElement).value).toBe('example-bucket');
    expect((screen.getByLabelText('Access key ID') as HTMLInputElement).value).toBe('AKID');
    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as { streamSettings: Record<string, unknown> };
    expect(payload.streamSettings.xdriveSettings).toMatchObject(xdriveSettings);
  });
});

// xray-core 26.10.10 dials the XDRIVE storage API with the outbound's tlsSettings (SNI,
// uTLS fingerprint), so switching a TLS outbound to XDRIVE must keep them.
describe('OutboundFormModal XDRIVE TLS', () => {
  it('keeps TLS when a TLS outbound moves to XDRIVE', async () => {
    const onConfirm = vi.fn();
    const queryClient = makeTestQueryClient();
    const outbound = {
      protocol: 'vless',
      tag: 'drive-out',
      settings: {
        address: 'www.google.com',
        port: 443,
        id: 'c9f0c2d0-0000-4000-8000-000000000000',
        encryption: 'none',
      },
      streamSettings: {
        network: 'tcp',
        security: 'tls',
        tlsSettings: { serverName: 'www.google.com', fingerprint: 'chrome' },
      },
    };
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
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    chooseOptionByLabel('Transmission', 'XDRIVE');
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    expect((screen.getByRole('radio', { name: 'TLS' }) as HTMLInputElement).checked).toBe(true);
    for (const [label, value] of [
      ['Remote folder', 'xray-tunnel'],
      ['Client ID', 'id.apps.googleusercontent.com'],
      ['Client secret', 'client-secret'],
      ['Refresh token', 'refresh-token'],
    ]) {
      fireEvent.change(screen.getByLabelText(label), { target: { value } });
    }
    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as { streamSettings: Record<string, unknown> };
    expect(payload.streamSettings).toMatchObject({
      network: 'xdrive',
      security: 'tls',
      tlsSettings: { serverName: 'www.google.com', fingerprint: 'chrome' },
    });
  });
});

describe('OutboundFormModal MASQUE', () => {
  // xray-core refuses user/pass next to warp, and builds the WARP client certificate
  // from privateKey; a save that kept stale credentials or dropped a key never connects.
  it('saves a WARP-over-MASQUE outbound without Basic-auth credentials', async () => {
    const onConfirm = vi.fn();
    const queryClient = makeTestQueryClient();
    const outbound = {
      protocol: 'masque',
      tag: 'warp-masque',
      settings: { address: '162.159.198.1', port: 443 },
      streamSettings: {
        network: 'masque',
        security: 'tls',
        tlsSettings: { serverName: '' },
        masqueSettings: { user: 'old-user', pass: 'old-pass' },
      },
    };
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
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    toggleSwitch('WARP');
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    fireEvent.change(screen.getByLabelText('Private key'), { target: { value: 'PRIVATE-PEM' } });
    fireEvent.change(screen.getByLabelText('Endpoint public key'), {
      target: { value: 'PUBLIC-PEM' },
    });
    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as {
      protocol: string;
      settings: Record<string, unknown>;
      streamSettings: {
        network: string;
        security: string;
        masqueSettings: Record<string, unknown>;
      };
    };
    expect(payload.protocol).toBe('masque');
    expect(payload.settings).toMatchObject({ address: '162.159.198.1', port: 443 });
    expect(payload.streamSettings).toMatchObject({ network: 'masque', security: 'tls' });
    expect(payload.streamSettings.masqueSettings.warp).toMatchObject({
      privateKey: 'PRIVATE-PEM',
      publicKey: 'PUBLIC-PEM',
    });
    expect(payload.streamSettings.masqueSettings.user).toBeUndefined();
    expect(payload.streamSettings.masqueSettings.pass).toBeUndefined();
  });
});

describe('OutboundFormModal UDP hop', () => {
  // xray-core 26.9.9 ignores quicParams.udpHop; a client hops only through the udphop
  // mask, so the editor must lift the dead key and keep every mask field on save.
  it('saves a legacy quicParams.udpHop hysteria outbound as a udphop mask', async () => {
    const onConfirm = vi.fn();
    const queryClient = makeTestQueryClient();
    const outbound = {
      protocol: 'hysteria',
      tag: 'hy-out',
      settings: { address: 'hy.example.com', port: 443, version: 2 },
      streamSettings: {
        network: 'hysteria',
        security: 'tls',
        hysteriaSettings: { version: 2, auth: 'a', udpIdleTimeout: 60 },
        tlsSettings: { serverName: 'hy.example.com', alpn: ['h3'] },
        finalmask: {
          udp: [{ type: 'salamander', settings: { password: 'p' } }],
          quicParams: { congestion: 'bbr', udpHop: { ports: '20000-30000', interval: '5-10' } },
        },
      },
    };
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
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as {
      streamSettings: { finalmask: { udp: unknown[]; quicParams?: Record<string, unknown> } };
    };
    expect(payload.streamSettings.finalmask.udp).toEqual([
      { type: 'salamander', settings: { password: 'p' } },
      {
        type: 'udphop',
        settings: { mode: 'intervalRemote', remotePorts: '20000-30000', interval: '5-10' },
      },
    ]);
    expect(payload.streamSettings.finalmask.quicParams?.udpHop).toBeUndefined();
    expect(payload.streamSettings.finalmask.quicParams?.congestion).toBe('bbr');
  });
});

describe('OutboundFormModal finalmask variables', () => {
  function xhttpOutbound(finalmask: Record<string, unknown>) {
    return {
      protocol: 'vless',
      tag: 'masked',
      settings: {
        address: 'example.com',
        port: 443,
        id: 'c9f0c2d0-0000-4000-8000-000000000000',
        encryption: 'none',
      },
      streamSettings: {
        network: 'xhttp',
        security: 'none',
        xhttpSettings: { path: '/', mode: 'auto' },
        finalmask,
      },
    };
  }

  async function saveFinalmask(
    finalmask: Record<string, unknown>,
    edit: () => void = () => {},
  ): Promise<Record<string, unknown>> {
    const onConfirm = vi.fn();
    const queryClient = makeTestQueryClient();
    const tree = (open: boolean) => (
      <QueryClientProvider client={queryClient}>
        <ThemeProvider>
          <OutboundFormModal
            open={open}
            outbound={xhttpOutbound(finalmask)}
            existingTags={[]}
            onClose={() => {}}
            onConfirm={onConfirm}
          />
        </ThemeProvider>
      </QueryClientProvider>
    );
    const { rerender } = render(tree(false));
    rerender(tree(true));
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    edit();
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(onConfirm).toHaveBeenCalledTimes(1);
    return (
      onConfirm.mock.calls[0][0] as { streamSettings: { finalmask: Record<string, unknown> } }
    ).streamSettings.finalmask;
  }

  function typeInto(label: string, value: string) {
    const input = formItemByLabel(label)?.querySelector('input, textarea');
    if (!input) throw new Error(`${label} input not found`);
    fireEvent.change(input, { target: { value } });
  }

  // xray-core 26.6 header-custom variables, error replies and standalone UDP headers, plus
  // the sudoku UDP mask; the same fixture is built by Go's TestGoldenStreamFixturesBuildInXray.
  it('keeps every header-custom variable, sudoku UDP mask and noise reset range on save', async () => {
    const fixture = (await import('./golden/fixtures/finalmask/header-custom-variables.json'))
      .default as Record<string, unknown>;

    expect(await saveFinalmask(structuredClone(fixture))).toEqual(fixture);
  });

  // The core rejects an item carrying two kinds ("exactly one item kind must be set").
  it('drops the bytes of an item switched to reuse a variable', async () => {
    const finalmask = await saveFinalmask(
      {
        udp: [
          {
            type: 'header-custom',
            settings: { client: [{ type: 'array', rand: 4, randRange: '0-255' }], server: [] },
          },
        ],
      },
      () => {
        chooseOptionByLabel('Kind', 'Reuse variable');
        typeInto('Reuse', 'nonce');
      },
    );

    expect(finalmask.udp).toEqual([
      { type: 'header-custom', settings: { client: [{ reuse: 'nonce' }], server: [] } },
    ]);
  });

  // A string transform fails the whole core config, so half-typed JSON must never be saved.
  it.each([
    ['{"op": "be16", "args": [{"u64": 7}]}', [{ transform: { op: 'be16', args: [{ u64: 7 }] } }]],
    ['{"op": "be16"', [{}]],
  ])('saves the typed transform %s only once it parses', async (typed, client) => {
    const finalmask = await saveFinalmask(
      {
        udp: [
          { type: 'header-custom', settings: { client: [{ type: 'array', rand: 4 }], server: [] } },
        ],
      },
      () => {
        chooseOptionByLabel('Kind', 'Transform');
        typeInto('Transform', typed);
      },
    );

    expect(finalmask.udp).toEqual([{ type: 'header-custom', settings: { client, server: [] } }]);
  });

  // xray-core 26.10.17 gives noise a Lua `script` and xdns a DoH resolver with its own
  // worker count, TLS and QUIC settings; the mask editor only keeps keys it registers.
  it('keeps a noise script and the DoH settings of an xdns resolver on save', async () => {
    const fixture = {
      tcp: [],
      udp: [
        { type: 'noise', settings: { reset: 0, script: 'noise.lua' } },
        {
          type: 'xdns',
          settings: {
            domains: [{ names: ['t.example.com'] }],
            resolvers: [
              {
                addrs: ['https://dns.example.com/dns-query'],
                worker: 8,
                tlsConfig: { serverName: 'dns.example.com', fingerprint: 'chrome' },
                quicConfig: { congestion: 'bbr', maxIdleTimeout: 30 },
              },
            ],
          },
        },
      ],
    };

    expect(await saveFinalmask(structuredClone(fixture))).toEqual(fixture);
  });

  it('saves a noise reset typed as a range', async () => {
    const finalmask = await saveFinalmask(
      { udp: [{ type: 'noise', settings: { reset: 0, noise: [] } }] },
      () => typeInto('Reset', '60-120'),
    );

    expect(finalmask.udp).toEqual([{ type: 'noise', settings: { reset: '60-120', noise: [] } }]);
  });
});

it.each(['wireguard', 'amneziawg'])(
  'removes the allowed IP row that was clicked in a %s peer',
  async (protocol) => {
    const allowedIPs = ['10.1.0.0/16', '10.2.0.0/16', '10.3.0.0/16'];
    const peer = { publicKey: 'BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB=', allowedIPs };
    renderModal({ tag: 'wg', protocol, settings: { address: ['10.2.0.2/32'], peers: [peer] } });
    const rows = () => screen.getAllByLabelText<HTMLInputElement>('Allowed IPs');
    fireEvent.change(rows()[1], { target: { value: '' } });
    const row = rows()[1].closest<HTMLElement>('.ant-space-compact')!;
    fireEvent.click(within(row).getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(rows()).toHaveLength(2));
    expect(rows().map((input) => input.value)).toEqual(['10.1.0.0/16', '10.3.0.0/16']);
  },
);

describe('OutboundFormModal JSON tab', () => {
  const WIREGUARD_WITHOUT_TAG = {
    protocol: 'wireguard',
    settings: {
      secretKey: 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=',
      address: ['10.2.0.2/32'],
      peers: [
        {
          publicKey: 'BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB=',
          allowedIPs: ['0.0.0.0/0'],
          endpoint: '1.2.3.4:51820',
        },
      ],
    },
  };

  async function flushMicrotasks() {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
  }

  function openModal(
    outbound: Record<string, unknown> | null = null,
    onConfirm = vi.fn(),
    extraProps: { openvpnEnabled?: boolean } = {},
  ) {
    const utils = renderWithProviders(
      <OutboundFormModal
        open
        outbound={outbound}
        existingTags={[]}
        onClose={() => {}}
        onConfirm={onConfirm}
        {...extraProps}
      />,
    );
    return { ...utils, onConfirm };
  }

  function clickTab(name: string) {
    fireEvent.click(screen.getByRole('tab', { name }));
  }

  function getJsonEditorView(): EditorView {
    const root = document.querySelector<HTMLElement>('.cm-editor');
    if (!root) throw new Error('CodeMirror editor not mounted');
    const view = EditorView.findFromDOM(root);
    if (!view) throw new Error('CodeMirror view missing');
    return view;
  }

  async function replaceJsonEditor(nextText: string) {
    const view = getJsonEditorView();
    await act(async () => {
      view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: nextText } });
    });
    await flushMicrotasks();
  }

  async function clickSubmit() {
    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });
    await flushMicrotasks();
  }

  it('keeps unsupported JSON for repair and accepts mixed-case protocols', async () => {
    const { onConfirm } = openModal({ tag: 'keep', protocol: 'freedom' });
    clickTab('JSON');
    await flushMicrotasks();
    const invalid = JSON.stringify({ protocol: 'naive', tag: 'bad' });
    await replaceJsonEditor(invalid);
    await clickSubmit();
    expect(onConfirm).not.toHaveBeenCalled();
    clickTab('Basics');
    expect(screen.getByRole('tab', { name: 'JSON' }).getAttribute('aria-selected')).toBe('true');
    expect(getJsonEditorView().state.doc.toString()).toBe(invalid);
    await replaceJsonEditor(JSON.stringify({ protocol: 'Freedom' }));
    await clickSubmit();
    expect(onConfirm).toHaveBeenCalledWith(
      expect.objectContaining({ protocol: 'freedom', tag: 'keep' }),
    );
  });

  it.each([{ listenPort: -1 }, { s4: 33 }])(
    'blocks invalid AWG JSON %j until repaired',
    async (settings) => {
      const { onConfirm } = openModal();
      clickTab('JSON');
      await flushMicrotasks();
      const row = { tag: 'awg', protocol: 'amneziawg', settings };
      const invalid = JSON.stringify(row);
      await replaceJsonEditor(invalid);
      await clickSubmit();
      expect(onConfirm).not.toHaveBeenCalled();
      expect(getJsonEditorView().state.doc.toString()).toBe(invalid);
      expect(document.querySelector('.ant-message-error')?.textContent).toContain(
        Object.keys(settings)[0],
      );
      await replaceJsonEditor(JSON.stringify({ ...row, settings: { listenPort: 51820, s4: 32 } }));
      await clickSubmit();
      expect(onConfirm.mock.calls[0][0]).toMatchObject({
        protocol: 'amneziawg',
        settings: { listenPort: 51820, s4: 32 },
      });
    },
  );

  it('treats cleared optional AWG port and MTU as unset in Basics', async () => {
    const { onConfirm } = openModal({
      tag: 'awg',
      protocol: 'amneziawg',
      settings: { listenPort: 51820, mtu: 1380, address: ['10.0.0.2/32'] },
    });
    for (const value of ['51820', '1380']) {
      const input = screen.getByDisplayValue(value);
      fireEvent.change(input, { target: { value: '' } });
      fireEvent.blur(input);
    }
    await clickSubmit();
    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0].settings.listenPort).toBeUndefined();
    expect(onConfirm.mock.calls[0][0].settings.mtu).toBeUndefined();
  });

  it('keeps an invalid saved AWG port visible across tabs and allows repair in Basics', async () => {
    const { onConfirm } = openModal({
      tag: 'legacy',
      protocol: 'amneziawg',
      settings: { listenPort: -1, address: ['10.0.0.2/32'] },
    });
    const port = () => screen.getByLabelText('Listen Port (optional)') as HTMLInputElement;
    expect(port().value).toBe('-1');
    await clickSubmit();
    expect(onConfirm).not.toHaveBeenCalled();
    clickTab('JSON');
    await flushMicrotasks();
    expect(JSON.parse(getJsonEditorView().state.doc.toString()).settings.listenPort).toBe(-1);
    clickTab('Basics');
    fireEvent.change(port(), { target: { value: '0' } });
    await clickSubmit();
    expect(onConfirm).toHaveBeenCalledTimes(1);
    const saved = onConfirm.mock.calls[0][0];
    expect(saved.protocol).toBe('amneziawg');
    expect(saved.settings.listenPort).toBeUndefined();
    expect(saved.settings.mtu).toBeUndefined();
  });

  it('includes an empty "tag" key first when opening the JSON tab in add mode', async () => {
    openModal();
    clickTab('JSON');
    await flushMicrotasks();

    const raw = getJsonEditorView().state.doc.toString();
    const parsed = JSON.parse(raw) as Record<string, unknown>;
    expect(parsed.tag).toBe('');
    expect(Object.keys(parsed)[0]).toBe('tag');
  });

  it('preserves a Basic-tab tag when pasting JSON without a "tag" key', async () => {
    const { onConfirm } = openModal();
    fireEvent.change(screen.getByLabelText('Tag'), { target: { value: 'proton-jp' } });

    clickTab('JSON');
    await flushMicrotasks();
    await replaceJsonEditor(JSON.stringify(WIREGUARD_WITHOUT_TAG, null, 2));
    await clickSubmit();

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0]).toMatchObject({
      tag: 'proton-jp',
      ...WIREGUARD_WITHOUT_TAG,
    });
  });

  it('preserves the Basics tag when switching back from JSON with an omitted "tag" key', async () => {
    openModal();
    fireEvent.change(screen.getByLabelText('Tag'), { target: { value: 'proton-jp' } });

    clickTab('JSON');
    await flushMicrotasks();
    await replaceJsonEditor(JSON.stringify(WIREGUARD_WITHOUT_TAG, null, 2));

    clickTab('Basics');
    await flushMicrotasks();

    expect(screen.getByRole('tab', { name: 'Basics' }).getAttribute('aria-selected')).toBe('true');
    expect((screen.getByLabelText('Tag') as HTMLInputElement).value).toBe('proton-jp');
    expect((screen.getByLabelText('Endpoint') as HTMLInputElement).value).toBe('1.2.3.4:51820');
  });

  it('preserves the existing tag in edit mode when pasting JSON without a "tag" key', async () => {
    const { onConfirm } = openModal({ tag: 'existing-wg', protocol: 'freedom', settings: {} });

    clickTab('JSON');
    await flushMicrotasks();
    await replaceJsonEditor(JSON.stringify(WIREGUARD_WITHOUT_TAG, null, 2));
    await clickSubmit();

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0]).toMatchObject({
      tag: 'existing-wg',
      ...WIREGUARD_WITHOUT_TAG,
    });
  });

  it('switches back to Basics and marks Tag required when submitting empty tag from JSON tab', async () => {
    const { onConfirm } = openModal();
    clickTab('JSON');
    await flushMicrotasks();
    await replaceJsonEditor(JSON.stringify({ tag: '', ...WIREGUARD_WITHOUT_TAG }, null, 2));

    await clickSubmit();

    expect(onConfirm).not.toHaveBeenCalled();
    expect(screen.getByRole('tab', { name: 'Basics' }).getAttribute('aria-selected')).toBe('true');
    const tagItem = formItemByLabel('Tag');
    expect(tagItem?.className).toContain('ant-form-item-has-error');
    expect(tagItem?.textContent).toContain('Tag is required');

    // Settings pasted in JSON remain intact so entering Tag in Basics completes creation.
    fireEvent.change(screen.getByLabelText('Tag'), { target: { value: 'proton-jp' } });
    await clickSubmit();

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0]).toMatchObject({
      tag: 'proton-jp',
      ...WIREGUARD_WITHOUT_TAG,
    });
  });

  it('respects an explicit empty "tag": "" in JSON instead of keeping an earlier Basic-tab tag', async () => {
    const { onConfirm } = openModal();
    fireEvent.change(screen.getByLabelText('Tag'), { target: { value: 'old-tag' } });

    clickTab('JSON');
    await flushMicrotasks();
    await replaceJsonEditor(
      JSON.stringify({ tag: '', protocol: 'freedom', settings: {} }, null, 2),
    );
    await clickSubmit();

    expect(onConfirm).not.toHaveBeenCalled();
    expect(screen.getByRole('tab', { name: 'Basics' }).getAttribute('aria-selected')).toBe('true');
    expect(formItemByLabel('Tag')?.className).toContain('ant-form-item-has-error');
  });

  it('does not overwrite an existing Basics tag when a JSON submit fails reserved-tag validation', async () => {
    const { onConfirm } = openModal();
    fireEvent.change(screen.getByLabelText('Tag'), { target: { value: 'proton-jp' } });

    clickTab('JSON');
    await flushMicrotasks();
    await replaceJsonEditor(JSON.stringify({ tag: '_bl_bad', ...WIREGUARD_WITHOUT_TAG }, null, 2));
    await clickSubmit();
    expect(onConfirm).not.toHaveBeenCalled();

    await replaceJsonEditor(JSON.stringify(WIREGUARD_WITHOUT_TAG, null, 2));
    await clickSubmit();

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0]).toMatchObject({
      tag: 'proton-jp',
      ...WIREGUARD_WITHOUT_TAG,
    });
  });

  it('preserves existing OpenVPN form state when cancelling protocol replacement from JSON', async () => {
    const openvpnOutbound = {
      tag: 'vpn',
      protocol: 'openvpn',
      settings: { profile: 'client\ndev tun\n', username: 'u', password: 'p' },
    };
    const { onConfirm } = openModal(openvpnOutbound, vi.fn(), { openvpnEnabled: true });

    clickTab('JSON');
    await flushMicrotasks();
    await replaceJsonEditor(
      JSON.stringify({ tag: 'temp-tag', protocol: 'freedom', settings: {} }, null, 2),
    );
    await clickSubmit();

    const titles = await screen.findAllByText('Replace this OpenVPN profile and its credentials?');
    expect(titles.length).toBeGreaterThan(0);
    const cancelBtn = document.querySelector('.ant-modal-confirm-btns .ant-btn-default');
    expect(cancelBtn).not.toBeNull();
    await act(async () => {
      fireEvent.click(cancelBtn!);
    });
    await flushMicrotasks();
    expect(onConfirm).not.toHaveBeenCalled();

    // Reparsing an omitted-"tag" OpenVPN JSON proves the earlier tag ('vpn') was never overwritten.
    await replaceJsonEditor(
      JSON.stringify({ protocol: 'openvpn', settings: openvpnOutbound.settings }, null, 2),
    );
    await clickSubmit();

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0]).toMatchObject({
      tag: 'vpn',
      protocol: 'openvpn',
      settings: expect.objectContaining(openvpnOutbound.settings),
    });
  });
});
