import '@testing-library/jest-dom/vitest';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { useState } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import { HttpUtil, Msg } from '@/utils';
import GroupsPage from '@/pages/groups/GroupsPage';
import HostList from '@/pages/hosts/HostList';
import NodeList from '@/pages/nodes/NodeList';
import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';
import RoutingTab from '@/pages/xray/routing/RoutingTab';
import type { HostRecord } from '@/api/queries/useHostsQuery';
import type { InboundOption } from '@/schemas/client';
import type { NodeRecord } from '@/schemas/node';
import type { XraySettingsValue } from '@/hooks/useXraySetting';
import { makeTestQueryClient, renderWithProviders } from './test-utils';
import { installPointerEvents, pointAt } from './pointer-events';
import { withMatches } from './match-media';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/pages/groups/HostGroupSelect', () => ({ default: () => null }));

function pageSizeClient(pageSize: number) {
  const client = makeTestQueryClient();
  client.setQueryData(keys.settings.defaults(), { pageSize });
  return client;
}

function goToPage(page: number) {
  const item = document.querySelector(`.ant-pagination-item-${page}`);
  const target = item?.querySelector('a, button') ?? item;
  if (!target) throw new Error(`pagination item ${page} missing`);
  fireEvent.click(target);
}

const noop = () => {};

