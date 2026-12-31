import { describe, expect, it, vi } from 'vitest';
import { fireEvent, screen } from '@testing-library/react';

import HappSettingsContent from '@/pages/settings/HappSettingsContent';
import { AllSetting } from '@/models/setting';

import { renderWithProviders } from './test-utils';

function openTab(name: string) {
  const tab = Array.from(document.querySelectorAll('.ant-tabs-tab')).find((t) =>
    (t.textContent ?? '').includes(name),
  );
  if (!tab) throw new Error(`tab '${name}' not found`);
  fireEvent.click(tab);
}

function selectFor(title: string): HTMLElement {
  const row = Array.from(document.querySelectorAll('.ant-select')).find((s) =>
    (s.closest('li,div[class*="setting"]')?.textContent ?? '').includes(title),
  );
  if (!row) throw new Error(`select for '${title}' not found`);
  return row as HTMLElement;
}

function clickOption(text: string) {
  const option = Array.from(document.querySelectorAll('.ant-select-item-option')).find(
    (o) => (o.textContent ?? '').trim() === text,
  );
  if (!option) throw new Error(`option '${text}' not found`);
  fireEvent.click(option);
}

describe('Happ TUN Mode select', () => {
  // happ.su documents tun-mode as system|gvisor only, so the Default entry has
  // to mean "send no header", the same state a fresh panel ships with.
  it('stores the empty value for Default so no Tun-Mode header is emitted', () => {
    const updateSetting = vi.fn();
    const allSetting = new AllSetting();
    allSetting.subHappTunMode = 'gvisor';

    renderWithProviders(
      <HappSettingsContent
        allSetting={allSetting}
        updateSetting={updateSetting}
        isMobile={false}
        remoteSourceBadge={() => null}
      />,
    );

    openTab('Network');
    const select = selectFor('TUN Mode');
    fireEvent.mouseDown(select.querySelector('.ant-select-selector') ?? select);
    clickOption('Default');

    expect(updateSetting).toHaveBeenCalledWith({ subHappTunMode: '' });
  });

  it('labels the unset state Default rather than leaving the control blank', () => {
    renderWithProviders(
      <HappSettingsContent
        allSetting={new AllSetting()}
        updateSetting={vi.fn()}
        isMobile={false}
        remoteSourceBadge={() => null}
      />,
    );

    openTab('Network');
    const select = selectFor('TUN Mode');
    expect(select.querySelector('.ant-select-content')?.textContent).toBe('Default');
  });

  // An unset value sends no header, yet it read as a chosen method that could not be saved.
  it.each([
    ['Latency Ping Method', 'via Proxy (GET Latency)', { subHappPingType: 'proxy' }],
    ['Proxy Ping Mode', 'Two requests (Keep-Alive)', { subHappProxyPingMode: 'keepalive' }],
    ['TUN Engine', 'Default (Happ TUN)', { subHappTunType: 'default' }],
  ])('shows an unset %s as not sent and stores the first real choice', (title, option, patch) => {
    const updateSetting = vi.fn();
    renderWithProviders(
      <HappSettingsContent
        allSetting={new AllSetting()}
        updateSetting={updateSetting}
        isMobile={false}
        remoteSourceBadge={() => null}
      />,
    );

    openTab('Network');
    const select = selectFor(title);
    expect(select.querySelector('.ant-select-content')?.textContent).toBe(
      'Not sent (client default)',
    );
    fireEvent.mouseDown(select.querySelector('.ant-select-selector') ?? select);
    clickOption(option);
    expect(updateSetting).toHaveBeenCalledWith(patch);
  });

  it('renders Auto-Detection master switch at the top and triggers update', () => {
    const updateSetting = vi.fn();
    const allSetting = new AllSetting();
    allSetting.subHappAutoDetect = false;

    renderWithProviders(
      <HappSettingsContent
        allSetting={allSetting}
        updateSetting={updateSetting}
        isMobile={false}
        remoteSourceBadge={() => null}
      />,
    );

    const switchBtn = document.querySelector('.ant-switch');
    if (!switchBtn) throw new Error('switch not found');
    fireEvent.click(switchBtn);

    expect(updateSetting).toHaveBeenCalledWith({ subHappAutoDetect: true });
  });
});

describe('Happ custom headers field (#7626)', () => {
  it('shows the stored lines and passes the typed ones on unchanged', () => {
    const updateSetting = vi.fn();
    const allSetting = new AllSetting({ subHappCustomHeaders: 'subscriptions-collapse: 0' });

    renderWithProviders(
      <HappSettingsContent
        allSetting={allSetting}
        updateSetting={updateSetting}
        isMobile={false}
        remoteSourceBadge={() => null}
      />,
    );

    openTab('Migration');
    const field = screen.getByRole<HTMLTextAreaElement>('textbox', { name: 'Custom Headers' });
    expect(field.value).toBe('subscriptions-collapse: 0');

    const typed = 'subscriptions-collapse: 0\nping-result: icon';
    fireEvent.change(field, { target: { value: typed } });
    expect(updateSetting).toHaveBeenCalledWith({ subHappCustomHeaders: typed });
  });
});
