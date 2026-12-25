import { useState } from 'react';
import { fireEvent, render, screen } from '@testing-library/react';
import { expect, it } from 'vitest';

import RoutingBasic from '@/pages/xray/routing/RoutingBasic';
import { XraySettingsValueSchema, type XraySettingsValue } from '@/schemas/xray';

const initial: XraySettingsValue = {
  outbounds: [{ tag: 'direct', protocol: 'freedom' }],
  routing: {
    rules: [{ type: 'field', outboundTag: 'blocked', domain: ['geosite:category-ads-all'] }],
  },
};

function Editor() {
  const [template, setTemplate] = useState<XraySettingsValue | null>(initial);
  return (
    <>
      <RoutingBasic templateSettings={template} setTemplateSettings={setTemplate} />
      <output data-testid="template">{JSON.stringify(template)}</output>
    </>
  );
}

it('adds and removes AdGuard URLs without replacing manual rules or the default outbound', () => {
  render(<Editor />);
  const input = screen.getByRole('combobox', { name: 'AdGuard Home blocklists' });
  const source = 'https://filters.example/dns.txt?tags=ad,tracking&v=1';
  fireEvent.change(input, { target: { value: source } });
  fireEvent.keyDown(input, { key: 'Enter', code: 'Enter', keyCode: 13 });
  const read = () =>
    XraySettingsValueSchema.parse(JSON.parse(screen.getByTestId('template').textContent!));
  expect(read()).toEqual({
    ...initial,
    adGuardLists: [source],
    outbounds: [...initial.outbounds!, { tag: 'blocked', protocol: 'blackhole', settings: {} }],
  });
  fireEvent.click(screen.getByRole('button', { name: 'Remove ' + source }));
  expect(read().adGuardLists).toBeUndefined();
  expect(read().routing).toEqual(initial.routing);
});

it('associates import counts with the saved URL across edits and removal', () => {
  const saved = 'https://filters.example/saved';
  const added = 'https://filters.example/new';
  const renderLists = (adGuardLists: string[]) => (
    <RoutingBasic
      templateSettings={{ ...initial, adGuardLists }}
      setTemplateSettings={() => {}}
      adGuardStats={{ [saved]: { accepted: 1250, skipped: 12, active: 1245 } }}
    />
  );
  const view = render(renderLists([added, saved]));
  expect(screen.getByText('List 2 · 1,250 accepted · 12 skipped · 1,245 active')).not.toBeNull();
  view.rerender(renderLists([saved]));
  expect(screen.getByText(/^List 1 · 1,250 accepted/)).not.toBeNull();
  view.rerender(renderLists([added]));
  expect(screen.queryByText(/1,250 accepted/)).toBeNull();
});

it('does not present the lists as active while the blocked outbound is disabled', () => {
  const saved = 'https://filters.example/saved';
  render(
    <RoutingBasic
      templateSettings={{
        ...initial,
        adGuardLists: [saved],
        outbounds: [
          ...initial.outbounds!,
          { tag: 'blocked', protocol: 'blackhole', enabled: false },
        ],
      }}
      setTemplateSettings={() => {}}
      adGuardStats={{ [saved]: { accepted: 1250, skipped: 12, active: 1245 } }}
    />,
  );
  const input = screen.getByRole<HTMLInputElement>('combobox', { name: 'AdGuard Home blocklists' });
  expect(input.disabled).toBe(true);
  expect(screen.queryByText(/1,245 active/)).toBeNull();
});
