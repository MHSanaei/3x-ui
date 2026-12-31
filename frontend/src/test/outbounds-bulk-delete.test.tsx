import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { useMemo, useState } from 'react';
import { describe, expect, it, vi } from 'vitest';

import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';
import type { SetTemplate, XraySettingsValue } from '@/hooks/useXraySetting';

import { renderWithProviders } from './test-utils';

vi.mock('@/components/form/JsonEditor', () => ({
  default: ({ value, onChange }: { value: string; onChange: (value: string) => void }) => (
    <textarea
      aria-label="json-editor"
      value={value}
      onChange={(event) => onChange(event.target.value)}
    />
  ),
}));

const settings = {
  outbounds: [
    { tag: 'proxy-a', protocol: 'vmess' },
    { tag: '_bl_bal1', protocol: 'loopback' },
    { tag: 'proxy-b', protocol: 'vmess' },
    { tag: 'proxy-c', protocol: 'vmess' },
  ],
  routing: {
    rules: [
      { type: 'field', outboundTag: 'proxy-a' },
      { type: 'field', outboundTag: 'proxy-c' },
    ],
    balancers: [],
  },
} as unknown as XraySettingsValue;

interface HarnessControl {
  current: XraySettingsValue;
  setSettings: (next: XraySettingsValue | ((prev: XraySettingsValue) => XraySettingsValue)) => void;
  setIsMobile: (mobile: boolean) => void;
  apply: ReturnType<typeof vi.fn>;
}

function renderTab(initial: XraySettingsValue = settings): HarnessControl {
  const control = {} as HarnessControl;
  function Harness() {
    const [value, setValue] = useState<XraySettingsValue>(initial);
    const [isMobile, setIsMobile] = useState(false);
    const apply = useMemo(
      () =>
        vi.fn((next: Parameters<SetTemplate>[0]) => {
          setValue((prev) => {
            const resolved = typeof next === 'function' ? next(prev) : next;
            return (resolved ?? prev) as XraySettingsValue;
          });
        }),
      [],
    );
    control.current = value;
    control.setSettings = setValue;
    control.setIsMobile = setIsMobile;
    control.apply = apply;
    return (
      <OutboundsTab
        templateSettings={value}
        setTemplateSettings={apply as never}
        outboundsTraffic={[]}
        outboundTestStates={{}}
        testingAll={false}
        inboundTags={[]}
        isMobile={isMobile}
        onResetTraffic={vi.fn()}
        onTest={vi.fn()}
        onTestAll={vi.fn()}
        onShowWarp={vi.fn()}
        onShowNord={vi.fn()}
        onShowPia={vi.fn()}
      />
    );
  }
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  renderWithProviders(
    <QueryClientProvider client={queryClient}>
      <Harness />
    </QueryClientProvider>,
  );
  return control;
}

function rowByTag(tag: string): HTMLElement {
  const row = Array.from(document.querySelectorAll('tr.ant-table-row')).find((candidate) =>
    within(candidate as HTMLElement).queryByText(tag),
  );
  if (!row) throw new Error(`row ${tag} not found`);
  return row as HTMLElement;
}

function checkboxOf(tag: string): HTMLInputElement {
  return within(rowByTag(tag)).getByRole('checkbox') as HTMLInputElement;
}

async function openBulkDialog(): Promise<HTMLElement> {
  fireEvent.click(screen.getByRole('button', { name: /Delete selected/ }));
  return screen.findByRole('dialog');
}

function dialogButton(dialog: HTMLElement, name: string): HTMLButtonElement {
  return within(dialog).getByRole('button', { name }) as HTMLButtonElement;
}

function outboundTags(value: XraySettingsValue): string[] {
  return ((value.outbounds || []) as { tag?: string }[]).map((outbound) => outbound.tag ?? '');
}

