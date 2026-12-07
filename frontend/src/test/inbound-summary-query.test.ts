import { describe, expect, it } from 'vitest';

import {
  hostActionReady,
  inboundSummarySchema,
  summaryTableState,
} from '@/pages/inbounds/summaryQuery';

const row = {
  id: 1,
  remark: 'fixture',
  enable: true,
  port: 443,
  protocol: 'vless',
  tag: 'fixture-tag',
  listen: '',
  subSortIndex: 1,
  trafficReset: 'never',
  trafficResetDay: 1,
  lastTrafficResetTime: 0,
  excludeFromSub: false,
  shareAddrStrategy: 'node',
  shareAddr: '',
  network: 'tcp',
  security: 'tls',
  udpSupported: false,
  nodeId: null,
  originNodeGuid: 'fixture',
  up: 0,
  down: 0,
  total: 0,
  expiryTime: 0,
  counts: { total: 10, active: 8, disabled: 1, depleted: 1, expiring: 2 },
  online: null,
  onlineAttribution: 'pending',
};

describe('summary-first readiness contract', () => {
  it('does not hide existing rows during background errors or loading', () => {
    expect(summaryTableState(true, true, true)).toBe('ready');
    expect(summaryTableState(false, true, false)).toBe('loading');
    expect(summaryTableState(false, false, true)).toBe('error');
  });

  it('gates host-dependent actions independently', () => {
    expect(hostActionReady(false, false)).toBe(false);
    expect(hostActionReady(true, true)).toBe(false);
    expect(hostActionReady(true, false)).toBe(true);
  });

  it('preserves unknown online without converting it to zero', () => {
    expect(inboundSummarySchema.parse([row])[0]?.online).toBeNull();
    expect(inboundSummarySchema.safeParse([{ ...row, online: -1 }]).success).toBe(false);
  });
});
