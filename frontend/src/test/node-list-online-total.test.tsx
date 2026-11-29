import { screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';

import NodeList from '@/pages/nodes/NodeList';
import type { NodeRecord } from '@/schemas/node';

import { renderWithProviders } from './test-utils';

const noop = () => {};

function renderNode(
  counts: Pick<NodeRecord, 'onlineCount' | 'onlineTotalCount'>,
  isMobile = false,
) {
  const node: NodeRecord = {
    id: 1,
    name: 'edge',
    guid: 'e1',
    enable: true,
    status: 'online',
    clientCount: 40,
    ...counts,
  };
  renderWithProviders(
    <NodeList
      nodes={[node]}
      isMobile={isMobile}
      selectedIds={[]}
      onSelectionChange={noop}
      onAdd={noop}
      onMtls={noop}
      onEdit={noop}
      onDelete={noop}
      onProbe={noop}
      onToggleEnable={noop}
      onUpdateNode={noop}
      onUpdateSelected={noop}
      onRestart={noop}
    />,
  );
}

// The online badge counts only clients of inbounds imported into this panel, so a node busy on
// its other inbounds looked idle; the node's own total must show beside that count.
describe('NodeList online total', () => {
  it('shows synced / total and explains both numbers on hover', async () => {
    renderNode({ onlineCount: 3, onlineTotalCount: 12 });

    await userEvent.hover(screen.getByText('3 / 12'));

    expect((await screen.findByRole('tooltip')).textContent).toBe(
      '3 online on inbounds imported into this panel, 12 online on the node in total',
    );
  });

  it('shows the total when no synced client is online', () => {
    renderNode({ onlineCount: 0, onlineTotalCount: 5 });

    expect(screen.getByText('0 / 5')).toBeTruthy();
  });

  it.each<[string, Pick<NodeRecord, 'onlineCount' | 'onlineTotalCount'>]>([
    ['the total equals the synced count', { onlineCount: 7, onlineTotalCount: 7 }],
    ['the panel reports no total', { onlineCount: 7 }],
  ])('keeps the single number when %s', (_name, counts) => {
    renderNode(counts);

    expect(screen.getByText('7')).toBeTruthy();
    expect(screen.queryByText(/\d \/ \d/)).toBeNull();
  });

  it('shows synced / total in the mobile stats dialog', async () => {
    renderNode({ onlineCount: 3, onlineTotalCount: 12 }, true);

    await userEvent.click(screen.getByRole('button', { name: 'More Information' }));

    expect(within(await screen.findByRole('dialog')).getByText('3 / 12 Online')).toBeTruthy();
  });
});
