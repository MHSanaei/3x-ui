import { describe, expect, it } from 'vitest';

import { buildRowActionsMenu } from '@/pages/inbounds/list/RowActions';
import type { DBInboundRecord } from '@/pages/inbounds/list/types';

function record(nodeId: number | null): DBInboundRecord {
  return { nodeId } as unknown as DBInboundRecord;
}

function hasChangeId(nodeId: number | null): boolean {
  return Boolean(
    buildRowActionsMenu({
      record: record(nodeId),
      subEnable: false,
      t: (key) => key,
    })?.some((item) => item && 'key' in item && item.key === 'changeId'),
  );
}

describe('inbound row actions', () => {
  it('offers Change ID for local inbounds only', () => {
    expect(hasChangeId(null)).toBe(true);
    expect(hasChangeId(1)).toBe(false);
  });
});
