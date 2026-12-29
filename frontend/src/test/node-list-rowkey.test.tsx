import { describe, it, expect, vi, afterEach } from 'vitest';
import { screen } from '@testing-library/react';

import NodeList from '@/pages/nodes/NodeList';
import type { NodeRecord } from '@/schemas/node';

import { renderWithProviders } from './test-utils';

const noop = () => {};

// Both parents are copies of one server, and so are the first two children: only the keys differ.
function sampleNodes(): NodeRecord[] {
  const child = { id: 0, guid: 'c', parentGuid: 'p', transitive: true };
  return [
    { id: 1, name: 'parent-a', guid: 'p', key: 'node:1', enable: true, status: 'online' },
    { id: 2, name: 'parent-b', guid: 'p', key: 'node:2', enable: true, status: 'online' },
    { ...child, name: 'child-1', key: 'node:1/node:7', parentKey: 'node:1' },
    { ...child, name: 'child-2', key: 'node:1/node:8', parentKey: 'node:1' },
    { ...child, name: 'child-3', key: 'c', parentKey: 'node:2' },
  ];
}

describe('NodeList desktop table row keys', () => {
  afterEach(() => vi.restoreAllMocks());

  it('keeps copies of a server apart and each under the node it is reached through', () => {
    const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});

    renderWithProviders(
      <NodeList
        nodes={sampleNodes()}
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

    const duplicateKeyWarning = errorSpy.mock.calls.some((call) =>
      call.some((arg) => typeof arg === 'string' && arg.includes('same key')),
    );
    expect(duplicateKeyWarning).toBe(false);
    const names = screen.getAllByText(/^(parent|child)-/).map((name) => name.textContent);
    expect(names).toEqual(['parent-a', 'child-1', 'child-2', 'parent-b', 'child-3']);
  });
});
