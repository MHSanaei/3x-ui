import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import InboundFormModal from '@/pages/inbounds/form/InboundFormModal';
import InboundTagPreview from '@/pages/inbounds/form/InboundTagPreview';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, Msg } from '@/utils';
import type { InboundTagChangeCheck } from '@/generated/types';

import { renderWithProviders } from './test-utils';

const post = vi.mocked(HttpUtil.post);

function checkResult(overrides: Partial<InboundTagChangeCheck> = {}): InboundTagChangeCheck {
  return {
    unchanged: false,
    valid: true,
    reason: '',
    routingRefs: 0,
    loopbackRefs: 0,
    ...overrides,
  };
}

interface PreviewState {
  inboundId: number;
  originalTag: string;
  tag: string;
}

function renderPreview(initial: Partial<PreviewState> & { tag: string }) {
  const control = {
    setState: (_patch: Partial<PreviewState>) => {},
    unmount: () => {},
  };
  function Harness() {
    const [state, setState] = useState<PreviewState>({
      inboundId: 7,
      originalTag: 'in-443-tcp',
      ...initial,
    });
    control.setState = (patch) => setState((prev) => ({ ...prev, ...patch }));
    return (
      <InboundTagPreview
        inboundId={state.inboundId}
        originalTag={state.originalTag}
        tag={state.tag}
      />
    );
  }
  const rendered = renderWithProviders(<Harness />);
  control.unmount = rendered.unmount;
  return control;
}

function primaryButton(): HTMLButtonElement {
  const button = document.querySelector('.ant-modal-footer .ant-btn-primary');
  if (!button) throw new Error('Primary modal button not found');
  return button as HTMLButtonElement;
}

function editableVlessInbound(overrides: Partial<Record<string, unknown>> = {}) {
  return new DBInbound({
    id: 42,
    port: 41234,
    listen: '',
    protocol: 'vless',
    remark: 'edge vless',
    tag: 'in-41234-tcp',
    enable: true,
    settings: {
      clients: [
        {
          id: '11111111-1111-4111-8111-111111111111',
          email: 'stored@example.test',
          enable: true,
        },
      ],
      decryption: 'none',
      encryption: 'none',
      fallbacks: [],
    },
    streamSettings: {
      network: 'tcp',
      security: 'none',
      tcpSettings: { header: { type: 'none' } },
    },
    sniffing: { enabled: false },
    nodeId: null,
    shareAddrStrategy: 'listen',
    shareAddr: '',
    ...overrides,
  });
}

beforeEach(() => {
  post.mockReset();
});

