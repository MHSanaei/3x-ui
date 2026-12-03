import { act, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';

import { ClientSpeedTag } from '@/components/clients/ClientSpeedTag';
import { setSpeedUnit } from '@/hooks/useSpeedUnit';
import NodeSummary from '@/pages/nodes/NodeSummary';
import { NetworkSpeedValues } from '@/pages/nodes/NodeNetworkSpeed';
import { renderWithProviders } from './test-utils';

describe('speed unit preference', () => {
  afterEach(() => {
    act(() => setSpeedUnit('bytes'));
  });

  it('shows rates in bytes by default and switches to bits live', () => {
    renderWithProviders(<ClientSpeedTag speed={{ up: 125_000, down: 250_000 }} />);
    expect(screen.getByText(/↑ 122\.07 KB\/s/)).toBeTruthy();

    act(() => setSpeedUnit('bits'));
    expect(screen.getByText(/↑ 1\.00 Mbit\/s \/ ↓ 2\.00 Mbit\/s/)).toBeTruthy();
    expect(localStorage.getItem('speedUnit')).toBe('bits');
  });

  it('applies the preference to node network speeds', () => {
    renderWithProviders(<NetworkSpeedValues up={125_000} down={0} />);
    act(() => setSpeedUnit('bits'));
    expect(screen.getByRole('img', { name: /1\.00 Mbit\/s/ })).toBeTruthy();
  });

  it('applies the preference to the node fleet total', () => {
    const nodes = [
      {
        id: 1,
        enable: true,
        status: 'online',
        telemetry: { sampledAt: Date.now(), netUp: 125_000, netDown: 0 },
      },
    ] as unknown as Parameters<typeof NodeSummary>[0]['nodes'];
    renderWithProviders(<NodeSummary nodes={nodes} />);
    act(() => setSpeedUnit('bits'));
    expect(screen.getByText(/1\.00 Mbit\/s/)).toBeTruthy();
  });
});
