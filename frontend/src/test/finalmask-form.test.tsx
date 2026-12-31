import { describe, expect, it, vi } from 'vitest';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';

import { FinalMaskField } from '@/lib/xray/forms/fields';
import { FinalMaskStreamSettingsSchema } from '@/schemas/protocols/stream/finalmask';

import { chooseSelectOption, listSelectOptions, renderWithProviders } from './test-utils';

type Target = { protocol: string; network: string; side?: 'server' | 'client' };

// What a save would write after the form was only opened: the form drops a key it has no field for.
async function savedAfterOpening(target: Target, value: Record<string, unknown>) {
  const onChange = vi.fn();
  const view = renderWithProviders(
    <FinalMaskField {...target} value={value as never} onChange={onChange} />,
  );
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 50));
  });
  view.unmount();
  return JSON.parse(JSON.stringify(onChange.mock.lastCall?.[0] ?? value));
}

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

describe('FinalMaskForm header-custom groups', () => {
  it('removes one item of a TCP group and keeps the others', async () => {
    const onChange = vi.fn();
    const items = ['aa', 'bb', 'cc'].map((packet) => ({ type: 'hex', packet, delay: '0' }));
    renderWithProviders(
      <FinalMaskField
        network="tcp"
        protocol="vless"
        value={{ tcp: [{ type: 'header-custom', settings: { clients: [items] } }], udp: [] }}
        onChange={onChange}
      />,
    );

    const second = screen.getByText('Item 2');
    fireEvent.click(within(second).getByRole('button', { name: 'Remove' }));
    await waitFor(() => {
      const [group] = onChange.mock.lastCall?.[0].tcp[0].settings.clients ?? [];
      expect(group?.map((item: { packet: string }) => item.packet)).toEqual(['aa', 'cc']);
    });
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
      'Auto',
      'Reno',
      'BBR',
      'Force Brutal',
    ]);
    xhttp.unmount();

    renderWithProviders(<FinalMaskField network="hysteria" protocol="hysteria" value={value} />);
    expect(listSelectOptions('finalmask_quicParams_congestion')).toContain('Brutal');
  });

  // Without a congestion name Hysteria negotiates the rate and falls back to BBR, so all of
  // these reach the connection (hysteria/hub.go, dialer.go).
  it.each([
    { brutalUp: '10 mbps', brutalDown: '20 mbps', bbrProfile: 'aggressive', maxIdleTimeout: 30 },
    { congestion: 'brutal', brutalUp: '10 mbps', bbrProfile: 'aggressive' },
    { congestion: 'bbr', brutalDown: '20 mbps', bbrProfile: 'aggressive' },
  ])('keeps what Hysteria reads from %j', async (quicParams) => {
    const target = { protocol: 'hysteria', network: 'hysteria', side: 'server' as const };
    const saved = await savedAfterOpening(target, { tcp: [], udp: [], quicParams });
    expect(FinalMaskStreamSettingsSchema.parse(saved).quicParams).toEqual(quicParams);
  });

  it('starts new QUIC params on BBR and clears the name for Auto', async () => {
    const onChange = vi.fn();
    renderWithProviders(
      <FinalMaskField
        network="hysteria"
        protocol="hysteria"
        value={{ tcp: [], udp: [] }}
        onChange={onChange}
      />,
    );
    fireEvent.click(screen.getByLabelText('QUIC Params'));
    await waitFor(() =>
      expect(onChange.mock.lastCall?.[0].quicParams).toMatchObject({ congestion: 'bbr' }),
    );
    chooseSelectOption('finalmask_quicParams_congestion', 'Auto');
    await waitFor(() => expect(onChange.mock.lastCall?.[0].quicParams.congestion).toBeUndefined());
  });
});