describe('InboundTagPreview', () => {
  it('explains unchanged and automatic targets without calling the API and warns on blank', async () => {
    const control = renderPreview({ tag: 'in-443-tcp' });
    expect(screen.getByText(/Advisory only/)).toBeTruthy();
    expect(screen.getByText(/The ID is unchanged/)).toBeTruthy();
    expect(screen.queryByText(/not atomic/)).toBeNull();
    expect(post).not.toHaveBeenCalled();

    act(() => control.setState({ tag: '' }));
    await waitFor(() =>
      expect(screen.getByText(/Leave empty to generate an ID automatically/)).toBeTruthy(),
    );
    expect(screen.getByText(/not atomic/)).toBeTruthy();
    expect(screen.getByText(/Remote node tags are not checked/)).toBeTruthy();
    expect(post).not.toHaveBeenCalled();
  });

  it('shows local routing and loopback reference counts for a usable tag', async () => {
    post.mockResolvedValue(new Msg(true, '', checkResult({ routingRefs: 2, loopbackRefs: 1 })));
    renderPreview({ tag: 'renamed-443' });
    await waitFor(() =>
      expect(
        screen.getByText(/2 local routing rule\(s\) currently reference this ID/),
      ).toBeTruthy(),
    );
    expect(
      screen.getByText(/1 local loopback outbound\(s\) currently reference this ID/),
    ).toBeTruthy();
    expect(screen.getByText(/not atomic/)).toBeTruthy();
    expect(post).toHaveBeenCalledWith(
      '/panel/api/inbounds/checkTag',
      { inboundId: 7, newTag: 'renamed-443' },
      expect.objectContaining({ silent: true }),
    );
  });

  it('shows in-use and 128 UTF-8 byte advisories', async () => {
    post.mockResolvedValueOnce(new Msg(true, '', checkResult({ valid: false, reason: 'in-use' })));
    const control = renderPreview({ tag: 'renamed-443' });
    await waitFor(() => expect(screen.getByText(/already used by another inbound/)).toBeTruthy());
    expect(screen.getByText(/may not be usable/)).toBeTruthy();

    post.mockResolvedValueOnce(
      new Msg(true, '', checkResult({ valid: false, reason: 'too-long' })),
    );
    act(() => control.setState({ tag: 'é'.repeat(65) }));
    await waitFor(() => expect(screen.getByText(/128 UTF-8 bytes/)).toBeTruthy());
  });

  it('ignores a late response for an earlier input', async () => {
    let resolveFirst!: (value: Msg<InboundTagChangeCheck>) => void;
    let resolveSecond!: (value: Msg<InboundTagChangeCheck>) => void;
    let calls = 0;
    post.mockImplementation(() => {
      calls += 1;
      return new Promise((resolve) => {
        if (calls === 1) resolveFirst = resolve;
        else resolveSecond = resolve;
      });
    });
    const control = renderPreview({ tag: 'renamed-one' });
    await waitFor(() => expect(calls).toBe(1));
    act(() => control.setState({ tag: 'renamed-two' }));
    await waitFor(() => expect(calls).toBe(2));
    await act(async () => {
      resolveSecond(new Msg(true, '', checkResult({ valid: false, reason: 'in-use' })));
      await Promise.resolve();
    });
    await waitFor(() => expect(screen.getByText(/already used by another inbound/)).toBeTruthy());
    await act(async () => {
      resolveFirst(new Msg(true, '', checkResult({ routingRefs: 3 })));
      await Promise.resolve();
    });
    expect(screen.queryByText(/3 local routing rule/)).toBeNull();
    expect(screen.getByText(/already used by another inbound/)).toBeTruthy();
  });

  it('resets spinner and ignores stale response across A -> unchanged/blank -> A', async () => {
    const signals: AbortSignal[] = [];
    const resolvers: ((value: Msg<InboundTagChangeCheck>) => void)[] = [];
    post.mockImplementation((_url, _data, config) => {
      signals.push((config as { signal: AbortSignal }).signal);
      return new Promise((resolve) => {
        resolvers.push(resolve);
      });
    });

    const control = renderPreview({ tag: 'renamed-a' });
    await waitFor(() => expect(resolvers).toHaveLength(1));
    expect(document.querySelector('.ant-spin')).toBeTruthy();

    // Returning to unchanged or blank aborts the in-flight A check and clears the spinner.
    act(() => control.setState({ tag: 'in-443-tcp' }));
    expect(signals[0].aborted).toBe(true);
    expect(document.querySelector('.ant-spin')).toBeNull();

    act(() => control.setState({ tag: '' }));
    expect(document.querySelector('.ant-spin')).toBeNull();

    // Returning to A must not flash the obsolete spinner before debounce or render old A's reply.
    act(() => control.setState({ tag: 'renamed-a' }));
    expect(document.querySelector('.ant-spin')).toBeNull();
    await act(async () => {
      resolvers[0](new Msg(true, '', checkResult({ routingRefs: 9 })));
      await Promise.resolve();
    });
    expect(screen.queryByText(/9 local routing rule/)).toBeNull();

    await waitFor(() => expect(resolvers).toHaveLength(2));
    expect(document.querySelector('.ant-spin')).toBeTruthy();
    await act(async () => {
      resolvers[1](new Msg(true, '', checkResult({ routingRefs: 1 })));
      await Promise.resolve();
    });
    await waitFor(() =>
      expect(
        screen.getByText(/1 local routing rule\(s\) currently reference this ID/),
      ).toBeTruthy(),
    );
    expect(document.querySelector('.ant-spin')).toBeNull();
  });

  it('drops stale responses on inbound identity/originalTag switch and unmount', async () => {
    const signals: AbortSignal[] = [];
    const resolvers: ((value: Msg<InboundTagChangeCheck>) => void)[] = [];
    const rejectors: ((err: Error) => void)[] = [];
    post.mockImplementation((_url, _data, config) => {
      signals.push((config as { signal: AbortSignal }).signal);
      return new Promise((resolve, reject) => {
        resolvers.push(resolve);
        rejectors.push(reject);
      });
    });

    const control = renderPreview({ inboundId: 7, originalTag: 'in-7', tag: 'same-target' });
    await waitFor(() => expect(resolvers).toHaveLength(1));

    // Changing originalTag or inboundId for the same input starts a fresh session.
    act(() => control.setState({ originalTag: 'in-7-reloaded' }));
    expect(signals[0].aborted).toBe(true);
    expect(document.querySelector('.ant-spin')).toBeNull();
    await act(async () => {
      resolvers[0](new Msg(true, '', checkResult({ routingRefs: 4 })));
      await Promise.resolve();
    });
    expect(screen.queryByText(/4 local routing rule/)).toBeNull();

    await waitFor(() => expect(resolvers).toHaveLength(2));
    act(() => control.setState({ inboundId: 8, originalTag: 'in-8' }));
    expect(signals[1].aborted).toBe(true);
    await act(async () => {
      rejectors[1](new Error('stale network failure'));
      await Promise.resolve();
    });
    expect(screen.queryByText(/stale network failure/)).toBeNull();

    await waitFor(() => expect(resolvers).toHaveLength(3));
    control.unmount();
    expect(signals[2].aborted).toBe(true);
    await act(async () => {
      resolvers[2](new Msg(true, '', checkResult({ routingRefs: 5 })));
      await Promise.resolve();
    });
  });

  it('reports HTTP failure for the current request only', async () => {
    post.mockRejectedValueOnce(new Error('backend offline'));
    renderPreview({ tag: 'renamed-fail' });
    await waitFor(() =>
      expect(screen.getByText(/Could not check the new ID: backend offline/)).toBeTruthy(),
    );
  });
});

