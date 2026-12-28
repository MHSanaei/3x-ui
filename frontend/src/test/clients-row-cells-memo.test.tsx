import { useState } from 'react';
import { Profiler } from 'react';
import { act, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';

import {
  ClientInboundChips,
  ClientRowActions,
  ClientStatusSpeedCell,
} from '@/pages/clients/RowCells';
import type { LiveCounterStore, UpDown } from '@/hooks/useLiveCounters';
import type { InboundOption } from '@/hooks/useClients';

const PROTOCOL_COLORS = { vless: 'blue', trojan: 'volcano' };

// Counts how often the cell reads the inbound map, which happens once per chip
// per render. A traffic push re-renders the row, so if the cell is not memoised
// this climbs every five seconds for every visible row.
function countingInboundMap(source: Record<number, InboundOption>) {
  const reads = { count: 0 };
  const proxy = new Proxy(source, {
    get(target, key) {
      if (typeof key === 'string' && /^\d+$/.test(key)) reads.count += 1;
      return target[key as unknown as number];
    },
  });
  return { proxy, reads };
}

const INBOUNDS: Record<number, InboundOption> = {
  1: { id: 1, tag: 'in-vless', remark: 'DE', protocol: 'vless' },
  2: { id: 2, tag: 'in-trojan', remark: 'NL', protocol: 'trojan' },
};

function Harness({ children }: { children: (bump: () => void) => React.ReactNode }) {
  const [, setTick] = useState(0);
  return <>{children(() => setTick((n) => n + 1))}</>;
}

describe('clients table row cells', () => {
  it('does not re-render the inbound chips when the row re-renders with the same attachments', async () => {
    const { proxy, reads } = countingInboundMap(INBOUNDS);
    const ids = [1, 2];
    let bump: () => void = () => {};

    render(
      <Harness>
        {(doBump) => {
          bump = doBump;
          return (
            <ClientInboundChips
              ids={ids}
              inboundsById={proxy}
              protocolColors={PROTOCOL_COLORS}
              chipLimit={1}
            />
          );
        }}
      </Harness>,
    );

    const afterFirstRender = reads.count;
    expect(afterFirstRender).toBeGreaterThan(0);

    // Three simulated traffic pushes: the parent re-renders, the props do not change.
    act(() => {
      for (let i = 0; i < 3; i++) bump();
    });

    expect(reads.count).toBe(afterFirstRender);
  });

  it('re-renders the chips when the attachments actually change', async () => {
    const { proxy, reads } = countingInboundMap(INBOUNDS);

    function Swapper() {
      const [ids, setIds] = useState<number[]>([1]);
      return (
        <>
          <button type="button" onClick={() => setIds([1, 2])}>
            swap
          </button>
          <ClientInboundChips
            ids={ids}
            inboundsById={proxy}
            protocolColors={PROTOCOL_COLORS}
            chipLimit={1}
          />
        </>
      );
    }
    render(<Swapper />);
    const before = reads.count;
    await userEvent.click(screen.getByRole('button', { name: 'swap' }));
    expect(reads.count).toBeGreaterThan(before);
  });

  it('keeps the row actions wired to the right client across re-renders', async () => {
    const onShowQr = vi.fn();
    const onEdit = vi.fn();
    const noop = vi.fn();
    let bump: () => void = () => {};

    render(
      <Harness>
        {(doBump) => {
          bump = doBump;
          return (
            <ClientRowActions
              email="alice@x"
              onShowQr={onShowQr}
              onShowInfo={noop}
              onResetTraffic={noop}
              onEdit={onEdit}
              onClone={noop}
              onDelete={noop}
            />
          );
        }}
      </Harness>,
    );

    act(() => {
      for (let i = 0; i < 3; i++) bump();
    });

    // Queried by position rather than label: the suite loads the real en-US
    // bundle, so the aria-labels are translated strings, not keys. Order is
    // QR, info, clone (top row), reset traffic, edit, delete (bottom row).
    const buttons = screen.getAllByRole('button');
    expect(buttons).toHaveLength(6);
    await userEvent.click(buttons[0]);
    await userEvent.click(buttons[4]);

    expect(onShowQr).toHaveBeenCalledExactlyOnceWith('alice@x');
    expect(onEdit).toHaveBeenCalledExactlyOnceWith('alice@x');
  });

  it('re-renders only the ClientStatusSpeedCell whose client speed actually changed', () => {
    let speeds: Record<string, UpDown> = {};
    const listeners = new Set<() => void>();
    const store: LiveCounterStore<string> = {
      subscribe: (listener) => {
        listeners.add(listener);
        return () => listeners.delete(listener);
      },
      get: (email) => speeds[email],
    };

    const onAliceRender = vi.fn();
    const onBobRender = vi.fn();
    const badge = <span>Online</span>;
    render(
      <>
        <div data-testid="alice">
          <Profiler id="alice" onRender={onAliceRender}>
            <ClientStatusSpeedCell email="alice@x" statusBadge={badge} speedStore={store} />
          </Profiler>
        </div>
        <div data-testid="bob">
          <Profiler id="bob" onRender={onBobRender}>
            <ClientStatusSpeedCell email="bob@x" statusBadge={badge} speedStore={store} />
          </Profiler>
        </div>
      </>,
    );

    expect(onAliceRender).toHaveBeenCalledTimes(1);
    expect(onBobRender).toHaveBeenCalledTimes(1);
    expect(screen.getByTestId('alice').textContent).toContain('—');
    expect(screen.getByTestId('bob').textContent).toContain('—');

    act(() => {
      speeds = { 'alice@x': { up: 1024, down: 4096 } };
      for (const listener of listeners) listener();
    });

    expect(onAliceRender).toHaveBeenCalledTimes(2);
    expect(onBobRender).toHaveBeenCalledTimes(1);
    expect(screen.getByTestId('alice').textContent).toContain('↑');
    expect(screen.getByTestId('bob').textContent).toContain('—');

    act(() => {
      speeds = { 'alice@x': { up: 1024, down: 4096 } };
      for (const listener of listeners) listener();
    });

    expect(onAliceRender).toHaveBeenCalledTimes(2);
  });
});