describe('panel Pagination Size on remaining list pages', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('paginates Groups with the panel page size', async () => {
    const groups = Array.from({ length: 5 }, (_, i) => ({
      id: i + 1,
      name: `Group ${i + 1}`,
      clientCount: i,
      hostGroupIds: [],
      trafficUsed: 0,
      up: 0,
      down: 0,
    }));
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) =>
      url === '/panel/api/clients/groups' ? new Msg(true, '', groups) : new Msg(true, '', []),
    );

    renderWithProviders(
      <MemoryRouter>
        <GroupsPage />
      </MemoryRouter>,
      { queryClient: pageSizeClient(2) },
    );

    await screen.findByText('Group 1');
    expect(screen.getByText('Group 2')).toBeVisible();
    expect(screen.queryByText('Group 3')).toBeNull();
    goToPage(2);
    await screen.findByText('Group 3');
    expect(screen.getByText('Group 4')).toBeVisible();
    expect(screen.queryByText('Group 1')).toBeNull();
  });

  it('paginates Groups cards on mobile', async () => {
    const nativeMatchMedia = window.matchMedia;
    vi.spyOn(window, 'matchMedia').mockImplementation((query) =>
      withMatches(nativeMatchMedia(query), query === '(max-width: 768px)'),
    );
    const groups = Array.from({ length: 4 }, (_, i) => ({
      id: i + 1,
      name: `Group ${i + 1}`,
      clientCount: 0,
      hostGroupIds: [],
      trafficUsed: 0,
      up: 0,
      down: 0,
    }));
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) =>
      url === '/panel/api/clients/groups' ? new Msg(true, '', groups) : new Msg(true, '', []),
    );
    renderWithProviders(
      <MemoryRouter>
        <GroupsPage />
      </MemoryRouter>,
      { queryClient: pageSizeClient(2) },
    );
    await screen.findByText('Group 1');
    expect(document.querySelectorAll('.group-card')).toHaveLength(2);
    goToPage(2);
    expect(await screen.findByText('Group 3')).toBeVisible();
    expect(document.querySelectorAll('.group-card')).toHaveLength(2);
    expect(screen.queryByText('Group 1')).toBeNull();
  });

  it('paginates Nodes, keeps page controls after filtering, and resets to page one', async () => {
    const nodes: NodeRecord[] = Array.from({ length: 5 }, (_, i) => ({
      id: i + 1,
      name: `Node ${i + 1}`,
      guid: `guid-${i + 1}`,
      transitive: false,
      enable: true,
      status: 'online',
    }));
    renderWithProviders(
      <NodeList
        nodes={nodes}
        selectedIds={[]}
        onSelectionChange={noop}
        onAdd={noop}
        onMtls={noop}
        onEdit={noop}
        onDelete={noop}
        onProbe={noop}
        onToggleEnable={noop}
        onUpdateNode={noop}
        onUpdateSelected={noop}
        onRestart={noop}
      />,
      { queryClient: pageSizeClient(2) },
    );

    expect(screen.getByText('Node 1')).toBeVisible();
    expect(screen.queryByText('Node 3')).toBeNull();
    goToPage(2);
    expect(await screen.findByText('Node 3')).toBeVisible();
    expect(screen.queryByText('Node 1')).toBeNull();

    const search = screen.getByRole('searchbox');
    fireEvent.change(search, { target: { value: 'Node 5' } });
    expect(await screen.findByText('Node 5')).toBeVisible();
    fireEvent.change(search, { target: { value: '' } });
    expect(await screen.findByText('Node 1')).toBeVisible();
    expect(screen.queryByText('Node 3')).toBeNull();
  });

  it('paginates Hosts and keeps move actions addressed to the global position', async () => {
    const hosts: HostRecord[] = [0, 1, 2].map((i) => ({
      groupId: `host-${i + 1}`,
      remark: `Host ${i + 1}`,
      sortOrder: i,
      inboundIds: [],
      hosts: ['example.com'],
      tags: [],
    })) as HostRecord[];
    const inboundOptions: InboundOption[] = [];
    const onMove = vi.fn();
    renderWithProviders(
      <HostList
        hosts={hosts}
        inboundOptions={inboundOptions}
        loading={false}
        isMobile={false}
        selectedGroupIds={[]}
        onSelectionChange={noop}
        onAdd={noop}
        onEdit={noop}
        onDelete={noop}
        onToggleEnable={noop}
        onMove={onMove}
        onReorder={noop}
        onBulkEnable={noop}
        onBulkDelete={noop}
      />,
      { queryClient: pageSizeClient(2) },
    );

    const rows = () => [...document.querySelectorAll('.hosts-card tr.ant-table-row')];
    expect(rows().map((row) => row.getAttribute('data-row-key'))).toEqual(['host-1', 'host-2']);
    goToPage(2);
    await waitFor(() =>
      expect(rows().map((row) => row.getAttribute('data-row-key'))).toEqual(['host-3']),
    );
    const row = rows()[0] as HTMLElement;
    const moveUp = within(row).getByRole('button', { name: /move up/i });
    expect(moveUp).toBeEnabled();
    fireEvent.click(moveUp);
    expect(onMove).toHaveBeenCalledWith(hosts[2], 'up');
  });

  it('keeps Hosts selections made on different pages', async () => {
    const hosts: HostRecord[] = [0, 1, 2].map((i) => ({
      groupId: `host-${i + 1}`,
      remark: `Host ${i + 1}`,
      sortOrder: i,
      inboundIds: [],
      hosts: ['example.com'],
      tags: [],
    })) as HostRecord[];
    function HostSelectionHarness() {
      const [selected, setSelected] = useState<string[]>([]);
      return (
        <>
          <HostList
            hosts={hosts}
            inboundOptions={[]}
            loading={false}
            isMobile={false}
            selectedGroupIds={selected}
            onSelectionChange={setSelected}
            onAdd={noop}
            onEdit={noop}
            onDelete={noop}
            onToggleEnable={noop}
            onMove={noop}
            onReorder={noop}
            onBulkEnable={noop}
            onBulkDelete={noop}
          />
          <output data-testid="host-selection">{selected.join(',')}</output>
        </>
      );
    }
    renderWithProviders(<HostSelectionHarness />, { queryClient: pageSizeClient(2) });
    const rows = () => [...document.querySelectorAll('.hosts-card tr.ant-table-row')];
    fireEvent.click(within(rows()[0] as HTMLElement).getByRole('checkbox'));
    expect(screen.getByTestId('host-selection').textContent).toBe('host-1');
    goToPage(2);
    expect(await screen.findByText('Host 3')).toBeVisible();
    fireEvent.click(within(rows()[0] as HTMLElement).getByRole('checkbox'));
    expect(screen.getByTestId('host-selection').textContent).toBe('host-1,host-3');
    goToPage(1);
    await waitFor(() =>
      expect((rows()[0] as HTMLElement).querySelector('input[type="checkbox"]')).toBeChecked(),
    );
  });

  it('paginates Host cards on mobile and addresses the global move action', async () => {
    const hosts: HostRecord[] = [0, 1, 2].map((i) => ({
      groupId: `host-${i + 1}`,
      remark: `Host ${i + 1}`,
      sortOrder: i,
      inboundIds: [],
      hosts: ['example.com'],
      tags: [],
    })) as HostRecord[];
    const onMove = vi.fn();
    renderWithProviders(
      <HostList
        hosts={hosts}
        inboundOptions={[]}
        loading={false}
        isMobile
        selectedGroupIds={[]}
        onSelectionChange={noop}
        onAdd={noop}
        onEdit={noop}
        onDelete={noop}
        onToggleEnable={noop}
        onMove={onMove}
        onReorder={noop}
        onBulkEnable={noop}
        onBulkDelete={noop}
      />,
      { queryClient: pageSizeClient(2) },
    );
    const cards = () => [...document.querySelectorAll('.host-card')];
    expect(cards()).toHaveLength(2);
    goToPage(2);
    await waitFor(() => expect(cards()).toHaveLength(1));
    expect(cards()[0].textContent).toContain('Host 3');
    fireEvent.click(
      within(cards()[0] as HTMLElement).getByRole('button', { name: /more: host 3/i }),
    );
    fireEvent.click(await screen.findByRole('menuitem', { name: /move up/i }));
    expect(onMove).toHaveBeenCalledWith(hosts[2], 'up');
  });

  it('paginates Outbounds and addresses actions to the real visible index', async () => {
    const settings = {
      outbounds: ['a', 'b', 'c', 'd', 'e'].map((tag) => ({ tag, protocol: 'freedom' })),
      routing: { rules: [], balancers: [] },
    } as unknown as XraySettingsValue;
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', {}));
    renderWithProviders(
      <OutboundsTab
        templateSettings={settings}
        setTemplateSettings={noop}
        outboundsTraffic={[]}
        outboundTestStates={{}}
        testingAll={false}
        inboundTags={[]}
        isMobile={false}
        onResetTraffic={noop}
        onTest={noop}
        onTestAll={noop}
        onShowWarp={noop}
        onShowNord={noop}
        onShowPia={noop}
      />,
      { queryClient: pageSizeClient(2) },
    );

    const rows = () => [...document.querySelectorAll('.ant-table-tbody tr.ant-table-row')];
    expect(rows()).toHaveLength(2);
    expect(screen.getByText('a')).toBeVisible();
    expect(screen.queryByText('c')).toBeNull();
    goToPage(2);
    expect(await screen.findByText('c')).toBeVisible();
    const row = rows()[0] as HTMLElement;
    expect(row.querySelector('.row-index')?.textContent).toBe('3');

    fireEvent.click(within(row).getByRole('button', { name: /^more$/i }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete' }));
    expect(await screen.findAllByText('Delete Outbounds #3?')).not.toHaveLength(0);
  });

  it('paginates mobile Outbound cards with global numbering', async () => {
    const settings = {
      outbounds: ['a', 'b', 'c', 'd'].map((tag) => ({ tag, protocol: 'freedom' })),
      routing: { rules: [], balancers: [] },
    } as unknown as XraySettingsValue;
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', {}));
    renderWithProviders(
      <OutboundsTab
        templateSettings={settings}
        setTemplateSettings={noop}
        outboundsTraffic={[]}
        outboundTestStates={{}}
        testingAll={false}
        inboundTags={[]}
        isMobile
        onResetTraffic={noop}
        onTest={noop}
        onTestAll={noop}
        onShowWarp={noop}
        onShowNord={noop}
        onShowPia={noop}
      />,
      { queryClient: pageSizeClient(2) },
    );

    const cards = () => [...document.querySelectorAll('.outbound-card')];
    expect(cards()).toHaveLength(2);
    expect(screen.queryByText('c')).toBeNull();
    goToPage(2);
    expect(await screen.findByText('c')).toBeVisible();
    expect(cards()[0].querySelector('.card-num')?.textContent).toBe('3');
  });

  it('keeps Outbounds selections made on different pages', async () => {
    const settings = {
      outbounds: ['a', 'b', 'c', 'd'].map((tag) => ({ tag, protocol: 'freedom' })),
      routing: { rules: [], balancers: [] },
    } as unknown as XraySettingsValue;
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', {}));
    renderWithProviders(
      <OutboundsTab
        templateSettings={settings}
        setTemplateSettings={noop}
        outboundsTraffic={[]}
        outboundTestStates={{}}
        testingAll={false}
        inboundTags={[]}
        isMobile={false}
        onResetTraffic={noop}
        onTest={noop}
        onTestAll={noop}
        onShowWarp={noop}
        onShowNord={noop}
        onShowPia={noop}
      />,
      { queryClient: pageSizeClient(2) },
    );

    const rows = () => [...document.querySelectorAll('.ant-table-tbody tr.ant-table-row')];
    fireEvent.click(within(rows()[0] as HTMLElement).getByRole('checkbox'));
    expect((await screen.findAllByText('1 selected')).length).toBeGreaterThan(0);
    goToPage(2);
    expect(await screen.findByText('c')).toBeVisible();
    fireEvent.click(within(rows()[0] as HTMLElement).getByRole('checkbox'));
    expect((await screen.findAllByText('2 selected')).length).toBeGreaterThan(0);
    goToPage(1);
    await waitFor(() =>
      expect((rows()[0] as HTMLElement).querySelector('input[type="checkbox"]')).toBeChecked(),
    );
  });

  it('paginates Routing rows and reorders within the second page by global index', async () => {
    const initial = {
      routing: {
        domainStrategy: 'AsIs',
        rules: ['a', 'b', 'c', 'd'].map((outboundTag) => ({
          type: 'field',
          outboundTag,
          enabled: true,
        })),
      },
    } as unknown as XraySettingsValue;
    function Harness() {
      const [settings, setSettings] = useState<XraySettingsValue | null>(initial);
      return (
        <>
          <RoutingTab
            templateSettings={settings}
            setTemplateSettings={setSettings}
            inboundTags={[]}
            clientReverseTags={[]}
            isMobile={false}
          />
          <output data-testid="routing-settings">{JSON.stringify(settings)}</output>
        </>
      );
    }
    installPointerEvents();
    renderWithProviders(<Harness />, { queryClient: pageSizeClient(2) });
    fireEvent.click(screen.getByRole('tab', { name: /Routing Rules/ }));

    const rows = () => [...document.querySelectorAll('.routing-table tr[data-row-key]')];
    const numbers = () => rows().map((row) => row.querySelector('.row-index')?.textContent ?? '');
    expect(rows()).toHaveLength(2);
    expect(numbers()).toEqual(['1', '2']);
    goToPage(2);
    expect(await screen.findByText('c')).toBeVisible();
    expect(numbers()).toEqual(['3', '4']);

    pointAt(rows()[0]);
    const event = { pointerId: 7, button: 0, pointerType: 'mouse' };
    fireEvent.pointerDown(rows()[1].querySelector('.drag-handle')!, { ...event, clientY: 0 });
    fireEvent.pointerMove(document, { ...event, clientY: 32, clientX: 10 });
    fireEvent.pointerUp(document, { ...event, clientY: 32, clientX: 10 });
    await waitFor(() => {
      const state = JSON.parse(
        screen.getByTestId('routing-settings').textContent || '{}',
      ) as XraySettingsValue;
      expect(state.routing?.rules?.map((rule) => rule.outboundTag)).toEqual(['a', 'b', 'd', 'c']);
    });
  });

  it('paginates and reorders Routing mobile cards from the second page', async () => {
    const initial = {
      routing: {
        domainStrategy: 'AsIs',
        rules: ['a', 'b', 'c', 'd'].map((outboundTag) => ({
          type: 'field',
          outboundTag,
          enabled: true,
        })),
      },
    } as unknown as XraySettingsValue;
    function Harness() {
      const [settings, setSettings] = useState<XraySettingsValue | null>(initial);
      return (
        <>
          <RoutingTab
            templateSettings={settings}
            setTemplateSettings={setSettings}
            inboundTags={[]}
            clientReverseTags={[]}
            isMobile
          />
          <output data-testid="routing-settings">{JSON.stringify(settings)}</output>
        </>
      );
    }
    installPointerEvents();
    renderWithProviders(<Harness />, { queryClient: pageSizeClient(2) });
    fireEvent.click(screen.getByRole('tab', { name: /Routing Rules/ }));

    const cards = () => [...document.querySelectorAll('.rule-card')];
    expect(cards()).toHaveLength(2);
    expect(screen.queryByText('c')).toBeNull();
    goToPage(2);
    expect(await screen.findByText('c')).toBeVisible();
    expect(cards()[0].querySelector('.rule-number')?.textContent).toBe('#3');

    pointAt(cards()[0] as HTMLElement);
    const event = { pointerId: 7, button: 0, pointerType: 'touch' };
    fireEvent.pointerDown(cards()[1].querySelector('.drag-handle')!, { ...event, clientY: 0 });
    fireEvent.pointerMove(document, { ...event, clientY: 32, clientX: 10 });
    fireEvent.pointerUp(document, { ...event, clientY: 32, clientX: 10 });
    await waitFor(() => {
      const state = JSON.parse(
        screen.getByTestId('routing-settings').textContent || '{}',
      ) as XraySettingsValue;
      expect(state.routing?.rules?.map((rule) => rule.outboundTag)).toEqual(['a', 'b', 'd', 'c']);
    });
  });
});
