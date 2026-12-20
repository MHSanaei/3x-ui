import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, renderHook, screen, waitFor } from '@testing-library/react';

import { useInboundFallbacks } from '@/pages/inbounds/form/useInboundFallbacks';
import SystemHistoryModal from '@/pages/index/SystemHistoryModal';
import DnsServerModal from '@/pages/xray/dns/DnsServerModal';
import OutboundFormModal from '@/pages/xray/outbounds/OutboundFormModal';
import RuleFormModal from '@/pages/xray/routing/RuleFormModal';
import type { Status } from '@/models/status';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

vi.mock('@/components/viz', () => ({
  Sparkline: ({ data }: { data: number[] }) => (
    <div data-testid="mock-sparkline">{JSON.stringify(data)}</div>
  ),
}));

afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe('audit hardening components — #22 DnsServerModal Xray schemes & special addresses', () => {
  it.each(['localhost', 'fakedns'])(
    'hides port field and omits port on wire for %s objects',
    async (address) => {
      const onConfirm = vi.fn();
      renderWithProviders(
        <DnsServerModal
          open
          server={{ address, domains: ['geosite:cn'], timeoutMs: 4000 }}
          isEdit
          onClose={() => {}}
          onConfirm={onConfirm}
        />,
      );

      expect(screen.queryByLabelText('Port')).toBeNull();
      const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
      await act(async () => {
        fireEvent.click(ok);
      });
      expect(onConfirm).toHaveBeenCalledTimes(1);
      const saved = onConfirm.mock.calls[0]![0] as Record<string, unknown>;
      expect(saved.address).toBe(address);
      expect(saved).not.toHaveProperty('port');
    },
  );

  it.each(['quic+local://dns.adguard.com', 'https+local://dns.google/dns-query'])(
    'hides port field and collapses %s to a plain string even after editing a custom-port server',
    async (encryptedAddr) => {
      const onConfirm = vi.fn();
      renderWithProviders(
        <DnsServerModal
          open
          server={{ address: '8.8.8.8', port: 5353, timeoutMs: 4000 }}
          isEdit
          onClose={() => {}}
          onConfirm={onConfirm}
        />,
      );

      expect(screen.getByLabelText('Port')).toBeTruthy();
      fireEvent.change(screen.getByLabelText('Address'), { target: { value: encryptedAddr } });
      expect(screen.queryByLabelText('Port')).toBeNull();

      const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
      await act(async () => {
        fireEvent.click(ok);
      });
      expect(onConfirm).toHaveBeenCalledWith(encryptedAddr);
    },
  );
});

describe('audit hardening components — #35.1 OutboundFormModal unknown protocol guard', () => {
  it('rejects an imported outbound with an unsupported protocol instead of resetting to empty vless', async () => {
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(
      new Msg(true, '', {
        protocol: 'naive',
        tag: 'bad-naive',
        settings: {},
      }),
    );

    renderWithProviders(
      <OutboundFormModal
        open
        outbound={{ protocol: 'freedom', tag: 'keep-me', settings: {} }}
        existingTags={[]}
        onClose={() => {}}
        onConfirm={() => {}}
      />,
    );

    fireEvent.click(screen.getByRole('tab', { name: 'JSON' }));
    fireEvent.change(screen.getByLabelText('Link'), {
      target: { value: 'naive+https://user:pass@example.com:443#bad' },
    });
    fireEvent.click(screen.getByRole('button', { name: /Import/ }));

    expect(await screen.findByText('Invalid share link')).toBeTruthy();
    fireEvent.click(screen.getByRole('tab', { name: 'Basics' }));
    expect((screen.getByLabelText('Tag') as HTMLInputElement).value).toBe('keep-me');
  });
});

describe('audit hardening components — #37.1 RuleFormModal numeric ports', () => {
  it('loads and saves a rule with numeric port, sourcePort, and vlessRoute without silent failure', async () => {
    const onConfirm = vi.fn();
    renderWithProviders(
      <RuleFormModal
        open
        rule={{
          port: 443,
          sourcePort: 1080,
          vlessRoute: 0,
          outboundTag: 'direct',
        }}
        inboundTags={[]}
        outboundTags={['direct']}
        balancerTags={[]}
        onClose={() => {}}
        onConfirm={onConfirm}
      />,
    );

    const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => {
      fireEvent.click(ok);
    });

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0]![0]).toMatchObject({
      port: '443',
      sourcePort: '1080',
      vlessRoute: '0',
      outboundTag: 'direct',
    });
  });
});