describe('OutboundsTab bulk delete', () => {
  it('deletes the selected outbounds in one atomic draft update', async () => {
    const control = renderTab();

    expect(screen.queryByRole('button', { name: /Delete selected/ })).toBeNull();

    const rows = document.querySelectorAll('tr.ant-table-row');
    expect(rows.length).toBe(3);
    fireEvent.click(within(rows[0] as HTMLElement).getByRole('checkbox'));
    fireEvent.click(within(rows[2] as HTMLElement).getByRole('checkbox'));
    expect(screen.getByText('2 selected')).toBeTruthy();

    const snapshot = control.current;
    const dialog = await openBulkDialog();
    expect(within(dialog).getAllByText('Delete 2 outbounds?').length).toBeGreaterThan(0);
    fireEvent.click(dialogButton(dialog, 'Delete'));

    await waitFor(() => expect(control.apply).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(outboundTags(control.current)).toEqual(['_bl_bal1', 'proxy-b']));
    expect(control.current.routing!.rules).toEqual([]);
    expect(control.current).not.toBe(snapshot);
    expect(settings.outbounds).toHaveLength(4);

    const updater = control.apply.mock.calls[0][0] as (
      prev: XraySettingsValue | null,
    ) => XraySettingsValue | null;
    const next = updater(snapshot) as XraySettingsValue;
    expect(outboundTags(next)).toEqual(['_bl_bal1', 'proxy-b']);
    expect(next.routing!.rules).toEqual([]);
  });

  it('rejects replacements that are not the exact confirmed snapshot', async () => {
    const control = renderTab();
    fireEvent.click(checkboxOf('proxy-a'));
    const snapshot = control.current;
    const dialog = await openBulkDialog();
    fireEvent.click(dialogButton(dialog, 'Delete'));

    await waitFor(() => expect(control.apply).toHaveBeenCalledTimes(1));
    const updater = control.apply.mock.calls[0][0] as (
      prev: XraySettingsValue | null,
    ) => XraySettingsValue | null;

    const reordered = {
      ...snapshot,
      outbounds: [...snapshot.outbounds!].reverse(),
    } as XraySettingsValue;
    expect(updater(reordered)).toBe(reordered);

    const routingOnly = {
      ...snapshot,
      routing: { ...snapshot.routing, domainStrategy: 'IPIfNonMatch' },
    } as XraySettingsValue;
    expect(updater(routingOnly)).toBe(routingOnly);

    const deepEqual = JSON.parse(JSON.stringify(snapshot)) as XraySettingsValue;
    expect(deepEqual).not.toBe(snapshot);
    expect(updater(deepEqual)).toBe(deepEqual);

    const next = updater(snapshot) as XraySettingsValue;
    expect(outboundTags(next)).toEqual(['_bl_bal1', 'proxy-b', 'proxy-c']);
  });

  it('keeps the selected tag when a local reorder happens before confirmation', async () => {
    const control = renderTab();
    fireEvent.click(checkboxOf('proxy-b'));
    expect(screen.getByText('1 selected')).toBeTruthy();

    const original = control.current;
    fireEvent.click(within(rowByTag('proxy-b')).getByRole('button', { name: 'more' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: /Move to top/ }));

    await waitFor(() => expect(control.apply).toHaveBeenCalledTimes(1));
    const reorder = control.apply.mock.calls[0][0] as (
      prev: XraySettingsValue | null,
    ) => XraySettingsValue | null;

    const reordered = reorder(original) as XraySettingsValue;
    expect(outboundTags(reordered)).toEqual(['proxy-b', 'proxy-a', '_bl_bal1', 'proxy-c']);

    const newer = {
      ...original,
      routing: { ...original.routing, domainStrategy: 'IPIfNonMatch' },
    } as XraySettingsValue;
    expect(reorder(newer)).toBe(newer);

    const deepEqual = JSON.parse(JSON.stringify(original)) as XraySettingsValue;
    expect(deepEqual).not.toBe(original);
    expect(reorder(deepEqual)).toBe(deepEqual);

    expect(screen.getByText('1 selected')).toBeTruthy();
    control.apply.mockClear();

    const snapshot = control.current;
    const dialog = await openBulkDialog();
    fireEvent.click(dialogButton(dialog, 'Delete'));
    await waitFor(() => expect(control.apply).toHaveBeenCalledTimes(1));
    await waitFor(() =>
      expect(outboundTags(control.current)).toEqual(['proxy-a', '_bl_bal1', 'proxy-c']),
    );
    const updater = control.apply.mock.calls[0][0] as (
      prev: XraySettingsValue | null,
    ) => XraySettingsValue | null;
    const next = updater(snapshot) as XraySettingsValue;
    expect(outboundTags(next)).toEqual(['proxy-a', '_bl_bal1', 'proxy-c']);
  });

  it('invalidates the confirmation when the template is reordered', async () => {
    const control = renderTab();
    fireEvent.click(checkboxOf('proxy-a'));
    const dialog = await openBulkDialog();

    act(() => {
      control.setSettings((prev) => ({
        ...prev,
        outbounds: [prev.outbounds![2], prev.outbounds![0], prev.outbounds![1], prev.outbounds![3]],
      }));
    });

    expect(screen.getByText(/The outbound list changed/)).toBeTruthy();
    expect(dialogButton(dialog, 'Delete').disabled).toBe(true);
    expect(control.apply).not.toHaveBeenCalled();
    fireEvent.click(dialogButton(dialog, 'Cancel'));
  });

  it('invalidates the confirmation when the template is replaced with the same tags', async () => {
    const control = renderTab();
    fireEvent.click(checkboxOf('proxy-a'));
    const dialog = await openBulkDialog();

    act(() => {
      control.setSettings((prev) => ({
        ...prev,
        outbounds: prev.outbounds!.map((outbound) => ({ ...outbound })),
      }));
    });

    expect(screen.getByText(/The outbound list changed/)).toBeTruthy();
    expect(dialogButton(dialog, 'Delete').disabled).toBe(true);
    expect(control.apply).not.toHaveBeenCalled();
    fireEvent.click(dialogButton(dialog, 'Cancel'));
  });

  it('invalidates the confirmation for routing-only changes', async () => {
    const control = renderTab();
    fireEvent.click(checkboxOf('proxy-a'));
    const dialog = await openBulkDialog();

    act(() => {
      control.setSettings((prev) => ({
        ...prev,
        routing: { ...prev.routing, domainStrategy: 'IPIfNonMatch' },
      }));
    });

    expect(screen.getByText(/The outbound list changed/)).toBeTruthy();
    expect(dialogButton(dialog, 'Delete').disabled).toBe(true);
    expect(control.apply).not.toHaveBeenCalled();
    fireEvent.click(dialogButton(dialog, 'Cancel'));
  });

  it('clears selection when external updates remove and re-add a tag', async () => {
    const control = renderTab();
    fireEvent.click(checkboxOf('proxy-a'));
    expect(screen.getByText('1 selected')).toBeTruthy();

    act(() => {
      control.setSettings((prev) => ({
        ...prev,
        outbounds: prev.outbounds!.filter((outbound) => outbound.tag !== 'proxy-a'),
      }));
    });
    await waitFor(() =>
      expect(screen.queryByRole('button', { name: /Delete selected/ })).toBeNull(),
    );

    act(() => {
      control.setSettings((prev) => ({
        ...prev,
        outbounds: [...prev.outbounds!, { tag: 'proxy-a', protocol: 'vmess' }],
      }));
    });
    expect(checkboxOf('proxy-a').checked).toBe(false);
    expect(screen.queryByRole('button', { name: /Delete selected/ })).toBeNull();
  });

  it('does not preselect a different outbound that reuses a selected tag', async () => {
    const control = renderTab();
    fireEvent.click(checkboxOf('proxy-a'));

    act(() => {
      control.setSettings((prev) => ({
        ...prev,
        outbounds: prev.outbounds!.map((outbound) =>
          outbound.tag === 'proxy-a' ? { tag: 'proxy-a', protocol: 'vless' } : outbound,
        ),
      }));
    });

    expect(checkboxOf('proxy-a').checked).toBe(false);
    expect(screen.queryByRole('button', { name: /Delete selected/ })).toBeNull();
  });

  it('handles null and malformed outbound entries when selecting', () => {
    renderTab({
      outbounds: [
        null,
        undefined,
        'broken',
        42,
        { tag: 42, protocol: 'vmess' },
        { tag: 'ok', protocol: 'vmess' },
      ],
      routing: { rules: [], balancers: [] },
    } as unknown as XraySettingsValue);

    const rows = Array.from(document.querySelectorAll<HTMLElement>('tr.ant-table-row'));
    expect(rows).toHaveLength(6);
    for (const row of rows.slice(0, 5)) {
      expect((within(row).getByRole('checkbox') as HTMLInputElement).disabled).toBe(true);
    }
    fireEvent.click(within(rows[5]).getByRole('checkbox'));
    expect(screen.getByText('1 selected')).toBeTruthy();
  });

  it('accepts padded tags exactly and rejects blank tags', () => {
    renderTab({
      outbounds: [
        { tag: ' proxy ', protocol: 'vmess' },
        { tag: '   ', protocol: 'vmess' },
      ],
      routing: { rules: [], balancers: [] },
    } as unknown as XraySettingsValue);

    const rows = Array.from(document.querySelectorAll<HTMLElement>('tr.ant-table-row'));
    expect((within(rows[1]).getByRole('checkbox') as HTMLInputElement).disabled).toBe(true);
    fireEvent.click(within(rows[0]).getByRole('checkbox'));
    expect(screen.getByText('1 selected')).toBeTruthy();
  });

  it('disables duplicate tags and leaves them out of select-all', () => {
    renderTab({
      outbounds: [
        { tag: 'unique', protocol: 'vmess' },
        { tag: '_bl_bal1', protocol: 'loopback' },
        { protocol: 'freedom' },
        { tag: 'dupe', protocol: 'vmess' },
        { tag: 'dupe', protocol: 'vless' },
      ],
      routing: { rules: [], balancers: [] },
    } as unknown as XraySettingsValue);

    const header = document.querySelector(
      'th.ant-table-selection-column input[type="checkbox"]',
    ) as HTMLInputElement;
    fireEvent.click(header);
    expect(screen.getByText('1 selected')).toBeTruthy();
    expect(checkboxOf('unique').checked).toBe(true);
    expect(checkboxOf('dupe').disabled).toBe(true);
  });

  it('drops a selection when import introduces a duplicate tag', async () => {
    const control = renderTab();
    fireEvent.click(checkboxOf('proxy-a'));
    expect(screen.getByText('1 selected')).toBeTruthy();

    const toolbarMore = screen
      .getAllByRole('button', { name: 'more' })
      .find((button) => button.textContent?.trim() === 'more');
    expect(toolbarMore).toBeTruthy();
    fireEvent.click(toolbarMore!);
    fireEvent.click(await screen.findByRole('menuitem', { name: /Import Outbounds/ }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText('json-editor'), {
      target: {
        value: JSON.stringify([{ tag: 'proxy-a', protocol: 'vless', enabled: false }]),
      },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Import Outbounds' }));

    await waitFor(() => expect(screen.queryByText('1 selected')).toBeNull());
    const duplicateRows = Array.from(document.querySelectorAll('tr.ant-table-row')).filter((row) =>
      within(row as HTMLElement).queryByText('proxy-a'),
    );
    expect(duplicateRows).toHaveLength(2);
    for (const row of duplicateRows) {
      expect((within(row as HTMLElement).getByRole('checkbox') as HTMLInputElement).disabled).toBe(
        true,
      );
    }
    expect(control.apply).toHaveBeenCalledTimes(1);
  });

  it('cancels without mutating the template', async () => {
    const control = renderTab();
    fireEvent.click(checkboxOf('proxy-a'));
    const dialog = await openBulkDialog();
    fireEvent.click(dialogButton(dialog, 'Cancel'));
    expect(control.apply).not.toHaveBeenCalled();
    expect(dialogButton(dialog, 'Delete').disabled).toBe(false);
  });

  it('hides desktop controls on mobile and does not reopen the old confirmation', async () => {
    const control = renderTab();
    fireEvent.click(checkboxOf('proxy-a'));
    expect(screen.getByRole('button', { name: /Delete selected/ })).toBeTruthy();
    await openBulkDialog();
    act(() => control.setIsMobile(true));
    expect(screen.queryByRole('button', { name: /Delete selected/ })).toBeNull();
    expect(screen.queryByRole('dialog')).toBeNull();
    act(() => control.setIsMobile(false));
    expect(screen.queryByRole('dialog')).toBeNull();
  });
});

describe('OutboundsTab import', () => {
  async function importText(value: string) {
    fireEvent.click(
      screen
        .getAllByRole('button', { name: 'more' })
        .find((button) => button.textContent?.trim() === 'more')!,
    );
    fireEvent.click(await screen.findByText('Import Outbounds'));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText('json-editor'), { target: { value } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Import Outbounds' }));
  }

  it.each([
    { name: 'a tag that is taken', list: [{ tag: 'new' }, { tag: 'proxy-a' }], says: /: proxy-a$/ },
    { name: 'a tag it holds twice', list: [{ tag: 'new' }, { tag: 'new' }], says: /: new$/ },
    { name: 'an entry that is no outbound', list: [{ tag: 'new' }, null], says: /^Invalid JSON/ },
  ])('refuses a list with $name', async ({ list, says }) => {
    const control = renderTab();
    await importText(JSON.stringify(list));
    expect(await screen.findByText(says)).toBeTruthy();
    expect(control.apply).not.toHaveBeenCalled();
  });

  it('leaves out the balancer loopbacks an exported list carries', async () => {
    const control = renderTab();
    await importText(
      JSON.stringify({ outbounds: [{ tag: '_bl_bal1', protocol: 'loopback' }, { tag: 'new' }] }),
    );
    await waitFor(() =>
      expect(outboundTags(control.current)).toEqual([
        'proxy-a',
        '_bl_bal1',
        'proxy-b',
        'proxy-c',
        'new',
      ]),
    );
  });
});
