import '@testing-library/jest-dom/vitest';
import { screen, within } from '@testing-library/react';
import { expect, it } from 'vitest';

import TransferOverview from '@/pages/index/TransferOverview';
import type { NodeRecord } from '@/schemas/node';
import { renderWithProviders } from './test-utils';

function checked(tag: string, status: string) {
  return {
    tag,
    managedByNode: false,
    trafficCheckInterval: 300,
    trafficFailureThreshold: 10,
    trafficCheck: { tag, status, failures: 0, lastCheck: 123, lastSuccess: 0 },
  };
}

function node(id: number, status: string): NodeRecord {
  return {
    id,
    enable: true,
    status: 'online',
    trafficProbeTag: 'route',
    ...checked('route', status),
  };
}

it('separates enabled node availability from matching online transfer results', () => {
  renderWithProviders(
    <TransferOverview
      nodes={[
        node(1, 'healthy'),
        node(2, 'failed'),
        { ...node(3, 'healthy'), status: 'offline' },
        { ...node(4, 'failed'), trafficProbeTag: 'new-route' },
        { ...node(5, 'healthy'), enable: false },
        { ...node(6, 'failed'), trafficCheckInterval: 0 },
        { ...node(7, 'healthy'), transitive: true },
      ]}
    />,
  );
  const card = within(screen.getByRole('region', { name: 'Nodes' }));
  expect(card.getByText('Online / enabled')).toHaveTextContent('Online / enabled 5 / 6');
  expect(card.getByText('Passed')).toHaveTextContent('Passed 1 / 4');
  expect(card.getByText('Failed')).toHaveTextContent('Failed 1');
  expect(card.getByText('Retrying or unknown')).toHaveTextContent('Retrying or unknown 2');
  expect(screen.queryByRole('region', { name: 'Outbounds' })).toBeNull();
});

it('counts monitored outbounds including node-managed checks without inferring availability', () => {
  renderWithProviders(
    <TransferOverview
      outbounds={[
        { ...checked('managed', 'healthy'), managedByNode: true },
        checked('retry', 'pending'),
        checked('broken', 'failed'),
        { ...checked('new', 'healthy'), trafficCheck: undefined },
        { ...checked('disabled', 'failed'), trafficCheckInterval: 0 },
      ]}
    />,
  );
  const card = within(screen.getByRole('region', { name: 'Outbounds' }));
  expect(card.queryByText(/Online/)).toBeNull();
  expect(card.getByText('Monitored / eligible')).toHaveTextContent('Monitored / eligible 4 / 5');
  expect(card.getByText('Passed')).toHaveTextContent('Passed 1 / 4');
  expect(card.getByText('Failed')).toHaveTextContent('Failed 1');
  expect(card.getByText('Retrying or unknown')).toHaveTextContent('Retrying or unknown 2');
  expect(screen.queryByRole('region', { name: 'Nodes' })).toBeNull();
});

it('shows monitoring off instead of a success rate when no checks are enabled', () => {
  renderWithProviders(
    <TransferOverview
      nodes={[]}
      outbounds={[{ ...checked('off', 'healthy'), trafficCheckInterval: 0 }]}
    />,
  );
  expect(screen.getByText('Monitor off')).toBeVisible();
  expect(screen.getByText('0 / 1')).toBeVisible();
  expect(screen.queryByText('Passed')).toBeNull();
  expect(screen.queryByRole('region', { name: 'Nodes' })).toBeNull();
});
