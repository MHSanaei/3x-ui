import { useState } from 'react';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { expect, it, vi } from 'vitest';

import { httpRequest } from '@/api/http-init';
import { useNodeMutations } from '@/api/queries/useNodeMutations';
import NodeFormModal from '@/pages/nodes/NodeFormModal';
import { provesSameServer } from '@/schemas/node';
import type { NodeRecord, NodeServer, ProbeResult } from '@/schemas/node';
import { HttpUtil, Msg } from '@/utils';
import { chooseSelectOption, renderWithProviders } from './test-utils';

const stored: NodeRecord = {
  id: 11,
  name: 'Primary',
  address: 'primary.example.test',
  port: 2053,
  status: 'online',
  enable: true,
  hasApiToken: true,
};
const other: NodeRecord = { ...stored, id: 22, name: 'Secondary', tlsVerifyMode: 'pin' };
const unexpectedValue = 'unrelated-fixture';
const apiTokenLabel = { selector: 'input' };

function setup() {
  const probe = vi.fn(async (payload: Partial<NodeRecord>) =>
    payload.apiToken === 'incorrect-fixture'
      ? new Msg<ProbeResult>(false, 'Credential rejected')
      : new Msg<ProbeResult>(true, '', { status: 'online', latencyMs: 1 }),
  );
  const save = vi.fn(async (_payload: Partial<NodeRecord>) => new Msg(true));
  const fingerprint = vi.fn(
    async (_payload: Partial<NodeRecord>) => new Msg(true, '', 'fixture-pin'),
  );
  const inbounds = vi.fn(async (_payload: Partial<NodeRecord>) => new Msg(true, '', []));

  function Page() {
    const [node, setNode] = useState<NodeRecord | null>(null);
    const [open, setOpen] = useState(false);
    return (
      <>
        <button
          onClick={() => {
            setNode(stored);
            setOpen(true);
          }}
        >
          Edit primary
        </button>
        <button
          onClick={() => {
            setNode(other);
            setOpen(true);
          }}
        >
          Edit secondary
        </button>
        <button
          onClick={() => {
            setNode(null);
            setOpen(true);
          }}
        >
          Add node
        </button>
        <NodeFormModal
          open={open}
          mode={node ? 'edit' : 'add'}
          node={node}
          testConnection={probe}
          fetchFingerprint={fingerprint}
          fetchInbounds={inbounds}
          save={save}
          onOpenChange={setOpen}
        />
      </>
    );
  }

  const view = renderWithProviders(<Page />);
  return { ...view, probe, save, fingerprint, inbounds };
}

function openForm(name: string) {
  fireEvent.click(screen.getByRole('button', { name }));
  return within(screen.getByRole('dialog'));
}

it('keeps the stored token on first open even if a password input receives an unexpected value', async () => {
  for (let i = 0; i < 2; i++) {
    const { probe, save, unmount } = setup();
    const dialog = openForm('Edit primary');
    const unexpectedInput = dialog.queryByLabelText('API Token', apiTokenLabel);
    if (unexpectedInput) {
      fireEvent.change(unexpectedInput, { target: { value: unexpectedValue } });
    }
    fireEvent.click(dialog.getByRole('button', { name: 'Test Connection' }));
    await waitFor(() => expect(probe).toHaveBeenCalledTimes(1));
    expect(probe.mock.calls[0]?.[0]).toMatchObject({ id: 11 });
    expect(probe.mock.calls[0]?.[0]).not.toHaveProperty('apiToken');
    fireEvent.click(dialog.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]?.[0]).toMatchObject({ id: 11 });
    expect(save.mock.calls[0]?.[0]).not.toHaveProperty('apiToken');
    unmount();
  }
});

