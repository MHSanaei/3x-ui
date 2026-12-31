import { afterEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';

import NodeList from '@/pages/nodes/NodeList';
import SharedRoutingModal from '@/pages/nodes/SharedRoutingModal';
import { routingSyncState } from '@/pages/nodes/sharedRouting';
import MasterRoutingNotice from '@/pages/xray/routing/MasterRoutingNotice';
import type { NodeRecord } from '@/schemas/node';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

const POLICY_HASH = 'a'.repeat(64);
const allAvailable = { outbounds: new Map<string, string>(), balancers: new Set<string>() };
const blockAds = {
  type: 'field',
  comment: 'Block ads',
  domain: ['geosite:category-ads-all'],
  outboundTag: 'blocked',
};

function node(id: number, name: string, extra: Partial<NodeRecord> = {}): NodeRecord {
  return { id, name, status: 'online', enable: true, ...extra } as NodeRecord;
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('routingSyncState', () => {
  it.each([
    ['a node that was never selected', {}, 'none'],
    [
      'a selected node that confirmed the policy',
      { sharedRouting: true, routingHash: POLICY_HASH },
      'synced',
    ],
    [
      'a selected node that still holds an older policy',
      { sharedRouting: true, routingHash: 'old' },
      'pending',
    ],
    ['a selected node that holds nothing yet', { sharedRouting: true }, 'pending'],
    ['a deselected node that still holds the rules', { routingHash: POLICY_HASH }, 'removing'],
    [
      'a node that refused, even while it holds the old policy',
      { sharedRouting: true, routingHash: POLICY_HASH, routingError: 'forbidden' },
      'failed',
    ],
  ] as const)('%s is %s', (_label, fields, want) => {
    expect(routingSyncState(fields, POLICY_HASH)).toBe(want);
  });

  it('treats a selected node as in sync when there is no enabled rule to hold', () => {
    expect(routingSyncState({ sharedRouting: true, routingHash: '' }, '')).toBe('synced');
  });
});

describe('SharedRoutingModal', () => {
  const nodes = [
    node(1, 'de-1', { sharedRouting: true, routingHash: POLICY_HASH }),
    node(2, 'fr-1', {
      sharedRouting: true,
      routingError: 'outbound "warp" does not exist on this node',
    }),
    node(3, 'us-1'),
    node(0, 'hop-2', { transitive: true }),
  ];

  function open() {
    // The rule form asks for client and inbound lists too; only the policy URL is answered.
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url: string) =>
      url === '/panel/api/nodes/routing'
        ? new Msg(true, '', { rules: [blockAds], hash: POLICY_HASH, nodeIds: [1, 2] })
        : new Msg(true, '', []),
    );
    const saves = vi.fn();
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url: string, ...rest: unknown[]) => {
      if (url === '/panel/api/nodes/routing') saves(url, ...rest);
      return new Msg(true, '', url === '/panel/api/nodes/routing' ? null : []);
    });
    const post = saves;
    const onClose = vi.fn();
    renderWithProviders(<SharedRoutingModal nodes={nodes} onClose={onClose} />, {
      queryClient: makeTestQueryClient(),
    });
    return { post, onClose };
  }

  it('shows the saved rules and what each direct node answered', async () => {
    open();

    expect(await screen.findByText('Block ads')).toBeTruthy();
    expect(screen.getByText('geosite:category-ads-all')).toBeTruthy();
    const row = (name: string) => within(screen.getByText(name).closest('tr') as HTMLElement);
    expect(row('de-1').getByText('In sync')).toBeTruthy();
    expect(row('fr-1').getByText('Refused')).toBeTruthy();
    expect(row('fr-1').getByText('outbound "warp" does not exist on this node')).toBeTruthy();
    expect(row('us-1').queryByText(/In sync|Pending|Refused|Removing/)).toBeNull();
    expect(screen.queryByText('hop-2')).toBeNull();
  });

  it('saves the edited rule list with the new node selection as JSON', async () => {
    const { post, onClose } = open();
    await screen.findByText('Block ads');

    fireEvent.click(screen.getByRole('switch', { name: 'Enabled' }));
    const usRow = screen.getByText('us-1').closest('tr') as HTMLElement;
    fireEvent.click(within(usRow).getByRole('checkbox'));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(post).toHaveBeenCalledTimes(1));
    expect(post).toHaveBeenCalledWith(
      '/panel/api/nodes/routing',
      { rules: [{ ...blockAds, enabled: false }], nodeIds: [1, 2, 3] },
      { headers: { 'Content-Type': 'application/json' } },
    );
    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
  });

  it('offers no inbound tags for a shared rule and takes a typed outbound', async () => {
    const { post } = open();
    await screen.findByText('Block ads');

    fireEvent.click(screen.getByRole('button', { name: /Routing Rules/ }));
    const form = (await screen.findByText('+ Routing Rules')).closest('.ant-modal') as HTMLElement;
    expect(within(form).queryByText('Inbound tags')).toBeNull();
    const outbound = within(form).getAllByRole('combobox').at(-2) as HTMLInputElement;
    fireEvent.change(outbound, { target: { value: 'warp' } });
    fireEvent.change(within(form).getByRole('textbox', { name: 'Port' }), {
      target: { value: '443' },
    });
    fireEvent.click(within(form).getByRole('button', { name: 'Create' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Save' }));

    await waitFor(() => expect(post).toHaveBeenCalledTimes(1));
    const sent = post.mock.calls[0][1] as { rules: Record<string, unknown>[] };
    expect(sent.rules).toHaveLength(2);
    expect(sent.rules[1]).toEqual({
      type: 'field',
      enabled: true,
      port: '443',
      outboundTag: 'warp',
    });
  });
});

describe('NodeList shared routing', () => {
  const noop = () => {};
  function renderList(nodes: NodeRecord[], onRouting = vi.fn()) {
    renderWithProviders(
      <NodeList
        nodes={nodes}
        selectedIds={[]}
        onSelectionChange={noop}
        onAdd={noop}
        onMtls={noop}
        onRouting={onRouting}
        onEdit={noop}
        onDelete={noop}
        onProbe={noop}
        onToggleEnable={noop}
        onUpdateNode={noop}
        onUpdateSelected={noop}
        onRestart={noop}
      />,
    );
    return onRouting;
  }

  it('flags only the node that refused the shared rules, with its reason', async () => {
    renderList([
      node(1, 'de-1', { sharedRouting: true, routingHash: POLICY_HASH }),
      node(2, 'fr-1', { sharedRouting: true, routingError: 'forbidden' }),
    ]);

    const flags = screen.getAllByText('Routing refused');
    expect(flags).toHaveLength(1);
    expect(flags[0].closest('tr')?.textContent).toContain('fr-1');
    fireEvent.mouseEnter(flags[0]);
    expect(
      await screen.findByText(
        "The node's API token may not manage routing. Use an Administrator or Node administrator token. Over mTLS only a Node administrator token works.",
      ),
    ).toBeTruthy();
  });

  it('opens shared routing from the toolbar', () => {
    const onRouting = renderList([node(1, 'de-1')]);
    fireEvent.click(screen.getByRole('button', { name: 'Shared routing' }));
    expect(onRouting).toHaveBeenCalledTimes(1);
  });
});

describe('MasterRoutingNotice', () => {
  it('shows nothing on a panel no master sent rules to', async () => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
    const { container } = renderWithProviders(<MasterRoutingNotice availability={allAvailable} />, {
      queryClient: makeTestQueryClient(),
    });
    await waitFor(() => expect(get).toHaveBeenCalled());
    expect(container.querySelector('.ant-alert')).toBeNull();
  });

  // A failed load must not look like "no master sent rules": those rules may be running.
  it('says so when the master rules cannot be loaded', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(false, 'request failed: 500'));
    renderWithProviders(<MasterRoutingNotice availability={allAvailable} />, {
      queryClient: makeTestQueryClient(),
    });

    const alert = await screen.findByRole('alert');
    expect(within(alert).getByText('Rules from a master panel')).toBeTruthy();
    expect(within(alert).getByText('request failed: 500')).toBeTruthy();
  });

  it("shows a master's rules and removes them by that master's GUID", async () => {
    const guid = '6f0c2f0e-8a52-4b0e-9d5e-3f1c2a7b9e10';
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(
      new Msg(true, '', [
        {
          masterGuid: guid,
          rules: JSON.stringify([{ ip: ['geoip:cn'], outboundTag: 'blocked' }]),
          hash: POLICY_HASH,
          updatedAt: 1,
        },
      ]),
    );
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, 'removed', null));
    renderWithProviders(<MasterRoutingNotice availability={allAvailable} />, {
      queryClient: makeTestQueryClient(),
    });

    expect(await screen.findByText('Rules from a master panel')).toBeTruthy();
    expect(screen.getByText(guid)).toBeTruthy();
    expect(screen.getByText('geoip:cn')).toBeTruthy();
    expect(screen.getByText('blocked')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Remove' }));
    const confirm = await screen.findByRole('tooltip');
    fireEvent.click(within(confirm).getByRole('button', { name: 'Remove' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/xray/masterRouting/remove', {
        masterGuid: guid,
      }),
    );
  });

  it('marks the rules whose target is disabled on this panel', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(
      new Msg(true, '', [
        {
          masterGuid: 'master-1',
          rules: JSON.stringify([
            { ip: ['geoip:cn'], outboundTag: 'blocked' },
            { ip: ['geoip:ru'], outboundTag: 'direct' },
          ]),
          hash: POLICY_HASH,
          updatedAt: 1,
        },
      ]),
    );
    renderWithProviders(
      <MasterRoutingNotice
        availability={{ outbounds: new Map([['blocked', '']]), balancers: new Set() }}
      />,
      { queryClient: makeTestQueryClient() },
    );

    const ruleOf = (target: string) => screen.getByText(target).closest('.ant-space')!;
    await screen.findByText('blocked');
    expect(ruleOf('blocked').textContent).toContain('Unavailable');
    expect(ruleOf('direct').textContent).not.toContain('Unavailable');
  });
});
