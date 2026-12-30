import { fireEvent, screen } from '@testing-library/react';
import { useState } from 'react';
import { describe, expect, it } from 'vitest';

import type { XraySettingsValue } from '@/hooks/useXraySetting';
import BasicsTab from '@/pages/xray/basics/BasicsTab';
import { renderWithProviders } from './test-utils';

function openBasics(initial: Record<string, unknown>, tab: RegExp) {
  let current = initial as XraySettingsValue | null;
  function Harness() {
    const [template, setTemplate] = useState(current);
    current = template;
    return (
      <BasicsTab
        templateSettings={template}
        setTemplateSettings={setTemplate}
        outboundTestUrl=""
        onChangeOutboundTestUrl={() => {}}
        onResetDefault={() => {}}
      />
    );
  }
  renderWithProviders(<Harness />);
  fireEvent.click(screen.getByRole('tab', { name: tab }));
  return () => current;
}

describe('BasicsTab connection limits', () => {
  it('sets every timeout of user level 0 and a buffer without a limit', () => {
    const template = openBasics({ policy: { levels: { '0': { connIdle: 120 } } } }, /Connection/);
    for (const [label, value] of [
      ['Handshake Timeout', '8'],
      ['Wait After Server Close', '2'],
      ['Wait After Client Close', '4'],
      ['Buffer Size', '-1'],
    ]) {
      const input = screen.getByRole('spinbutton', { name: label });
      fireEvent.change(input, { target: { value } });
      fireEvent.blur(input);
    }
    expect(template()?.policy?.levels?.['0']).toEqual({
      connIdle: 120,
      handshake: 8,
      uplinkOnly: 2,
      downlinkOnly: 4,
      bufferSize: -1,
    });
  });
});

describe('BasicsTab log address mask', () => {
  const field = () => screen.getByRole('combobox', { name: 'Mask Address' }) as HTMLInputElement;

  it.each(['/24+/64', '/16', 'half', ''])('stores %j, which the core reads', (mask) => {
    const template = openBasics({ log: { maskAddress: 'quarter' } }, /Log/);
    fireEvent.change(field(), { target: { value: mask } });
    expect(template()?.log?.maskAddress).toBe(mask);
  });

  // The core does not start with an IPv4 length it cannot use, which takes every inbound down.
  it.each(['/20', '/40+/64', '/24+/200', 'most'])('refuses %s and says why', (mask) => {
    const template = openBasics({ log: { maskAddress: 'quarter' } }, /Log/);
    fireEvent.change(field(), { target: { value: mask } });
    expect(screen.getByText(/^Use quarter, half, full/)).toBeTruthy();
    expect(template()?.log?.maskAddress).toBe('quarter');
  });
});