it('ignores autofill in replacement mode, probes explicit edits, and clears them across opens', async () => {
  const { probe, fingerprint, inbounds } = setup();
  const dialog = openForm('Edit primary');
  fireEvent.click(dialog.getByRole('checkbox', { name: 'Replace API Token' }));
  const input = dialog.getByLabelText<HTMLInputElement>('API Token', apiTokenLabel);
  expect(input.value).toBe('');
  fireEvent.input(input, {
    target: { value: unexpectedValue },
    inputType: 'insertReplacementText',
  });
  expect(input.value).toBe('');
  fireEvent.click(dialog.getByRole('button', { name: 'Test Connection' }));
  await waitFor(() => expect(probe).toHaveBeenCalledTimes(1));
  expect(probe.mock.calls[0]?.[0]).not.toHaveProperty('apiToken');

  fireEvent.input(input, {
    target: { value: 'incorrect-fixture' },
    inputType: 'insertFromPaste',
  });
  fireEvent.click(dialog.getByRole('button', { name: 'Test Connection' }));
  await dialog.findByText('Credential rejected');
  expect(probe.mock.calls[1]?.[0]).toMatchObject({ id: 11, apiToken: 'incorrect-fixture' });
  fireEvent.click(dialog.getByRole('button', { name: 'Cancel' }));

  const reopened = openForm('Edit primary');
  expect(reopened.queryByLabelText('API Token', apiTokenLabel)).toBeNull();
  expect(reopened.queryByText('Credential rejected')).toBeNull();
  fireEvent.click(reopened.getByRole('button', { name: 'Cancel' }));

  const secondary = openForm('Edit secondary');
  fireEvent.click(secondary.getByRole('button', { name: 'Fetch' }));
  await waitFor(() => expect(fingerprint).toHaveBeenCalledTimes(1));
  expect(fingerprint.mock.calls[0]?.[0]).toMatchObject({ id: 22 });
  expect(fingerprint.mock.calls[0]?.[0]).not.toHaveProperty('apiToken');
  chooseSelectOption(secondary.getByLabelText('Inbound import').id, 'Selected inbounds');
  fireEvent.mouseDown(secondary.getByRole('combobox', { name: 'Inbounds' }));
  fireEvent.click(screen.getByRole('button', { name: 'Load inbounds from node' }));
  await waitFor(() => expect(inbounds).toHaveBeenCalledTimes(1));
  expect(inbounds.mock.calls[0]?.[0]).toMatchObject({ id: 22 });
  expect(inbounds.mock.calls[0]?.[0]).not.toHaveProperty('apiToken');
});

it('updates the probe credential when undoing and redoing a replacement', async () => {
  const { probe } = setup();
  const dialog = openForm('Edit primary');
  fireEvent.click(dialog.getByRole('checkbox', { name: 'Replace API Token' }));
  const input = dialog.getByLabelText<HTMLInputElement>('API Token', apiTokenLabel);
  const replacement = 'replacement-fixture';
  fireEvent.input(input, { target: { value: replacement }, inputType: 'insertFromPaste' });
  fireEvent.input(input, { target: { value: '' }, inputType: 'historyUndo' });
  expect(input.value).toBe('');
  fireEvent.click(dialog.getByRole('button', { name: 'Test Connection' }));
  await waitFor(() => expect(probe).toHaveBeenCalledTimes(1));
  expect(probe.mock.calls[0]?.[0]).toMatchObject({ id: 11 });
  expect(probe.mock.calls[0]?.[0]).not.toHaveProperty('apiToken');

  fireEvent.input(input, { target: { value: replacement }, inputType: 'historyRedo' });
  expect(input.value).toBe(replacement);
  fireEvent.click(dialog.getByRole('button', { name: 'Test Connection' }));
  await waitFor(() => expect(probe).toHaveBeenCalledTimes(2));
  expect(probe.mock.calls[1]?.[0]).toMatchObject({ id: 11, apiToken: replacement });
});

