import { fireEvent, screen, waitFor } from '@testing-library/react';
import { expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import NodeFormModal from '@/pages/nodes/NodeFormModal';
import { NodeFormSchema, type NodeRecord } from '@/schemas/node';
import { Msg } from '@/utils';
import {
  chooseSelectOption,
  listSelectOptions,
  makeTestQueryClient,
  renderWithProviders,
} from './test-utils';

const node: NodeRecord = {
  id: 11,
  name: 'Edge',
  address: 'edge.example.test',
  port: 2053,
  enable: true,
  hasApiToken: true,
};

function edit(record: NodeRecord, v4 = { address: '192.0.2.1' }) {
  const save = vi.fn(async (_payload: Partial<NodeRecord>) => new Msg(true));
  const probe = vi.fn(
    async (_payload: Partial<NodeRecord>) => new Msg(true, '', { status: 'online' }),
  );
  const fingerprint = vi.fn(async (_payload: Partial<NodeRecord>) => new Msg(true, '', 'test-pin'));
  const inbounds = vi.fn(async (_payload: Partial<NodeRecord>) => new Msg(true, '', []));
  const queryClient = makeTestQueryClient();
  queryClient.setQueryData(keys.xray.config(), {
    xraySetting: {
      outbounds: [
        { tag: 'direct', protocol: 'freedom' },
        { tag: 'block', protocol: 'blackhole' },
        { tag: 'disabled', protocol: 'trojan', enabled: false },
        { tag: 'duplicate', protocol: 'socks' },
        { tag: 'duplicate', protocol: 'vless' },
        { tag: 'auto', protocol: 'http' },
        {
          tag: 'unavailable',
          protocol: 'vmess',
          streamSettings: { sockopt: { dialerProxy: 'disabled' } },
        },
        { tag: 'v4', protocol: 'VLESS', settings: v4 },
        { tag: 'v6', protocol: 'trojan', settings: { servers: [{ address: '2001:db8::1' }] } },
      ],
      routing: { balancers: [{ tag: 'auto' }] },
    },
    subscriptionOutboundTags: ['subscription'],
  });
  renderWithProviders(
    <NodeFormModal
      open
      mode="edit"
      node={record}
      testConnection={probe}
      fetchFingerprint={fingerprint}
      fetchInbounds={inbounds}
      save={save}
      onOpenChange={vi.fn()}
    />,
    { queryClient },
  );
  return { save, probe, fingerprint, inbounds };
}

it('omits unfinished transfer settings from all management requests', async () => {
  const { probe, fingerprint, inbounds, save } = edit({
    ...node,
    tlsVerifyMode: 'pin',
    inboundSyncMode: 'selected',
  });
  fireEvent.click(screen.getByRole('switch', { name: 'Check proxy transfers' }));
  fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }));
  await waitFor(() => expect(probe).toHaveBeenCalledOnce());
  fireEvent.click(screen.getByRole('button', { name: 'Fetch' }));
  await waitFor(() => expect(fingerprint).toHaveBeenCalledOnce());
  fireEvent.mouseDown(screen.getByRole('combobox', { name: 'Inbounds' }));
  fireEvent.click(screen.getByRole('button', { name: 'Load inbounds from node' }));
  await waitFor(() => expect(inbounds).toHaveBeenCalledOnce());
  for (const request of [probe, fingerprint, inbounds]) {
    const payload = request.mock.calls[0][0];
    expect(payload).toMatchObject({ id: 11, address: node.address });
    expect(payload).not.toHaveProperty('trafficProbeTag');
    expect(payload).not.toHaveProperty('trafficCheckInterval');
    expect(payload).not.toHaveProperty('trafficFailureThreshold');
  }
  expect(save).not.toHaveBeenCalled();
});

