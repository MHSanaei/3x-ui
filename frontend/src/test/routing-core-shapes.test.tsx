import { fireEvent, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { XraySettingsValue } from '@/hooks/useXraySetting';
import RoutingTab from '@/pages/xray/routing/RoutingTab';
import { XraySettingsValueSchema } from '@/schemas/xray';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

// Each condition is a label followed by its first value, or by a count when there are more.
function criteria(): string[] {
  return [...document.querySelectorAll('.criterion-row, .criterion-chip')].map(
    (row) => row.textContent ?? '',
  );
}

function showRules(rules: unknown[], isMobile = false) {
  renderWithProviders(
    <RoutingTab
      templateSettings={{ routing: { rules } } as unknown as XraySettingsValue}
      setTemplateSettings={vi.fn()}
      inboundTags={['in-1', 'in-2']}
      clientReverseTags={[]}
      isMobile={isMobile}
    />,
  );
  fireEvent.click(screen.getByRole('tab', { name: /Routing Rules|Rules/ }));
}

beforeEach(() => {
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
});
afterEach(() => vi.restoreAllMocks());

// infra/conf/common.go reads a list from an array or from one comma separated string.
const commaRule = {
  type: 'field',
  inboundTag: 'in-1,in-2',
  network: ['tcp', 'udp'],
  protocol: 'tls,quic',
  outboundTag: 'direct',
};

describe('rules in the shapes the core takes', () => {
  // The advanced editor hands a rule over as typed, without a pass through the schema.
  it('are listed when a list is a string and the network is an array', () => {
    showRules([commaRule]);
    expect(criteria()).toEqual(['L4TCP+1', 'Protocoltls+1', 'Tagin-1+1']);
  });

  it('are loaded as the arrays every other reader expects', () => {
    const parsed = XraySettingsValueSchema.parse({ routing: { rules: [commaRule] } });
    expect(parsed.routing?.rules?.[0]).toEqual({
      ...commaRule,
      inboundTag: ['in-1', 'in-2'],
      network: 'tcp,udp',
      protocol: ['tls', 'quic'],
    });
  });
});

describe('conditions the list used to leave out', () => {
  const rule = {
    type: 'field',
    ruleTag: 'office',
    localIP: ['10.0.0.1'],
    localPort: 8443,
    process: ['curl'],
    localOS: ['linux'],
    webhook: { url: 'https://example.com/hook' },
    outboundTag: 'direct',
  };

  it('shows them in the table', () => {
    showRules([rule]);
    expect(criteria()).toEqual([
      'Processcurl',
      'Tagoffice',
      'Webhookhttps://example.com/hook',
      'Local IP10.0.0.1',
      'Local Port8443',
      'OSlinux',
    ]);
  });

  it('shows them on the mobile cards', () => {
    showRules([rule], true);
    expect(criteria()).toEqual([
      'Local IP10.0.0.1',
      'Local Port8443',
      'Processcurl',
      'OSlinux',
      'Tagoffice',
      'Webhookhttps://example.com/hook',
    ]);
  });
});
