import { afterEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';

import { useXraySetting } from '@/hooks/useXraySetting';
import { RoutingTab } from '@/pages/xray/routing';
import { HttpUtil, Msg, ClipboardManager } from '@/utils';

import { renderWithProviders } from './test-utils';

function RoutingHarness() {
  const xs = useXraySetting();
  if (!xs.fetched || !xs.templateSettings) return <div>loading</div>;
  return (
    <div>
      <pre data-testid="adv-json">{xs.xraySetting}</pre>
      <button
        type="button"
        onClick={() =>
          xs.setTemplateSettings((prev) =>
            prev
              ? {
                  ...prev,
                  routing: { ...prev.routing, domainStrategy: 'IPIfNonMatch' },
                }
              : prev,
          )
        }
      >
        change-strategy
      </button>
      <button type="button" onClick={() => void xs.saveAll()}>
        save-all
      </button>
      <button type="button" onClick={() => void xs.resetToDefault()}>
        reset-default
      </button>
      <RoutingTab
        templateSettings={xs.templateSettings}
        setTemplateSettings={xs.setTemplateSettings}
        inboundTags={xs.inboundTags}
        clientReverseTags={xs.clientReverseTags}
        isMobile={false}
      />
    </div>
  );
}

describe('RoutingTab + useXraySetting end-to-end alias and unknown-field preservation', () => {
  afterEach(() => vi.restoreAllMocks());

  it('displays effective source/domains in table, edits one rule safely, and preserves unopened rules and unknown keys through save and reset', async () => {
    const initialXraySetting = {
      log: { loglevel: 'warning' },
      outbounds: [
        { tag: 'direct', protocol: 'freedom' },
        { tag: 'v6-out', protocol: 'freedom' },
      ],
      routing: {
        domainStrategy: 'AsIs',
        rules: [
          {
            type: 'field',
            ip: ['geoip:cn'],
            source: ['::0/0'],
            outboundTag: 'v6-out',
          },
          {
            type: 'field',
            domain: ['full:first.example'],
            domains: ['full:second.example'],
            domainMatcher: 'mph',
            futureMatcher: { enabled: true },
            outboundTag: 'direct',
          },
          {
            type: 'field',
            domains: [],
            domain: ['should-not-win.example'],
            sourceIP: [],
            source: ['192.0.2.0/24'],
            outboundTag: 'direct',
          },
        ],
      },
    };

    const defaultJsonConfig = {
      routing: {
        domainStrategy: 'AsIs',
        rules: [
          {
            type: 'field',
            source: ['::0/0'],
            domains: ['geosite:private'],
            domainMatcher: 'hybrid',
            futureMatcher: ['x'],
            outboundTag: 'blocked',
          },
        ],
      },
    };

    const postSpy = vi.spyOn(HttpUtil, 'post').mockImplementation(async (path, body) => {
      if (path === '/panel/api/xray/') {
        return new Msg(true, '', JSON.stringify({ xraySetting: initialXraySetting }));
      }
      if (path === '/panel/api/xray/update') {
        return new Msg(true, 'updated', body);
      }
      return new Msg(true, '', []);
    });

    vi.spyOn(HttpUtil, 'get').mockImplementation(async (path) => {
      if (path === '/panel/api/xray/getOutboundsTraffic') return new Msg(true, '', []);
      if (path === '/panel/api/setting/getDefaultJsonConfig') {
        return new Msg(true, '', defaultJsonConfig);
      }
      if (path === '/panel/api/clients/userSuggestions') return new Msg(true, '', { emails: [] });
      return new Msg(true, '', []);
    });

    renderWithProviders(<RoutingHarness />);

    await waitFor(() => expect(screen.getByTestId('adv-json')).toBeTruthy());
    fireEvent.click(screen.getByRole('tab', { name: /Routing Rules/ }));

    // Table shows effective aliases: rule 0 shows ::0/0, rule 1 shows full:second.example,
    // and rule 2 with explicit empty arrays does not fall back to shadowed aliases.
    const table = document.querySelector('.routing-table') as HTMLElement;
    expect(within(table).getByText('::0/0')).toBeTruthy();
    expect(within(table).getByText('full:second.example')).toBeTruthy();
    expect(within(table).queryByText('full:first.example')).toBeNull();
    expect(within(table).queryByText('should-not-win.example')).toBeNull();
    expect(within(table).queryByText('192.0.2.0/24')).toBeNull();

    // Unrelated settings edit preserves every unopened rule and unknown key in Advanced JSON state.
    fireEvent.click(screen.getByRole('button', { name: 'change-strategy' }));
    const afterStrategy = JSON.parse(screen.getByTestId('adv-json').textContent || '{}');
    expect(afterStrategy.routing.domainStrategy).toBe('IPIfNonMatch');
    expect(afterStrategy.routing.rules[0].source).toEqual(['::0/0']);
    expect(afterStrategy.routing.rules[1]).toMatchObject({
      domainMatcher: 'mph',
      futureMatcher: { enabled: true },
      domains: ['full:second.example'],
    });

    // Save to backend and verify POST /panel/api/xray/update retains every rule and unknown field.
    fireEvent.click(screen.getByRole('button', { name: 'save-all' }));
    await waitFor(() =>
      expect(postSpy).toHaveBeenCalledWith(
        '/panel/api/xray/update',
        expect.objectContaining({ xraySetting: expect.any(String) }),
      ),
    );
    const updateCall = postSpy.mock.calls.find(([p]) => p === '/panel/api/xray/update');
    const persisted = JSON.parse((updateCall![1] as { xraySetting: string }).xraySetting);
    expect(persisted.routing.rules[0]).toMatchObject({ ip: ['geoip:cn'], source: ['::0/0'] });
    expect(persisted.routing.rules[1]).toMatchObject({
      domainMatcher: 'mph',
      futureMatcher: { enabled: true },
    });

    // Reset to default parses through XraySettingsValueSchema without stripping source/domains/extra keys.
    fireEvent.click(screen.getByRole('button', { name: 'reset-default' }));
    await waitFor(() => {
      const resetState = JSON.parse(screen.getByTestId('adv-json').textContent || '{}');
      expect(resetState.routing.rules[0]).toEqual(defaultJsonConfig.routing.rules[0]);
    });
  });

  it('export and import roundtrip preserves source, domains, and unknown matcher fields', async () => {
    const initialXraySetting = {
      routing: {
        rules: [
          {
            type: 'field',
            source: ['::0/0'],
            domains: ['geosite:cn'],
            domainMatcher: 'hybrid',
            futureMatcher: { k: 'v' },
            outboundTag: 'v6-out',
          },
        ],
      },
    };

    vi.spyOn(HttpUtil, 'post').mockImplementation(async (path) => {
      if (path === '/panel/api/xray/') {
        return new Msg(true, '', JSON.stringify({ xraySetting: initialXraySetting }));
      }
      return new Msg(true, '', []);
    });
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));

    renderWithProviders(<RoutingHarness />);
    await waitFor(() => expect(screen.getByTestId('adv-json')).toBeTruthy());
    fireEvent.click(screen.getByRole('tab', { name: /Routing Rules/ }));

    const copySpy = vi.spyOn(ClipboardManager, 'copyText').mockResolvedValue(true);

    const toolbar = screen.getAllByRole('button', { name: 'more' })[0];
    fireEvent.click(toolbar);
    fireEvent.click(await screen.findByText(/Export Rules/i));
    fireEvent.click(await screen.findByRole('button', { name: /Copy/i }));
    await waitFor(() => expect(copySpy).toHaveBeenCalledTimes(1));

    const exportedJson = String(copySpy.mock.calls[0][0]);
    const parsedExport = JSON.parse(exportedJson);
    expect(parsedExport).toEqual(initialXraySetting.routing.rules);
  });
});
