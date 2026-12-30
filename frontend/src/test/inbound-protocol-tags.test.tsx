import type { ReactNode } from 'react';
import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { AntdRootConfig } from '@/i18n/AntdRootConfig';
import { DBInbound } from '@/models/dbinbound';
import InboundStatsModal from '@/pages/inbounds/list/InboundStatsModal';
import type { DBInboundRecord } from '@/pages/inbounds/list/types';
import { useInboundColumns } from '@/pages/inbounds/list/useInboundColumns';

import { renderWithProviders } from './test-utils';

function row(
  protocol: string,
  settings: Record<string, unknown>,
  streamSettings: Record<string, unknown>,
): DBInboundRecord {
  const inbound = new DBInbound({ id: 1, protocol, settings, streamSettings });
  return inbound as unknown as DBInboundRecord;
}

function ProtocolCell({ record }: { record: DBInboundRecord }) {
  const columns = useInboundColumns({
    hasAnyRemark: false,
    hasAnySubSortIndex: false,
    hasActiveNode: false,
    nodesById: new Map(),
    hostRemarksByInboundId: new Map(),
    clientCount: {},
    clientCountsPending: false,
    inboundSpeed: {},
    subEnable: false,
    expireDiff: 0,
    trafficDiff: 0,
    sortState: null,
    onRowAction: () => {},
    onSwitchEnable: () => {},
  });
  const column = columns.find((candidate) => candidate.key === 'protocol');
  return <>{column?.render?.(undefined, record, 0) as ReactNode}</>;
}

const surfaces = {
  'the table': (record: DBInboundRecord) => renderWithProviders(<ProtocolCell record={record} />),
  'the phone details': (record: DBInboundRecord) =>
    render(
      <AntdRootConfig>
        <InboundStatsModal
          open
          record={record}
          hasActiveNode={false}
          nodesById={new Map()}
          clientCount={{}}
          inboundSpeed={{}}
          trafficDiff={0}
          expireDiff={0}
          onClose={() => {}}
        />
      </AntdRootConfig>,
    ),
};

describe.each(Object.entries(surfaces))('protocol tags in %s', (_name, show) => {
  it.each(['amneziawg', 'tuic'])('marks %s as UDP', (protocol) => {
    show(row(protocol, {}, {}));
    expect(screen.getByText('UDP')).toBeTruthy();
  });

  it('marks XHTTP as UDP when TLS offers h3 alone', () => {
    const tlsSettings = { alpn: ['h3'] };
    show(row('vless', {}, { network: 'xhttp', security: 'tls', tlsSettings }));
    expect(screen.getByText('UDP')).toBeTruthy();
  });

  // The core takes these lists as an array too, and a row can hold one from the API or an import.
  it.each([
    ['shadowsocks', { network: ['tcp', 'udp'] }, 'TCP,UDP'],
    ['shadowsocks', { network: [] }, 'TCP'],
    ['tunnel', { allowedNetwork: ['udp'] }, 'UDP'],
    ['tunnel', { network: 'udp' }, 'UDP'],
  ])('reads the network list of a %s inbound from %j', (protocol, settings, label) => {
    show(row(protocol, settings, { network: 'tcp' }));
    expect(screen.getByText(label)).toBeTruthy();
  });

  it('names REALITY on a Shadowsocks inbound', () => {
    show(row('shadowsocks', { network: 'tcp' }, { network: 'tcp', security: 'reality' }));
    expect(screen.getByText('Reality')).toBeTruthy();
  });
});