it('requires an explicit proxy choice independent of the management route', async () => {
  const { save, probe } = edit({ ...node, outboundTag: 'direct' });
  expect(screen.queryByLabelText('Check interval (seconds)')).toBeNull();
  fireEvent.click(screen.getByRole('switch', { name: 'Check proxy transfers' }));
  const interval = screen.getByLabelText<HTMLInputElement>('Check interval (seconds)');
  const threshold = screen.getByLabelText<HTMLInputElement>('Failures before alert');
  const picker = screen.getByLabelText('Proxy outbound');
  expect(interval.value).toBe('300');
  expect(threshold.value).toBe('10');
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  expect(await screen.findByText('Select a proxy outbound.')).toBeTruthy();
  expect(save).not.toHaveBeenCalled();
  expect(listSelectOptions(picker.id)).toEqual(['v4', 'v6']);
  chooseSelectOption(picker.id, 'v6');
  fireEvent.change(interval, { target: { value: '120' } });
  fireEvent.change(threshold, { target: { value: '5' } });
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(save).toHaveBeenCalledOnce());
  expect(probe.mock.calls[0][0]).not.toHaveProperty('trafficProbeTag');
  expect(save.mock.calls[0][0]).toMatchObject({
    outboundTag: 'direct',
    trafficProbeTag: 'v6',
    trafficCheckInterval: 120,
    trafficFailureThreshold: 5,
  });
});

it('preselects only a unique IP match and preserves a manual choice', async () => {
  const { save } = edit({ ...node, address: '[2001:0db8::1]' });
  const enable = screen.getByRole('switch', { name: 'Check proxy transfers' });
  fireEvent.click(enable);
  expect(screen.getByText('v6')).toBeTruthy();
  chooseSelectOption(screen.getByLabelText('Proxy outbound').id, 'v4');
  fireEvent.click(enable);
  fireEvent.click(enable);
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(save).toHaveBeenCalledOnce());
  expect(save.mock.calls[0][0].trafficProbeTag).toBe('v4');
});

it('leaves the proxy empty when several outbounds match the same IP', async () => {
  const { save } = edit({ ...node, address: '2001:db8::1' }, { address: '2001:db8::1' });
  fireEvent.click(screen.getByRole('switch', { name: 'Check proxy transfers' }));
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  expect(await screen.findByText('Select a proxy outbound.')).toBeTruthy();
  expect(save).not.toHaveBeenCalled();
});

it('can disable checks without resubmitting results or requiring a removed outbound', async () => {
  const { save } = edit({
    ...node,
    trafficCheckInterval: 90,
    trafficFailureThreshold: 4,
    trafficProbeTag: 'removed',
    trafficCheck: {
      tag: 'removed',
      status: 'failed',
      failures: 4,
      lastCheck: 1798026732,
      lastSuccess: 0,
    },
  });
  expect(screen.getByLabelText<HTMLInputElement>('Check interval (seconds)').value).toBe('90');
  expect(screen.getByLabelText<HTMLInputElement>('Failures before alert').value).toBe('4');
  fireEvent.click(screen.getByRole('switch', { name: 'Check proxy transfers' }));
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(save).toHaveBeenCalledOnce());
  const payload = save.mock.calls[0][0];
  expect(payload.trafficCheckInterval).toBe(0);
  expect(payload).not.toHaveProperty('trafficFailureThreshold');
  expect(payload).not.toHaveProperty('trafficProbeTag');
  expect(payload).not.toHaveProperty('trafficCheck');
});

const monitored = {
  ...node,
  scheme: 'https',
  basePath: '/',
  apiToken: '',
  hasStoredToken: true,
  allowPrivateAddress: false,
  tlsVerifyMode: 'verify',
  monitorTraffic: true,
  trafficProbeTag: 'v4',
};

it('accepts one proxy with default settings', () => {
  expect(NodeFormSchema.parse(monitored)).toMatchObject({
    trafficCheckInterval: 300,
    trafficFailureThreshold: 10,
  });
});

it.each([
  { trafficCheckInterval: 59 },
  { trafficCheckInterval: 3601 },
  { trafficFailureThreshold: 0 },
  { trafficFailureThreshold: 11 },
  { trafficProbeTag: '' },
  { trafficProbeTag: '  ' },
])('rejects invalid check settings %o', (fields) => {
  expect(NodeFormSchema.safeParse({ ...monitored, ...fields }).success).toBe(false);
});
