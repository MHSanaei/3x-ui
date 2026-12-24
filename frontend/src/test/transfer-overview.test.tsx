import '@testing-library/jest-dom/vitest';
import { fireEvent, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import type { ReactElement } from 'react';
import { expect, it } from 'vitest';

import TransferOverview from '@/pages/index/TransferOverview';
import type { NodeRecord } from '@/schemas/node';
import { renderWithProviders } from './test-utils';

function renderOverview(view: ReactElement) {
  return renderWithProviders(
    <MemoryRouter basename="/prefix/panel" initialEntries={['/prefix/panel/']}>
      {view}
    </MemoryRouter>,
  );
}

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
  renderOverview(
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
  expect(card.getByRole('img', { name: 'Passed 1 / 4' })).toBeVisible();
  expect(card.getByText('Passed').textContent).toBe('Passed 1');
  expect(card.getByText('Failed', { selector: 'div' })).toHaveTextContent('Failed 1');
  expect(card.getByText('Retrying or unknown')).toHaveTextContent('Retrying or unknown 2');
  expect(screen.queryByRole('region', { name: 'Outbounds' })).toBeNull();
});

it('counts monitored outbounds including node-managed checks without inferring availability', () => {
  renderOverview(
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
  expect(card.getByRole('img', { name: 'Passed 1 / 4' })).toBeVisible();
  expect(card.getByText('Passed').textContent).toBe('Passed 1');
  expect(card.getByText('Failed', { selector: 'div' })).toHaveTextContent('Failed 1');
  expect(card.getByText('Retrying or unknown')).toHaveTextContent('Retrying or unknown 2');
  expect(screen.queryByRole('region', { name: 'Nodes' })).toBeNull();
});

it('shows monitoring off instead of a success rate when no checks are enabled', () => {
  renderOverview(
    <TransferOverview
      nodes={[]}
      outbounds={[{ ...checked('off', 'healthy'), trafficCheckInterval: 0 }]}
    />,
  );
  expect(screen.getByText('Monitor off')).toBeVisible();
  expect(screen.getByText('0 / 1')).toBeVisible();
  expect(screen.queryByText('Passed')).toBeNull();
  expect(screen.queryByRole('img')).toBeNull();
  expect(screen.queryByRole('region', { name: 'Nodes' })).toBeNull();
});

it('names failed routes and offline nodes first and discloses pending or missing checks separately', () => {
  renderOverview(
    <TransferOverview
      nodes={[
        { ...node(1, 'pending'), name: 'Rome' },
        { ...node(2, 'failed'), name: 'West' },
        { ...node(3, 'failed'), name: 'North', status: 'offline' },
        { ...node(4, 'healthy'), name: 'East', trafficProbeTag: 'replaced' },
        { ...node(5, 'failed'), name: 'Paused', enable: false },
        { ...node(6, 'healthy'), name: 'South' },
      ]}
      outbounds={[checked('relay-pass', 'healthy'), checked('relay-fail', 'failed')]}
    />,
  );
  expect(screen.getByRole('link', { name: 'Nodes' })).toHaveAttribute(
    'href',
    '/prefix/panel/nodes',
  );
  expect(screen.getByRole('link', { name: 'Outbounds' })).toHaveAttribute(
    'href',
    '/prefix/panel/outbound',
  );
  const nodes = within(screen.getByRole('region', { name: 'Nodes' }));
  const names = () => nodes.getAllByRole('listitem').map((row) => row.textContent);
  expect(names()).toEqual(['West Failed', 'North Offline']);
  expect(screen.getByText('relay-fail').closest('li')).toHaveTextContent('relay-fail Failed');
  expect(screen.queryByText('relay-pass')).toBeNull();
  const toggle = nodes.getByRole('button', { expanded: false });
  fireEvent.click(toggle);
  expect(names()).toEqual(['West Failed', 'North Offline', 'Rome Retrying', 'East Unknown']);
  fireEvent.click(toggle);
  expect(names()).toEqual(['West Failed', 'North Offline']);
});

it('lists offline enabled nodes even when monitoring is off without counting a transfer failure', () => {
  renderOverview(
    <TransferOverview
      nodes={[
        { id: 42, status: 'offline', enable: true, name: 'Offline node' },
        { id: 43, status: 'offline', enable: false, name: 'Disabled node' },
      ]}
    />,
  );
  expect(screen.getByRole('listitem')).toHaveTextContent('Offline node Offline');
  expect(screen.getByText('Monitor off')).toBeVisible();
  expect(screen.queryByText('Failed')).toBeNull();
});
