import { describe, expect, it } from 'vitest';

import { DBInbound } from '@/models/dbinbound';
import { buildRowActionsMenu } from '@/pages/inbounds/list/RowActions';
import type { DBInboundRecord } from '@/pages/inbounds/list/types';

function menuKeys(protocol: string): string[] {
  const record = new DBInbound({ id: 1, protocol }) as unknown as DBInboundRecord;
  const items = buildRowActionsMenu({ record, subEnable: true, t: (key) => key }) ?? [];
  return items.flatMap((item) => (item?.key == null ? [] : [String(item.key)]));
}

// The info page is the only way to a tunnel inbound's peer list and "Export all peers" (#7341).
describe('inbound row menu', () => {
  it.each(['wireguard', 'amneziawg'])('offers the peer list of a %s inbound', (protocol) => {
    expect(menuKeys(protocol)).toEqual(expect.arrayContaining(['showInfo', 'export', 'subs']));
  });

  it('keeps the info page off rows whose clients have their own page', () => {
    expect(menuKeys('vless')).not.toContain('showInfo');
  });
});
