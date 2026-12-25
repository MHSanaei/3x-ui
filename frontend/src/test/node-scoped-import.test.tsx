import '@testing-library/jest-dom/vitest';
import { ConfigProvider } from 'antd';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import NodeFormModal from '@/pages/nodes/NodeFormModal';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const noop = () => {};

describe('NodeFormModal scoped selected-inbound import', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  const editNode: NodeRecord = {
    id: 2,
    name: 'edge-quarantined',
    guid: 'g-2',
    scheme: 'http',
    address: '127.0.0.1',
    port: 2053,
    basePath: '/',
    enable: true,
    hasToken: true,
    status: 'online',
    configDirty: true,
    inboundSyncMode: 'selected',
    inboundTags: ['in-c'],
  };

  it('loads remote inbounds, sends explicit JSON POST on Import now, and renders typed outcomes cleanly', async () => {
    const responses = [
      new Msg(true, '', {
        outcome: 'imported',
        nodeId: 2,
        remoteInboundId: 12,
        tag: 'in-c',
        centralInboundId: 44,
        clientCount: 3,
      }),
      new Msg(true, '', {
        outcome: 'already_present',
        nodeId: 2,
        remoteInboundId: 12,
        tag: 'in-c',
        centralInboundId: 44,
        clientCount: 0,
      }),
      new Msg(true, '', {
        outcome: 'conflict',
        reason: 'pending_delete_overlap',
        nodeId: 2,
        remoteInboundId: 12,
        tag: 'in-c',
        clientCount: 0,
      }),
      new Msg(true, '', {
        outcome: 'deferred',
        reason: 'peer_upgrade_required',
        nodeId: 2,
        remoteInboundId: 12,
        tag: 'in-c',
        clientCount: 0,
      }),
    ];
    let importCall = 0;
    const post = vi.spyOn(HttpUtil, 'post').mockImplementation((url) => {
      if (url === '/panel/api/nodes/importSelectedInbound/2') {
        return Promise.resolve(responses[importCall++] ?? new Msg(false, 'unexpected', null));
      }
      return Promise.resolve(new Msg(true, '', JSON.stringify({ xraySetting: { outbounds: [] } })));
    });

    const fetchInbounds = vi
      .fn()
      .mockResolvedValue(
        new Msg(true, '', [
          { id: 12, tag: 'in-c', remark: 'Populated C', protocol: 'vless', port: 44303 },
        ]),
      );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <NodeFormModal
          open
          mode="edit"
          node={editNode}
          testConnection={vi.fn()}
          fetchFingerprint={vi.fn()}
          fetchInbounds={fetchInbounds}
          save={vi.fn()}
          onOpenChange={noop}
        />
      </ConfigProvider>,
    );

    const dialog = await screen.findByRole('dialog');
    expect(dialog).toHaveTextContent('Import selected inbound now');
    expect(dialog).toHaveTextContent('Load inbounds from the node');
    expect(post).not.toHaveBeenCalledWith(
      '/panel/api/nodes/importSelectedInbound/2',
      expect.anything(),
      expect.anything(),
    );

    fireEvent.click(within(dialog).getByRole('button', { name: 'Load inbounds from node' }));
    const importBtn = await within(dialog).findByRole('button', { name: 'Import now' });

    // 1. Imported outcome.
    fireEvent.click(importBtn);
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith(
        '/panel/api/nodes/importSelectedInbound/2',
        { remoteInboundId: 12, tag: 'in-c' },
        expect.objectContaining({
          headers: { 'Content-Type': 'application/json' },
          silent: true,
        }),
      ),
    );
    await waitFor(() => expect(dialog).toHaveTextContent('Inbound "in-c" imported (3 clients).'));

    // 2. Already present outcome.
    fireEvent.click(importBtn);
    await waitFor(() =>
      expect(dialog).toHaveTextContent('Inbound "in-c" is already present on this panel.'),
    );

    // 3. Conflict outcome renders localized reason.
    fireEvent.click(importBtn);
    await waitFor(() =>
      expect(dialog).toHaveTextContent(
        'Import blocked for "in-c": A client overlaps an unresolved pending client deletion.',
      ),
    );

    // 4. Deferred outcome renders localized reason.
    fireEvent.click(importBtn);
    await waitFor(() =>
      expect(dialog).toHaveTextContent(
        'Import deferred for "in-c": Upgrade the receiver node to support verified scoped imports.',
      ),
    );
  });
});