describe('InboundFormModal tag preview integration', () => {
  it('saves edited tag through the normal update endpoint, omits stored clients, and allows long/Unicode input', async () => {
    const inbound = editableVlessInbound();
    const onSaved = vi.fn();
    const onClose = vi.fn();
    post.mockImplementation(async (url) => {
      if (url === '/panel/api/inbounds/checkTag') {
        return new Msg(true, '', checkResult({ routingRefs: 2, loopbackRefs: 1 }));
      }
      return new Msg(true, 'ok', { id: inbound.id });
    });

    renderWithProviders(
      <InboundFormModal
        open
        mode="edit"
        dbInbound={inbound}
        dbInbounds={[inbound]}
        availableNodes={[]}
        onClose={onClose}
        onSaved={onSaved}
      />,
    );
    await act(async () => {});

    const tagInput = screen.getByLabelText('Inbound ID (tag)') as HTMLInputElement;
    expect(tagInput.maxLength).toBe(-1);

    const longUnicodeTag = `${'é'.repeat(65)}-renamed`;
    fireEvent.change(tagInput, { target: { value: longUnicodeTag } });
    expect(tagInput.value).toBe(longUnicodeTag);
    expect(screen.getByText(/not atomic/)).toBeTruthy();

    await waitFor(() =>
      expect(
        screen.getByText(/2 local routing rule\(s\) currently reference this ID/),
      ).toBeTruthy(),
    );
    // Preview never writes before the operator clicks Save.
    const inboundCallsBeforeSave = post.mock.calls
      .map(([url]) => url)
      .filter((url) => url.startsWith('/panel/api/inbounds/'));
    expect(inboundCallsBeforeSave).toEqual(['/panel/api/inbounds/checkTag']);
    expect(post).toHaveBeenCalledWith(
      '/panel/api/inbounds/checkTag',
      { inboundId: 42, newTag: longUnicodeTag },
      expect.objectContaining({ silent: true }),
    );

    fireEvent.click(primaryButton());
    await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1));

    const updateCalls = post.mock.calls.filter(
      ([url]) => url.startsWith('/panel/api/inbounds/') && url !== '/panel/api/inbounds/checkTag',
    );
    expect(updateCalls).toHaveLength(1);
    expect(updateCalls[0][0]).toBe('/panel/api/inbounds/update/42');
    const payload = updateCalls[0][1] as { tag: string; settings: string };
    expect(payload.tag).toBe(longUnicodeTag);
    expect(JSON.parse(payload.settings)).not.toHaveProperty('clients');
  });

  async function openEditor(inbound: DBInbound) {
    const onSaved = vi.fn();
    post.mockImplementation(async (url) =>
      url === '/panel/api/inbounds/checkTag'
        ? new Msg(true, '', checkResult())
        : new Msg(true, 'ok', { id: inbound.id }),
    );
    renderWithProviders(
      <InboundFormModal
        open
        mode="edit"
        dbInbound={inbound}
        dbInbounds={[inbound]}
        availableNodes={[]}
        onClose={() => {}}
        onSaved={onSaved}
      />,
    );
    await act(async () => {});
    return {
      tagInput: screen.getByLabelText('Inbound ID (tag)') as HTMLInputElement,
      save: async () => {
        fireEvent.click(primaryButton());
        await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1));
        const update = post.mock.calls.find(([url]) => url.includes('/inbounds/update/'));
        return update?.[1] as { tag: string; port: number };
      },
    };
  }

  // #7872: opening the editor replaced a hand-picked ID with the generated one.
  it('opens with the stored custom ID and saves it unchanged', async () => {
    const { tagInput, save } = await openEditor(editableVlessInbound({ tag: 'my-custom-tag' }));
    expect(tagInput.value).toBe('my-custom-tag');
    expect((await save()).tag).toBe('my-custom-tag');
  });

  it('keeps a custom ID that was cleared and pasted back when the port changes', async () => {
    const { tagInput, save } = await openEditor(editableVlessInbound({ tag: 'my-custom-tag' }));
    fireEvent.change(tagInput, { target: { value: '' } });
    fireEvent.change(tagInput, { target: { value: 'my-custom-tag' } });
    fireEvent.change(screen.getByLabelText('Port'), { target: { value: '45678' } });
    expect(await save()).toMatchObject({ port: 45678, tag: 'my-custom-tag' });
  });

  it('generates the ID of a MASQUE inbound from its ALPN', async () => {
    const { tagInput, save } = await openEditor(
      editableVlessInbound({
        protocol: 'masque',
        settings: { clients: [], address: ['10.14.0.1/24'] },
        streamSettings: {
          network: 'masque',
          security: 'tls',
          masqueSettings: { path: '/masque' },
          tlsSettings: {
            serverName: 'masque.example.test',
            alpn: ['h2'],
            certificates: [{ certificateFile: '/c.pem', keyFile: '/k.pem' }],
          },
        },
      }),
    );
    expect(tagInput.value).toBe('in-41234-tcp');
    fireEvent.change(screen.getByLabelText('Port'), { target: { value: '45678' } });
    expect(await save()).toMatchObject({ port: 45678, tag: 'in-45678-tcp' });
  });

  it('keeps ordinary save enabled for unchanged, blank, and unavailable preview states', async () => {
    const inbound = editableVlessInbound();
    const onSaved = vi.fn();
    post.mockImplementation(async (url) => {
      if (url === '/panel/api/inbounds/checkTag') {
        return new Msg(false, 'preview unavailable', null);
      }
      return new Msg(true, 'ok', { id: inbound.id });
    });

    renderWithProviders(
      <InboundFormModal
        open
        mode="edit"
        dbInbound={inbound}
        dbInbounds={[inbound]}
        availableNodes={[]}
        onClose={() => {}}
        onSaved={onSaved}
      />,
    );
    await act(async () => {});

    const tagInput = screen.getByLabelText('Inbound ID (tag)') as HTMLInputElement;
    expect(primaryButton().disabled).toBe(false);

    // Blank tag triggers warning + auto notice without blocking save.
    fireEvent.change(tagInput, { target: { value: '' } });
    expect(screen.getByText(/Leave empty to generate an ID automatically/)).toBeTruthy();
    expect(screen.getByText(/not atomic/)).toBeTruthy();
    expect(primaryButton().disabled).toBe(false);

    // Unavailable preview shows an error advisory but still allows ordinary save.
    fireEvent.change(tagInput, { target: { value: 'renamed-offline' } });
    await waitFor(() =>
      expect(screen.getByText(/Could not check the new ID: preview unavailable/)).toBeTruthy(),
    );
    expect(primaryButton().disabled).toBe(false);

    fireEvent.click(primaryButton());
    await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1));
    const updateCalls = post.mock.calls.filter(([url]) => url !== '/panel/api/inbounds/checkTag');
    expect(updateCalls).toHaveLength(1);
    expect(updateCalls[0][0]).toBe('/panel/api/inbounds/update/42');
  });

  it('shows local-only changed-tag warning for a node-hosted inbound and uses normal update save', async () => {
    const remoteInbound = editableVlessInbound({
      id: 43,
      tag: 'edge-41234',
      nodeId: 3,
    });
    const onSaved = vi.fn();
    post.mockImplementation(async (url) => {
      if (url === '/panel/api/inbounds/checkTag') {
        return new Msg(true, '', checkResult({ routingRefs: 1, loopbackRefs: 0 }));
      }
      return new Msg(true, 'ok', { id: remoteInbound.id });
    });

    renderWithProviders(
      <InboundFormModal
        open
        mode="edit"
        dbInbound={remoteInbound}
        dbInbounds={[remoteInbound]}
        availableNodes={[
          {
            id: 3,
            name: 'edge-eu',
            scheme: 'https',
            address: 'edge.example.test',
            port: 2053,
            basePath: '/',
            enable: true,
            status: 'online',
          } as never,
        ]}
        onClose={() => {}}
        onSaved={onSaved}
      />,
    );
    await act(async () => {});

    const tagInput = screen.getByLabelText('Inbound ID (tag)') as HTMLInputElement;
    fireEvent.change(tagInput, { target: { value: 'edge-renamed' } });
    expect(screen.getByText(/Remote node tags are not checked/)).toBeTruthy();
    expect(screen.getByText(/not atomic/)).toBeTruthy();

    await waitFor(() =>
      expect(
        screen.getByText(/1 local routing rule\(s\) currently reference this ID/),
      ).toBeTruthy(),
    );
    fireEvent.click(primaryButton());
    await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1));

    const updateCalls = post.mock.calls.filter(([url]) => url !== '/panel/api/inbounds/checkTag');
    expect(updateCalls).toHaveLength(1);
    expect(updateCalls[0][0]).toBe('/panel/api/inbounds/update/43');
    expect((updateCalls[0][1] as { tag: string }).tag).toBe('edge-renamed');
  });
});
