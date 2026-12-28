import { describe, expect, it } from 'vitest';

import {
  inboundSummarySchema,
  summaryTableState,
  summaryToInbound,
} from '@/pages/inbounds/summaryQuery';
import { inboundPortLabel, tsubasaCarryPortLabel } from '@/pages/inbounds/list/helpers';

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

  it('preserves unknown online without converting it to zero', () => {
    expect(inboundSummarySchema.parse([row])[0]?.online).toBeNull();
    expect(inboundSummarySchema.safeParse([{ ...row, online: -1 }]).success).toBe(false);
  });

  it('preserves Tsubasa configured port range in compact rows', () => {
    const [summary] = inboundSummarySchema.parse([
      {
        ...row,
        protocol: 'tsubasa',
        port: 15300,
        network: 'auto',
        tsubasaPortEnd: 15331,
      },
    ]);
    expect(inboundPortLabel(summaryToInbound(summary))).toBe('15300–15331');
    const [legacy] = inboundSummarySchema.parse([{ ...row, protocol: 'tsubasa', port: 15300 }]);
    expect(inboundPortLabel(summaryToInbound(legacy))).toBe('15300');
  });
  it('projects saved carry range separately from primary and runtime status', () => {
    const [summary] = inboundSummarySchema.parse([
      {
        ...row,
        protocol: 'tsubasa',
        port: 15300,
        tsubasaPortEnd: 15331,
        tsubasaCarryPort: 15332,
        tsubasaCarryPortEnd: 15335,
        tsubasaRunning: false,
      },
    ]);
    const inbound = summaryToInbound(summary);
    expect(inboundPortLabel(inbound)).toBe('15300–15331');
    expect(tsubasaCarryPortLabel(inbound)).toBe('15332–15335');
    expect(inbound.tsubasaRunning).toBe(false);
    expect(tsubasaCarryPortLabel({ ...inbound, tsubasaCarryPort: 15331 })).toBeUndefined();
    expect(tsubasaCarryPortLabel({ ...inbound, protocol: 'vless' })).toBeUndefined();
    expect(
      tsubasaCarryPortLabel({ ...inbound, settings: { carry: { enabled: false, port: 15400 } } }),
    ).toBe('15400');
    const [legacy] = inboundSummarySchema.parse([{ ...row, protocol: 'tsubasa', port: 15300 }]);
    expect(tsubasaCarryPortLabel(summaryToInbound(legacy))).toBeUndefined();
  });
});
