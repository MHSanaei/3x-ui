import { useState } from 'react';
import { describe, expect, it, vi } from 'vitest';
import { fireEvent, screen } from '@testing-library/react';

import { AllSetting } from '@/models/setting';
import { buildHappPresetDeeplink, toBase64Utf8 } from '@/pages/settings/happPresets';
import HappSettingsContent from '@/pages/settings/HappSettingsContent';

import { renderWithProviders } from './test-utils';

const chinaProfile = {
  Name: 'Bypass-CN',
  GlobalProxy: 'true',
  RouteOrder: 'block-proxy-direct',
  RemoteDNSType: 'DoH',
  RemoteDNSDomain: 'https://cloudflare-dns.com/dns-query',
  RemoteDNSIP: '1.1.1.1',
  DomesticDNSType: 'DoH',
  DomesticDNSDomain: 'https://dns.alidns.com/dns-query',
  DomesticDNSIP: '223.5.5.5',
  DnsHosts: {
    'cloudflare-dns.com': '1.1.1.1',
    'dns.alidns.com': '223.5.5.5',
  },
  DirectSites: ['geosite:private', 'geosite:cn', 'geosite:geolocation-cn'],
  DirectIp: [
    'geoip:cn',
    'geoip:private',
    '127.0.0.0/8',
    '10.0.0.0/8',
    '172.16.0.0/12',
    '192.168.0.0/16',
    '169.254.0.0/16',
    '224.0.0.0/4',
    '255.255.255.255',
  ],
  ProxySites: [],
  ProxyIp: [],
  BlockSites: [],
  BlockIp: [],
  DomainStrategy: 'IPIfNonMatch',
  FakeDNS: 'false',
  UseChunkFiles: 'true',
};

function renderSettings(
  isMobile = false,
  storedRules = 'https://example.com/existing-routing',
  loadLater = false,
) {
  const updateSetting = vi.fn<(patch: Partial<AllSetting>) => void>();

  function SettingsHarness() {
    const [allSetting, setAllSetting] = useState(() => {
      const settings = new AllSetting();
      if (!loadLater) settings.subRoutingRules = storedRules;
      return settings;
    });
    const patchSettings = (patch: Partial<AllSetting>) =>
      setAllSetting((previous) => Object.assign(new AllSetting(), previous, patch));

    return (
      <>
        <HappSettingsContent
          allSetting={allSetting}
          updateSetting={(patch) => {
            updateSetting(patch);
            patchSettings(patch);
          }}
          isMobile={isMobile}
          remoteSourceBadge={() => null}
        />
        <button onClick={() => patchSettings({ subRoutingRules: storedRules })}>Load stored</button>
        <button onClick={() => patchSettings({ subEnableRouting: true })}>Unrelated edit</button>
      </>
    );
  }

  renderWithProviders(<SettingsHarness />);
  return updateSetting;
}

function openPresets() {
  const select = screen.getByRole('combobox').closest('.ant-select');
  if (!select) throw new Error('Routing preset select not found');
  fireEvent.mouseDown(select.querySelector('.ant-select-selector') ?? select);
  return Array.from(
    document.querySelectorAll(
      '.ant-select-dropdown:not(.ant-select-dropdown-hidden) .ant-select-item-option',
    ),
  );
}

function choosePreset(label: string) {
  const option = openPresets().find((item) => item.textContent === label);
  if (!option) throw new Error(`Routing preset '${label}' not found`);
  fireEvent.click(option);
}

function routingRules() {
  return (screen.getByRole('textbox', { name: 'Routing rules' }) as HTMLTextAreaElement).value;
}

function routingProfile(): Record<string, unknown> {
  const prefix = 'happ://routing/onadd/';
  const link = routingRules();
  expect(link.startsWith(prefix)).toBe(true);
  return JSON.parse(atob(link.slice(prefix.length))) as Record<string, unknown>;
}

const NO_PRESET = 'Select';

function shownPreset() {
  const select = screen.getByRole('combobox').closest('.ant-select');
  return select?.querySelector('.ant-select-content')?.textContent;
}

function adblockSwitch() {
  return screen.getByRole('switch', { name: 'Include AdBlock' }) as HTMLButtonElement;
}

function applyButton() {
  return screen.getByRole('button', { name: 'Apply preset' }) as HTMLButtonElement;
}

