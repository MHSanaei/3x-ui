import { describe, expect, it } from 'vitest';

import { buildRowActionsMenu } from '@/pages/inbounds/list/RowActions';
import type { DBInboundRecord } from '@/pages/inbounds/list/types';

function hasChangeId(overrides: Partial<DBInboundRecord>): boolean {
  const record = {
    nodeId: null,
    enable: false,
    protocol: 'vless',
    ...overrides,
  } as unknown as DBInboundRecord;
  return Boolean(
    buildRowActionsMenu({
      record,
      subEnable: false,
      t: (key) => key,
    })?.some((item) => item && 'key' in item && item.key === 'changeId'),
  );
}

describe('inbound row actions', () => {
  it('offers Change ID only for inactive local Xray inbounds', () => {
    expect(hasChangeId({})).toBe(true);
    expect(hasChangeId({ enable: true })).toBe(false);
    expect(hasChangeId({ nodeId: 1 })).toBe(false);
    expect(hasChangeId({ protocol: 'mtproto' })).toBe(false);
    expect(hasChangeId({ protocol: 'tuic' })).toBe(false);
    expect(hasChangeId({ protocol: 'amneziawg' })).toBe(false);
  });
});
