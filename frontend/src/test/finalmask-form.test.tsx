import { describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import { FinalMaskField } from '@/lib/xray/forms/fields';

import { chooseSelectOption, listSelectOptions, renderWithProviders } from './test-utils';

describe('FinalMaskForm item types', () => {
  // Only the noise mask parses tag expressions; header-custom items go through the
  // core's PraseByteSlice, which refuses "exp" and fails the whole config load.
  it('offers the exp type to noise items only', () => {
    renderWithProviders(
      <FinalMaskField
        network="kcp"
        protocol="vless"
        value={{
          tcp: [],
          udp: [
            { type: 'noise', settings: { noise: [{ type: 'array', rand: '1-8', delay: '1-2' }] } },
            { type: 'header-custom', settings: { client: [{ type: 'array', rand: 1 }] } },
          ],
        }}
      />,
    );

    // An opened dropdown stays in the DOM, so read header-custom's before noise's.
    expect(listSelectOptions('finalmask_udp_1_settings_client_0_type')).not.toContain('Expression');
    expect(listSelectOptions('finalmask_udp_0_settings_noise_0_type')).toContain('Expression');
  });
});

describe('FinalMaskForm filter mask', () => {
  // xray-core 26.10.21's filter screens a listener's source IPs and is a no-op on a dialer, so
  // only the inbound editor offers it; an older client core refuses the unknown type.
  it('offers filter on the server side only', () => {
    const value = { tcp: [{ type: 'fragment' as const, settings: {} }], udp: [] };
    const client = renderWithProviders(
      <FinalMaskField network="tcp" protocol="vless" side="client" value={value} />,
    );
    expect(listSelectOptions('finalmask_tcp_0_type')).not.toContain('Filter (source IPs)');
    client.unmount();

    renderWithProviders(
      <FinalMaskField network="tcp" protocol="vless" side="server" value={value} />,
    );
    expect(listSelectOptions('finalmask_tcp_0_type')).toContain('Filter (source IPs)');
  });
});

describe('FinalMaskForm xmc mask', () => {
  // The player whitelist acts on the listener, and a client must not be asked for one.
  it('asks for allowed players on the server side only', () => {
    const value = {
      tcp: [{ type: 'xmc' as const, settings: { yggdrasil: { api: 'https://skin.test' } } }],
      udp: [],
    };
    const client = renderWithProviders(
      <FinalMaskField network="tcp" protocol="vless" side="client" value={value} />,
    );
    expect(screen.getByText('Yggdrasil API')).toBeTruthy();
    expect(screen.queryByText('Allowed Players')).toBeNull();
    client.unmount();

    renderWithProviders(
      <FinalMaskField network="tcp" protocol="vless" side="server" value={value} />,
    );
    expect(screen.getByText('Allowed Players')).toBeTruthy();
  });

  it('drops the padding schedule and says so when padding is turned off', async () => {
    const onChange = vi.fn();
    renderWithProviders(
      <FinalMaskField
        network="tcp"
        protocol="vless"
        value={{
          tcp: [
            {
              type: 'xmc',
              settings: {
                yggdrasil: { api: 'https://skin.test' },
                paddings: [{ direction: 'c2s', length: '44' }],
              },
            },
          ],
          udp: [],
        }}
        onChange={onChange}
      />,
    );

    chooseSelectOption(screen.getByLabelText('Startup Padding').id, 'Off');

    await waitFor(() => {
      const settings = onChange.mock.lastCall?.[0].tcp[0].settings;
      expect(JSON.parse(JSON.stringify(settings))).toEqual({
        yggdrasil: { api: 'https://skin.test' },
        noPadding: true,
      });
    });
  });
});

describe('FinalMaskForm QUIC congestion', () => {
  // xray-core 26.12.22 (#7564) refuses the whole config when XHTTP names "brutal".
  it('offers Brutal to Hysteria and not to XHTTP', () => {
    const value = { tcp: [], udp: [], quicParams: { congestion: 'bbr' as const } };
    const xhttp = renderWithProviders(
      <FinalMaskField network="xhttp" protocol="vless" value={value} />,
    );
    expect(listSelectOptions('finalmask_quicParams_congestion')).toEqual([
      'Reno',
      'BBR',
      'Force Brutal',
    ]);
    xhttp.unmount();

    renderWithProviders(<FinalMaskField network="hysteria" protocol="hysteria" value={value} />);
    expect(listSelectOptions('finalmask_quicParams_congestion')).toContain('Brutal');
  });
});

describe('FinalMaskForm xdns alphabet', () => {
  // xray-core 26.12.22 (#7457) refuses anything but 32 different characters, ignoring case.
  it('flags a repeated character and keeps a valid alphabet', async () => {
    const onChange = vi.fn();
    const alphabet = 'Zyxwvutsrqponmlkjihgfedcba765432';
    renderWithProviders(
      <FinalMaskField
        network="kcp"
        protocol="vless"
        value={{
          tcp: [],
          udp: [{ type: 'xdns', settings: { domains: [{ names: ['t.test'], alphabet }] } }],
        }}
        onChange={onChange}
      />,
    );
    const input = screen.getByLabelText('Alphabet');

    fireEvent.change(input, { target: { value: `z${alphabet.slice(0, 31)}` } });
    expect(await screen.findByText('Use 32 different letters or digits')).toBeTruthy();

    fireEvent.change(input, { target: { value: alphabet } });
    await waitFor(() =>
      expect(screen.queryByText('Use 32 different letters or digits')).toBeNull(),
    );
    fireEvent.change(screen.getByLabelText('Length Limit'), { target: { value: '100' } });
    await waitFor(() =>
      expect(onChange.mock.lastCall?.[0].udp[0].settings.domains[0]).toMatchObject({
        alphabet,
        lenLimit: 100,
      }),
    );
  });
});

describe('FinalMaskForm turn mask', () => {
  // A listener refuses it ("turn: client only"), which stops Xray, so only dialers may pick it.
  it('offers turn on the client side only', () => {
    const value = { tcp: [], udp: [{ type: 'noise' as const, settings: {} }] };
    const server = renderWithProviders(
      <FinalMaskField network="kcp" protocol="vless" side="server" value={value} />,
    );
    expect(listSelectOptions('finalmask_udp_0_type')).not.toContain('TURN relay');
    server.unmount();

    renderWithProviders(
      <FinalMaskField network="kcp" protocol="vless" side="client" value={value} />,
    );
    expect(listSelectOptions('finalmask_udp_0_type')).toContain('TURN relay');
  });
});

describe('FinalMaskForm salamander password', () => {
  // xray-core loads a salamander password under 4 bytes and refuses it only when the socket
  // opens: on an inbound that stops Xray. It counts bytes, so "a€" (4 bytes) is long enough.
  it('flags a password under 4 bytes and accepts a 4-byte one', async () => {
    renderWithProviders(
      <FinalMaskField
        network="hysteria"
        protocol="hysteria"
        value={{ tcp: [], udp: [{ type: 'salamander', settings: { password: 'long-enough' } }] }}
      />,
    );
    const input = document.getElementById('finalmask_udp_0_settings_password') as HTMLInputElement;

    fireEvent.change(input, { target: { value: 'abc' } });
    expect(await screen.findByText(/at least 4 bytes/)).toBeTruthy();

    fireEvent.change(input, { target: { value: 'a€' } });
    await waitFor(() => expect(screen.queryByText(/at least 4 bytes/)).toBeNull());
  });
});

describe('FinalMaskForm fragment lengths', () => {
  // xray-core refuses only a fragment whose LAST lengths entry has a 0 minimum; an
  // earlier 0 is a zero-byte segment that PattN's tlshello-0-len preset relies on.
  function renderLengths(lengths: string[]) {
    renderWithProviders(
      <FinalMaskField
        network="tcp"
        protocol="vless"
        value={{ tcp: [{ type: 'fragment', settings: { packets: 'tlshello', lengths } }], udp: [] }}
      />,
    );
    return (idx: number) =>
      document.getElementById(`finalmask_tcp_0_settings_lengths_${idx}`) as HTMLInputElement;
  }

  it('accepts 0 in an entry before the last', async () => {
    const lengthInput = renderLengths(['5', '104', '1']);
    fireEvent.change(lengthInput(0), { target: { value: '0' } });
    // The blank last entry's error proves validation ran before the assertion.
    fireEvent.change(lengthInput(2), { target: { value: '' } });
    expect(await screen.findByText(/Length is required/)).toBeTruthy();
    expect(screen.queryByText(/greater than 0/)).toBeNull();
  });

  it('rejects 0 in the last entry', async () => {
    const lengthInput = renderLengths(['0', '104', '1']);
    fireEvent.change(lengthInput(2), { target: { value: '0' } });
    expect(await screen.findByText(/greater than 0/)).toBeTruthy();
  });
});

describe('FinalMaskForm TCP mask presets', () => {
  // PattN's tlshello presets are two chained fragments, so a pick replaces the TCP list.
  it('replaces the client TCP masks with the picked preset', async () => {
    const changes: unknown[] = [];
    renderWithProviders(
      <FinalMaskField
        network="tcp"
        protocol="vless"
        value={{ tcp: [{ type: 'sudoku', settings: {} }], udp: [] }}
        onChange={(next) => changes.push(next)}
      />,
    );
    const presets = screen.getByRole('combobox', { name: 'Presets' });
    chooseSelectOption(presets.id, 'tlshello-0-len');

    await waitFor(() =>
      expect((changes.at(-1) as { tcp?: unknown } | undefined)?.tcp).toEqual([
        {
          type: 'fragment',
          settings: {
            packets: 'tlshello',
            lengths: ['0', '104', '1'],
            delays: ['0'],
            maxSplit: '0',
          },
        },
        {
          type: 'fragment',
          settings: { packets: '1-1', lengths: ['114', '1'], delays: ['1'], maxSplit: '11' },
        },
      ]),
    );
  });

  it('offers no presets on the server side', () => {
    renderWithProviders(
      <FinalMaskField network="tcp" protocol="vless" side="server" value={{ tcp: [], udp: [] }} />,
    );
    expect(screen.queryByRole('combobox', { name: 'Presets' })).toBeNull();
  });
});