// Each pair ran end to end on core 26.12.22, both ends masked.
describe('FinalMaskForm carriers', () => {
  const noise = { type: 'noise', settings: { reset: '1', noise: [{ rand: '1-3', delay: '1' }] } };
  const value = { tcp: [], udp: [noise], quicParams: { congestion: 'reno', maxIdleTimeout: 30 } };

  it.each([
    { protocol: 'vless', network: 'xhttp', side: 'server' as const },
    { protocol: 'vless', network: 'xdrive', side: 'server' as const },
    { protocol: 'vless', network: 'xdrive', side: 'client' as const },
    { protocol: 'masque', network: 'masque', side: 'server' as const },
    { protocol: 'masque', network: 'masque', side: 'client' as const },
  ])('keeps and edits UDP masks and QUIC params on $protocol $network ($side)', async (target) => {
    expect(await savedAfterOpening(target, value)).toEqual(value);
    renderWithProviders(<FinalMaskField {...target} value={value as never} />);
    expect(screen.getByLabelText<HTMLInputElement>('Max Idle Timeout (s)').value).toBe('30');
    expect(listSelectOptions('finalmask_udp_0_type')).toContain('Noise');
  });

  // The core reads the older names while the current one is empty, and a mask type in any case.
  it.each([
    [
      'sudoku',
      { password: 'p', custom_table: 'a', custom_tables: ['b'], padding_min: 3, padding_max: 9 },
      { password: 'p', customTable: 'a', customTables: ['b'], paddingMin: 3, paddingMax: 9 },
    ],
    [
      'sudoku',
      { customTable: 'new', custom_table: 'old', paddingMin: 0, padding_min: 3 },
      { customTable: 'new', paddingMin: 3 },
    ],
    ['Salamander', { password: 'p', packetSize: 800 }, { password: 'p', packetSize: '800-800' }],
  ])('keeps what the core reads from a %s mask with %j', async (type, settings, kept) => {
    const target = { protocol: 'vless', network: 'kcp', side: 'server' as const };
    const { udp } = await savedAfterOpening(target, { tcp: [], udp: [{ type, settings }] });
    expect(udp).toEqual([{ type: type.toLowerCase(), settings: kept }]);
  });

  it.each([
    [
      { length: 100, delay: 5 },
      { lengths: ['100'], delays: ['5'] },
    ],
    [{ lengths: [], length: '10-20' }, { lengths: ['10-20'] }],
  ])('keeps the sizes of a fragment mask with %j', async (sizes, kept) => {
    const target = { protocol: 'vless', network: 'tcp', side: 'client' as const };
    const value = { tcp: [{ type: 'Fragment', settings: { packets: 'tlshello', ...sizes } }] };
    const { tcp } = await savedAfterOpening(target, value);
    expect(tcp[0].type).toBe('fragment');
    expect(tcp[0].settings).toMatchObject(kept);
    expect(tcp[0].settings).not.toHaveProperty('length');
  });

  it('keeps the UDP masks of a Shadowsocks server, which listens for UDP beside TCP', async () => {
    const udp = [{ type: 'salamander', settings: { password: 'secret' } }];
    const target = { protocol: 'shadowsocks', network: 'tcp', side: 'server' as const };
    expect((await savedAfterOpening(target, { tcp: [], udp })).udp).toEqual(udp);
  });

  // The core refuses every other mask towards Google Drive, and brutal on any XDRIVE over h3.
  it('offers XDRIVE only what its storage service can answer', () => {
    renderWithProviders(
      <FinalMaskField network="xdrive" protocol="vless" value={value as never} />,
    );
    expect(listSelectOptions('finalmask_udp_0_type')).toEqual(['Noise']);
    expect(listSelectOptions('finalmask_quicParams_congestion')).toEqual(['Auto', 'Reno', 'BBR']);
  });

  // Freedom has no transport; the network is whatever the protocol before it left in the form.
  it('offers Freedom its own masks after a switch from XDRIVE', () => {
    renderWithProviders(
      <FinalMaskField network="xdrive" protocol="freedom" value={value as never} />,
    );
    expect(listSelectOptions('finalmask_udp_0_type')).toContain('TURN relay');
  });

  it('offers Hysteria the masks that carry QUIC, realm among them', () => {
    renderWithProviders(
      <FinalMaskField
        network="hysteria"
        protocol="hysteria"
        side="server"
        value={{ tcp: [], udp: [{ type: 'realm', settings: { url: 'realm://t@a.test/r' } }] }}
      />,
    );
    const offered = listSelectOptions('finalmask_udp_0_type');
    expect(offered).toEqual([
      'Salamander',
      'mKCP Legacy',
      'Realm',
      'Header Custom',
      'Noise',
      'Sudoku',
      'Filter (source IPs)',
    ]);
    // hysteria2:// and Clash carry Salamander and nothing else.
    expect(screen.getByText(/only a JSON subscription carries it/)).toBeTruthy();
  });

  // The core reads bytes for the type "array", which is also what an absent type means.
  it.each([{ type: 'array' }, {}])('keeps a noise packet given as bytes (%j)', async (type) => {
    const udp = [{ type: 'noise', settings: { reset: '1', noise: [{ ...type, packet: [1, 2] }] } }];
    const target = { protocol: 'vless', network: 'xhttp', side: 'client' as const };
    expect((await savedAfterOpening(target, { tcp: [], udp })).udp).toEqual(udp);
  });

  // At the default 1350 the DNS answers overflow and a transfer stalls; at 900 it completes.
  it('asks for a smaller mKCP MTU when xDNS is picked', () => {
    const onKcpMtu = vi.fn();
    renderWithProviders(
      <FinalMaskField
        network="kcp"
        protocol="vless"
        value={{ tcp: [], udp: [{ type: 'sudoku', settings: {} }] }}
        onKcpMtu={onKcpMtu}
      />,
    );
    chooseSelectOption('finalmask_udp_0_type', 'xDNS');
    expect(onKcpMtu).toHaveBeenCalledExactlyOnceWith(900);
  });
});