describe('Happ routing preset controls', () => {
  it('keeps selecting and toggling local until Apply updates the routing rules', () => {
    const updateSetting = renderSettings();

    choosePreset('China Direct (Bypass-CN)');
    const includeAdblock = screen.getByRole('switch', { name: 'Include AdBlock' });
    expect(includeAdblock.getAttribute('aria-checked')).toBe('false');
    fireEvent.click(includeAdblock);

    expect(includeAdblock.getAttribute('aria-checked')).toBe('true');
    expect(updateSetting).not.toHaveBeenCalled();
    expect(routingRules()).toBe('https://example.com/existing-routing');

    fireEvent.click(screen.getByRole('button', { name: 'Apply preset' }));

    expect(updateSetting).toHaveBeenCalledExactlyOnceWith({ subRoutingRules: routingRules() });
    expect(routingProfile().BlockSites).toEqual(['geosite:category-ads-all']);
  });

  it.each([
    ['Iran Bypass', 'Iran Bypass'],
    ['China Direct (Bypass-CN)', 'Bypass-CN'],
    ['Russia Bypass', 'Russia Bypass'],
    ['Full Proxy', 'Global Proxy'],
    ['Global Bypass Local Network', 'Global Bypass Local Network'],
  ])('applies %s without AdBlock by default', (label, profileName) => {
    renderSettings();
    choosePreset(label);

    expect(
      screen.getByRole('switch', { name: 'Include AdBlock' }).getAttribute('aria-checked'),
    ).toBe('false');
    fireEvent.click(screen.getByRole('button', { name: 'Apply preset' }));

    expect(routingProfile()).toMatchObject({ Name: profileName, BlockSites: [] });
  });

  it('keeps LAN bypass separate from Full Proxy when switching presets', () => {
    renderSettings();
    choosePreset('Global Bypass Local Network');
    fireEvent.click(screen.getByRole('switch', { name: 'Include AdBlock' }));
    fireEvent.click(screen.getByRole('button', { name: 'Apply preset' }));

    expect(routingProfile()).toMatchObject({
      Name: 'Global Bypass Local Network',
      GlobalProxy: 'true',
      DirectSites: ['geosite:private'],
      DirectIp: ['geoip:private'],
      BlockSites: ['geosite:category-ads-all'],
    });

    choosePreset('Full Proxy');
    fireEvent.click(screen.getByRole('button', { name: 'Apply preset' }));

    expect(routingProfile()).toMatchObject({
      Name: 'Global Proxy',
      GlobalProxy: 'true',
      DirectSites: [],
      DirectIp: [],
      BlockSites: ['geosite:category-ads-all'],
    });
  });

  it('preserves China routing when opting in and clears AdBlock when reapplied after opting out', () => {
    const updateSetting = renderSettings(true);
    choosePreset('China Direct (Bypass-CN)');
    const includeAdblock = screen.getByRole('switch', { name: 'Include AdBlock' });
    fireEvent.click(includeAdblock);
    fireEvent.click(screen.getByRole('button', { name: 'Apply preset' }));

    expect(routingProfile()).toEqual({
      ...chinaProfile,
      BlockSites: ['geosite:category-ads-all'],
    });
    const withAdblock = routingRules();

    fireEvent.click(includeAdblock);
    expect(routingRules()).toBe(withAdblock);
    expect(updateSetting).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByRole('button', { name: 'Apply preset' }));

    expect(updateSetting).toHaveBeenCalledTimes(2);
    expect(routingProfile()).toEqual(chinaProfile);
  });

  it('offers only base presets so AdBlock cannot replace a country preset', () => {
    renderSettings();

    expect(openPresets().map((option) => option.textContent)).toEqual([
      'Iran Bypass',
      'China Direct (Bypass-CN)',
      'Russia Bypass',
      'Full Proxy',
      'Global Bypass Local Network',
      'Disable Routing (happ://routing/off)',
    ]);
  });

  it('disables AdBlock for Off and applies the off link even after opting in', () => {
    const updateSetting = renderSettings();
    const includeAdblock = screen.getByRole('switch', { name: 'Include AdBlock' });
    fireEvent.click(includeAdblock);
    choosePreset('Disable Routing (happ://routing/off)');

    expect((includeAdblock as HTMLButtonElement).disabled).toBe(true);
    expect(updateSetting).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Apply preset' }));

    expect(updateSetting).toHaveBeenCalledExactlyOnceWith({
      subRoutingRules: 'happ://routing/off',
    });
    expect(routingRules()).toBe('happ://routing/off');
  });

  it.each([
    ['iran-bypass', 'Iran Bypass'],
    ['china-direct', 'China Direct (Bypass-CN)'],
    ['russia-bypass', 'Russia Bypass'],
    ['global', 'Full Proxy'],
    ['lan-bypass', 'Global Bypass Local Network'],
  ])('restores stored %s rules with and without AdBlock', (preset, label) => {
    const updateSetting = renderSettings(false, buildHappPresetDeeplink(preset));
    expect(shownPreset()).toBe(label);
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('false');

    fireEvent.change(screen.getByRole('textbox', { name: 'Routing rules' }), {
      target: { value: buildHappPresetDeeplink(preset, true) },
    });
    expect(shownPreset()).toBe(label);
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('true');
    expect(updateSetting).toHaveBeenCalledTimes(1);
  });

  it('restores Russia Bypass with AdBlock on mount', () => {
    renderSettings(false, buildHappPresetDeeplink('russia-bypass', true));

    expect(shownPreset()).toBe('Russia Bypass');
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('true');
  });

  it('restores the preset when the stored rules arrive after mount', () => {
    renderSettings(false, buildHappPresetDeeplink('russia-bypass', true), true);
    expect(shownPreset()).toBe(NO_PRESET);

    fireEvent.click(screen.getByRole('button', { name: 'Load stored' }));

    expect(shownPreset()).toBe('Russia Bypass');
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('true');
  });

  it('restores the disabled routing link with AdBlock unavailable', () => {
    renderSettings(false, 'happ://routing/off');

    expect(shownPreset()).toBe('Disable Routing (happ://routing/off)');
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('false');
    expect(adblockSwitch().disabled).toBe(true);
  });

  it.each([
    ['empty rules', ''],
    ['a remote URL', 'https://example.com/DEFAULT.DEEPLINK'],
    ['a JSON profile', JSON.stringify({ Name: 'Iran Bypass', GlobalProxy: 'true' })],
    [
      'an edited profile that keeps the preset name',
      `happ://routing/onadd/${toBase64Utf8(JSON.stringify({ ...chinaProfile, ProxySites: ['domain:example.com'] }))}`,
    ],
    [
      'a preset link that only adds the profile',
      buildHappPresetDeeplink('iran-bypass').replace('/onadd/', '/add/'),
    ],
  ])('selects no preset for %s and offers nothing to apply', (_, rules) => {
    const updateSetting = renderSettings(false, rules);

    expect(shownPreset()).toBe(NO_PRESET);
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('false');
    expect(applyButton().disabled).toBe(true);
    fireEvent.click(applyButton());
    expect(updateSetting).not.toHaveBeenCalled();
    expect(routingRules()).toBe(rules);
  });

  it('keeps an unapplied choice while other settings change', () => {
    const stored = buildHappPresetDeeplink('russia-bypass');
    const updateSetting = renderSettings(false, stored);
    choosePreset('Full Proxy');
    fireEvent.click(adblockSwitch());
    fireEvent.click(screen.getByRole('button', { name: 'Unrelated edit' }));

    expect(shownPreset()).toBe('Full Proxy');
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('true');
    expect(updateSetting).not.toHaveBeenCalled();
    expect(routingRules()).toBe(stored);
  });

  it('keeps showing the preset that was just applied', () => {
    renderSettings(false, buildHappPresetDeeplink('china-direct', true));
    choosePreset('Russia Bypass');
    fireEvent.click(adblockSwitch());
    fireEvent.click(applyButton());

    expect(routingRules()).toBe(buildHappPresetDeeplink('russia-bypass'));
    expect(shownPreset()).toBe('Russia Bypass');
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('false');
  });

  it('follows manual edits of the routing rules, dropping an unapplied choice', () => {
    renderSettings(false, buildHappPresetDeeplink('russia-bypass', true));
    choosePreset('Full Proxy');
    const rules = screen.getByRole('textbox', { name: 'Routing rules' });

    fireEvent.change(rules, { target: { value: 'happ://routing/onadd/e30=' } });
    expect(shownPreset()).toBe(NO_PRESET);
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('false');

    fireEvent.change(rules, { target: { value: buildHappPresetDeeplink('lan-bypass') } });
    expect(shownPreset()).toBe('Global Bypass Local Network');
  });

  it('follows rules generated by the visual builder', async () => {
    renderSettings(false, buildHappPresetDeeplink('russia-bypass'));
    const generate = async (blockedDomains: string) => {
      fireEvent.click(screen.getByRole('button', { name: /Visual Rule Generator/ }));
      fireEvent.change(await screen.findByLabelText('Blocked Domains (Ad/Malware)'), {
        target: { value: blockedDomains },
      });
      fireEvent.click(screen.getByRole('button', { name: 'Generate Deeplink' }));
    };

    await generate('geosite:category-ads-all');
    expect(shownPreset()).toBe('Russia Bypass');
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('true');

    await generate('domain:ads.example');
    expect(shownPreset()).toBe(NO_PRESET);
    expect(adblockSwitch().getAttribute('aria-checked')).toBe('false');
  });
});