describe('audit hardening components — #39.1 useInboundFallbacks race guard', () => {
  it('ignores a stale out-of-order response from an earlier loadFallbacks call', async () => {
    const resolvers = new Map<string, (msg: Msg) => void>();
    vi.spyOn(HttpUtil, 'get').mockImplementation(
      (url: string) =>
        new Promise((resolve) => {
          resolvers.set(url, resolve as (msg: Msg) => void);
        }),
    );

    const { result } = renderHook(() => useInboundFallbacks(null, []));

    let firstPromise: Promise<void>;
    let secondPromise: Promise<void>;
    act(() => {
      firstPromise = result.current.loadFallbacks(1);
      secondPromise = result.current.loadFallbacks(2);
    });

    await act(async () => {
      resolvers.get('/panel/api/inbounds/2/fallbacks')!(
        new Msg(true, '', [{ childId: 20, dest: 'second:443' }]),
      );
      await secondPromise!;
    });

    expect(result.current.fallbacks).toHaveLength(1);
    expect(result.current.fallbacks[0]!.dest).toBe('second:443');

    await act(async () => {
      resolvers.get('/panel/api/inbounds/1/fallbacks')!(
        new Msg(true, '', [{ childId: 10, dest: 'stale:443' }]),
      );
      await firstPromise!;
    });

    expect(result.current.fallbacks).toHaveLength(1);
    expect(result.current.fallbacks[0]!.dest).toBe('second:443');
  });
});

describe('audit hardening components — #39.2 SystemHistoryModal stale poll guard', () => {
  function startPolling() {
    const pending: Array<(msg: Msg) => void> = [];
    vi.spyOn(HttpUtil, 'get').mockImplementation(
      () =>
        new Promise((resolve) => {
          pending.push(resolve as (msg: Msg) => void);
        }),
    );

    vi.useFakeTimers();
    renderWithProviders(<SystemHistoryModal open status={{} as Status} onClose={() => {}} />);
    return pending;
  }

  it('advances on each slow response while the next poll is pending', async () => {
    const pending = startPolling();
    for (const [index, value] of [11, 22, 33].entries()) {
      await act(async () => {
        vi.advanceTimersByTime(2000);
      });
      expect(pending).toHaveLength(index + 2);
      await act(async () => {
        pending[index](new Msg(true, '', [{ t: 1000 + index * 2000, v: value }]));
      });
      expect(screen.getByTestId('mock-sparkline').textContent).toBe(JSON.stringify([value]));
    }
  });

  it('ignores a pending CPU response after switching to Online', async () => {
    const pending = startPolling();
    act(() => {
      vi.advanceTimersByTime(2000);
    });
    fireEvent.click(screen.getByRole('tab', { name: 'Online' }));
    await act(async () => {
      pending[2](new Msg(true, '', [{ t: 3000, v: 42 }]));
    });
    expect(screen.getByTestId('mock-sparkline').textContent).toBe('[42]');
    await act(async () => {
      pending[1](new Msg(true, '', [{ t: 2000, v: 99 }]));
    });
    expect(screen.getByTestId('mock-sparkline').textContent).toBe('[42]');
  });

  it('drops an older poll response that resolves after a newer poll response', async () => {
    const pending = startPolling();

    expect(pending).toHaveLength(1);
    await act(async () => {
      vi.advanceTimersByTime(2000);
    });
    expect(pending).toHaveLength(2);

    // Resolve the second (newer) poll first with [88].
    await act(async () => {
      pending[1]!(new Msg(true, '', [{ t: 2000, v: 88 }]));
    });
    vi.useRealTimers();
    await waitFor(() => {
      expect(screen.getByTestId('mock-sparkline').textContent).toBe('[88]');
    });

    // Now resolve the first (stale) poll with [11] — chart must keep [88].
    await act(async () => {
      pending[0]!(new Msg(true, '', [{ t: 1000, v: 11 }]));
    });
    expect(screen.getByTestId('mock-sparkline').textContent).toBe('[88]');
  });
});