describe('FinalMaskForm realm mask', () => {
  // The core reads tlsSettings here; without the pin a self-signed realm server stops verifying.
  it('keeps every TLS key while the server name is edited', async () => {
    const tlsConfig = {
      serverName: 'a.test',
      pinnedPeerCertSha256: 'ab'.repeat(32),
      verifyPeerCertByName: 'b.test',
      minVersion: '1.3',
      certificates: [{ usage: 'verify', certificateFile: '/ca.pem' }],
    };
    const onChange = vi.fn();
    renderWithProviders(
      <FinalMaskField
        network="kcp"
        protocol="vless"
        value={{
          tcp: [],
          udp: [{ type: 'realm', settings: { url: 'realm://t@a.test/r', tlsConfig } }],
        }}
        onChange={onChange}
      />,
    );
    fireEvent.change(screen.getByLabelText('Server Name'), { target: { value: 'c.test' } });
    await waitFor(() =>
      expect(onChange.mock.lastCall?.[0].udp[0].settings.tlsConfig).toEqual({
        ...tlsConfig,
        serverName: 'c.test',
      }),
    );
  });
});

describe('FinalMaskForm fragment packets', () => {
  // ParseRangeString takes one number; the core then refuses a range that starts at 0.
  it.each([
    ['1', true],
    ['1-3', true],
    ['0-3', false],
  ])('answers %s with %s, like the core', async (packets, accepted) => {
    renderWithProviders(
      <FinalMaskField
        network="tcp"
        protocol="vless"
        value={{ tcp: [{ type: 'fragment', settings: { packets: '', lengths: ['1'] } }], udp: [] }}
      />,
    );
    const enter = (value: string) =>
      fireEvent.change(screen.getByLabelText('Packets'), { target: { value } });
    const errors = () => screen.queryAllByText(/Use "tlshello" or/);
    enter(accepted ? 'x' : '1');
    await waitFor(() => expect(errors()).toHaveLength(accepted ? 1 : 0));
    enter(packets);
    await waitFor(() => expect(errors()).toHaveLength(accepted ? 0 : 1));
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
