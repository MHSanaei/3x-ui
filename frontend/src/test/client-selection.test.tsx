import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import type { ClientRecord } from '@/hooks/useClients';
import { useClientSelection } from '@/pages/clients/useClientSelection';

function row(email: string, id: string): ClientRecord {
  return { email, id } as unknown as ClientRecord;
}

// The page rebuilds its row map on every render/list refresh. Remembering the
// selected rows must not write state during render: that re-rendered on each
// rebuilt row object and could trip React's update-depth limit right after a
// bulk delete.
function RebuiltRowsHarness() {
  const rows = new Map<string, ClientRecord>([['a@example.test', row('a@example.test', '1')]]);
  const { selectedRowKeys, setSelectedRowKeys } = useClientSelection(rows);
  return (
    <button type="button" onClick={() => setSelectedRowKeys(['a@example.test'])}>
      {selectedRowKeys.join(',') || 'none'}
    </button>
  );
}

describe('useClientSelection', () => {
  it('keeps a selection without looping when page rows are rebuilt', () => {
    render(<RebuiltRowsHarness />);
    expect(() => fireEvent.click(screen.getByRole('button'))).not.toThrow();
    expect(screen.getByRole('button').textContent).toBe('a@example.test');
  });
});