it('requires an entered token for ordinary additions and allows mTLS additions without one', async () => {
  const { save } = setup();
  const editing = openForm('Edit primary');
  fireEvent.click(editing.getByRole('checkbox', { name: 'Replace API Token' }));
  fireEvent.input(editing.getByLabelText('API Token', apiTokenLabel), {
    target: { value: 'explicit-fixture' },
    inputType: 'insertFromPaste',
  });
  fireEvent.click(editing.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
  expect(save.mock.calls[0]?.[0]).toMatchObject({ id: 11, apiToken: 'explicit-fixture' });

  const adding = openForm('Add node');
  const token = adding.getByLabelText<HTMLInputElement>('API Token', apiTokenLabel);
  expect(token.value).toBe('');
  fireEvent.change(adding.getByLabelText('Name'), { target: { value: 'New node' } });
  fireEvent.change(adding.getByLabelText('Address'), { target: { value: 'new.example.test' } });
  fireEvent.change(token, { target: { value: unexpectedValue } });
  fireEvent.click(adding.getByRole('button', { name: 'Save' }));
  await screen.findByText('Name, address, port and API token are required');
  expect(save).toHaveBeenCalledTimes(1);
  chooseSelectOption(
    adding.getByLabelText('TLS verification').id,
    'Mutual TLS (client certificate)',
  );
  fireEvent.click(adding.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(save).toHaveBeenCalledTimes(2));
  expect(save.mock.calls[1]?.[0]).toMatchObject({ id: 0, tlsVerifyMode: 'mtls' });
  expect(save.mock.calls[1]?.[0]).not.toHaveProperty('apiToken');
});

it('asks for the token again when the form names another server', async () => {
  const { probe, save } = setup();
  const dialog = openForm('Edit primary');
  const address = dialog.getByLabelText('Address');
  const token = () => dialog.queryByLabelText<HTMLInputElement>('API Token', apiTokenLabel);
  fireEvent.change(address, { target: { value: 'elsewhere.example.test' } });
  expect(token()?.value).toBe('');
  expect(dialog.queryByRole('checkbox', { name: 'Replace API Token' })).toBeNull();
  fireEvent.click(dialog.getByRole('button', { name: 'Save' }));
  await screen.findByText('Name, address, port and API token are required');
  expect(save).not.toHaveBeenCalled();

  fireEvent.input(token()!, { target: { value: 'its-own' }, inputType: 'insertFromPaste' });
  fireEvent.click(dialog.getByRole('button', { name: 'Test Connection' }));
  await waitFor(() => expect(probe).toHaveBeenCalledTimes(1));
  expect(probe.mock.calls[0]?.[0]).toMatchObject({ id: 11, apiToken: 'its-own' });

  // Back at its own server the stored token counts again, and the one typed for the other is not sent there.
  fireEvent.change(address, { target: { value: 'primary.example.test' } });
  expect(token()).toBeNull();
  fireEvent.click(dialog.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
  expect(save.mock.calls[0]?.[0]).not.toHaveProperty('apiToken');
});

it.each<{ edit: Partial<NodeServer>; from?: Partial<NodeServer>; stays: boolean }>([
  { edit: {}, stays: true },
  { edit: { address: ' PRIMARY.example.test ' }, stays: true },
  { edit: { address: 'elsewhere.example.test' }, stays: false },
  { edit: { port: 2054 }, stays: false },
  { edit: { tlsVerifyMode: 'skip' }, stays: false },
  { edit: { tlsVerifyMode: 'mtls' }, stays: true },
  { edit: { tlsVerifyMode: 'pin', pinnedCertSha256: 'a' }, stays: false },
  {
    from: { tlsVerifyMode: 'skip' },
    edit: { tlsVerifyMode: 'pin', pinnedCertSha256: 'a' },
    stays: false,
  },
  { from: { scheme: 'http', tlsVerifyMode: 'skip' }, edit: { scheme: 'https' }, stays: true },
  { edit: { scheme: 'http' }, stays: false },
  {
    from: { tlsVerifyMode: 'pin', pinnedCertSha256: 'a' },
    edit: { address: 'elsewhere.example.test' },
    stays: true,
  },
  // One certificate, as hex with colons and as the base64 that fetching it fills in.
  {
    from: { tlsVerifyMode: 'pin', pinnedCertSha256: Array(32).fill('AB').join(':') },
    edit: { pinnedCertSha256: `${'q6ur'.repeat(10)}q6s=` },
    stays: true,
  },
  {
    from: { tlsVerifyMode: 'pin', pinnedCertSha256: 'a' },
    edit: { pinnedCertSha256: 'b' },
    stays: false,
  },
])('knows that the stored token stays: $stays for $edit from $from', ({ edit, from, stays }) => {
  const server: NodeServer = {
    scheme: 'https',
    address: 'primary.example.test',
    port: 2053,
    tlsVerifyMode: 'verify',
    pinnedCertSha256: '',
    ...from,
  };
  expect(provesSameServer(server, { ...server, ...edit })).toBe(stays);
});

it('leaves it to the panel whether a node that does not answer is saved', async () => {
  const { probe, save } = setup();
  probe.mockResolvedValue(new Msg<ProbeResult>(true, '', { status: 'offline', error: 'timeout' }));
  save.mockResolvedValueOnce(new Msg(false, 'refused by the panel'));
  const dialog = openForm('Edit primary');
  fireEvent.change(dialog.getByLabelText('Name'), { target: { value: 'Renamed' } });
  fireEvent.click(dialog.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
  // Refused: the form stays with what was typed, and saving again works once the button is free.
  await waitFor(() => {
    fireEvent.click(dialog.getByRole('button', { name: /Save/ }));
    expect(save.mock.calls.length).toBeGreaterThan(1);
  });
  expect(save.mock.calls[1]?.[0]).toMatchObject({ id: 11, name: 'Renamed' });
});

it('drops a certificate read from another address than the one in the form', async () => {
  const { fingerprint } = setup();
  let answer = (_: Msg<string>) => {};
  fingerprint.mockImplementation(() => new Promise((resolve) => (answer = resolve)));
  const dialog = openForm('Edit secondary');
  const address = dialog.getByLabelText('Address');
  for (const [typed, pin] of [
    ['elsewhere.example.test', ''],
    ['', 'fixture-pin'],
  ]) {
    fireEvent.click(dialog.getByRole('button', { name: /Fetch/ }));
    await waitFor(() => expect(fingerprint).toHaveBeenCalled());
    if (typed) fireEvent.change(address, { target: { value: typed } });
    await act(async () => answer(new Msg(true, '', 'fixture-pin')));
    expect(dialog.getByPlaceholderText<HTMLInputElement>('base64 or hex SHA-256').value).toBe(pin);
    fingerprint.mockClear();
  }
});

// A url-encoded request leaves an empty list out, which the panel reads as an edit that does not say.
it.each([{ selected: ['in-443-tcp'] }, { selected: [] as string[] }])(
  'says that $selected was selected when the form was opened',
  async ({ selected }) => {
    const sent = vi.fn(async (_url: string, _init: RequestInit) =>
      Response.json({ success: true, msg: '', obj: null }),
    );
    vi.stubGlobal('fetch', sent);
    vi.mocked(HttpUtil.post).mockImplementation(async (url, data, options) => {
      await httpRequest('POST', url, data, options);
      return new Msg(true);
    });
    function Page() {
      const [inboundTags, setInboundTags] = useState(selected);
      const { update } = useNodeMutations();
      return (
        <>
          <button onClick={() => setInboundTags([...selected, 'in-8443-tcp'])}>Refresh</button>
          <NodeFormModal
            open
            mode="edit"
            node={{ ...stored, inboundSyncMode: 'selected', inboundTags }}
            testConnection={vi.fn()}
            fetchFingerprint={vi.fn()}
            fetchInbounds={vi.fn()}
            save={(payload) => update(stored.id, payload)}
            onOpenChange={vi.fn()}
          />
        </>
      );
    }
    renderWithProviders(<Page />);
    // The panel selects the tag of an inbound it adds to the node, and the list of nodes refreshes behind the form.
    fireEvent.click(screen.getByText('Refresh'));
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Save' }));
    const updates = () => sent.mock.calls.filter(([url]) => url.endsWith('/nodes/update/11'));
    await waitFor(() => expect(updates()).toHaveLength(1));
    expect(JSON.parse(String(updates()[0]?.[1].body))).toMatchObject({
      inboundTags: selected,
      knownInboundTags: selected,
    });
    vi.unstubAllGlobals();
  },
);
