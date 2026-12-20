import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { EditorView } from '@codemirror/view';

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

    // Edit row 0 (the reporter's source + ip rule) via the table modal, change only outboundTag,
    // and verify source restriction and ip are preserved while other rows and strategy edits stay intact.
    const editButtons = within(table).getAllByRole('button', { name: /^edit$/i });
    fireEvent.click(editButtons[0]);
    const dialog = await screen.findByRole('dialog');
    const dialogComboboxes = within(dialog).getAllByRole('combobox');
    const outboundSelect = dialogComboboxes[dialogComboboxes.length - 2];
    fireEvent.mouseDown(outboundSelect);
    const directOptions = await screen.findAllByText('direct', {
      selector: '.ant-select-item-option-content',
    });
    fireEvent.click(directOptions[directOptions.length - 1]);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save Changes' }));

    // Unrelated settings edit preserves every unopened rule and unknown key in Advanced JSON state.
    fireEvent.click(screen.getByRole('button', { name: 'change-strategy' }));
    const afterStrategy = JSON.parse(screen.getByTestId('adv-json').textContent || '{}');
    expect(afterStrategy.routing.domainStrategy).toBe('IPIfNonMatch');
    expect(afterStrategy.routing.rules[0]).toMatchObject({
      ip: ['geoip:cn'],
      sourceIP: ['::0/0'],
      outboundTag: 'direct',
    });
    expect(afterStrategy.routing.rules[0]).not.toHaveProperty('source');
    expect(afterStrategy.routing.rules[1]).toMatchObject({
      domainMatcher: 'mph',
      futureMatcher: { enabled: true },
      domains: ['full:second.example'],
    });

    // Save to backend and verify POST /panel/api/xray/update retains updated row 0 and unopened row 1.
    fireEvent.click(screen.getByRole('button', { name: 'save-all' }));
    await waitFor(() =>
      expect(postSpy).toHaveBeenCalledWith(
        '/panel/api/xray/update',
        expect.objectContaining({ xraySetting: expect.any(String) }),
      ),
    );
    const updateCall = postSpy.mock.calls.find(([p]) => p === '/panel/api/xray/update');
    const persisted = JSON.parse((updateCall![1] as { xraySetting: string }).xraySetting);
    expect(persisted.routing.rules[0]).toMatchObject({
      ip: ['geoip:cn'],
      sourceIP: ['::0/0'],
      outboundTag: 'direct',
    });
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

  it('export and import roundtrip preserves source, domains, regexp matchers, and unknown matcher fields', async () => {
    const initialXraySetting = {
      routing: {
        rules: [
          {
            type: 'field',
            source: ['::0/0'],
            domains: ['regexp:^a{1,3}[.]example$', 'geosite:cn'],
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

    // Close export modal, then invoke Import Rules with the exported JSON and confirm round-trip.
    const exportDialog = await screen.findByRole('dialog');
    fireEvent.click(within(exportDialog).getByRole('button', { name: /close/i }));

    fireEvent.click(toolbar);
    fireEvent.click(await screen.findByText(/Import Rules/i));
    const importTitle = await screen.findByText('Import Rules', { selector: '.ant-modal-title' });
    const importDialog = importTitle.closest('[role="dialog"]') as HTMLElement;
    expect(importDialog).toBeTruthy();
    const content = within(importDialog).getByRole('textbox', { name: 'JSON editor' });
    const editor = EditorView.findFromDOM(content);
    expect(editor).toBeTruthy();
    act(() => {
      editor!.dispatch({
        changes: { from: 0, to: editor!.state.doc.length, insert: exportedJson },
      });
    });
    fireEvent.click(within(importDialog).getByRole('button', { name: /Import Rules/i }));

    await waitFor(() => {
      const stateAfterImport = JSON.parse(screen.getByTestId('adv-json').textContent || '{}');
      expect(stateAfterImport.routing.rules).toHaveLength(2);
      expect(stateAfterImport.routing.rules[1]).toEqual(initialXraySetting.routing.rules[0]);
    });
  });
});
