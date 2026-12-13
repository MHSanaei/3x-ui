import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import ChangeInboundIdModal from '@/pages/inbounds/ChangeInboundIdModal';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, Msg } from '@/utils';
import type { InboundTagChangeCheck } from '@/generated/types';

import { renderWithProviders } from './test-utils';

const post = vi.mocked(HttpUtil.post);
const CHECK_URL = '/panel/api/inbounds/checkTag';
const WAIT = { timeout: 3000 };

interface ModalControl {
  setOpen: (open: boolean) => void;
  setTarget: (target: DBInbound) => void;
}

function targetInbound(id = 7, tag = 'in-443-tcp') {
  return new DBInbound({
    id,
    port: 443,
    listen: '',
    protocol: 'vless',
    remark: 'edge',
    enable: true,
    settings: JSON.stringify({ clients: [], decryption: 'none' }),
    streamSettings: JSON.stringify({ network: 'tcp', security: 'none' }),
    sniffing: '',
    tag,
    nodeId: null,
    shareAddrStrategy: 'node',
    shareAddr: '',
  });
}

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

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

function mockCheck(handler: () => Promise<Msg<InboundTagChangeCheck>>) {
  post.mockImplementation((url: string) => {
    if (url === CHECK_URL) return handler();
    if (url.startsWith('/panel/api/inbounds/changeTag/')) {
      return Promise.resolve(new Msg(true, '', {}));
    }
    return Promise.resolve(new Msg(true, '', {}));
  });
}

function renderModal(
  initial = targetInbound(),
  onSaved: () => void | Promise<void> = () => Promise.resolve(),
) {
  const control = {} as ModalControl;
  const closed = vi.fn();
  const saved = vi.fn(onSaved);
  function Harness() {
    const [open, setOpen] = useState(true);
    const [target, setTarget] = useState(initial);
    control.setOpen = setOpen;
    control.setTarget = setTarget;
    return (
      <ChangeInboundIdModal
        open={open}
        dbInbound={target}
        onClose={() => {
          closed();
          setOpen(false);
        }}
        onSaved={saved}
      />
    );
  }
  renderWithProviders(<Harness />);
  return { control, saved, closed };
}

async function input() {
  return screen.findByRole('textbox');
}

beforeEach(() => {
  post.mockReset();
});

describe('ChangeInboundIdModal', () => {
  it('ignores an older valid response after a newer invalid response', async () => {
    const first = deferred<Msg<InboundTagChangeCheck>>();
    const second = deferred<Msg<InboundTagChangeCheck>>();
    let calls = 0;
    mockCheck(() => {
      calls += 1;
      return calls === 1 ? first.promise : second.promise;
    });
    renderModal();
    const field = await input();

    fireEvent.change(field, { target: { value: 'first-tag' } });
    await waitFor(() => expect(calls).toBe(1), WAIT);
    fireEvent.change(await input(), { target: { value: 'second-tag' } });
    await waitFor(() => expect(calls).toBe(2), WAIT);

    await act(async () => {
      second.resolve(new Msg(true, '', checkResult({ valid: false, reason: 'in-use' })));
      await Promise.resolve();
    });
    await waitFor(() => expect(screen.getByText(/already used by another inbound/)).toBeTruthy());
    const apply = screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement;
    expect(apply.disabled).toBe(true);

    await act(async () => {
      first.resolve(new Msg(true, '', checkResult()));
      await Promise.resolve();
    });
    expect(screen.queryByText('The new ID is available.')).toBeNull();
    expect(screen.getByText(/already used by another inbound/)).toBeTruthy();
    expect(apply.disabled).toBe(true);
  });

  it('invalidates a pending check when the input changes', async () => {
    const first = deferred<Msg<InboundTagChangeCheck>>();
    const signals: (AbortSignal | undefined)[] = [];
    let calls = 0;
    post.mockImplementation((url: string, _data, options) => {
      if (url === CHECK_URL) {
        calls += 1;
        signals.push(options?.signal);
      }
      return first.promise;
    });
    renderModal();
    const field = await input();

    fireEvent.change(field, { target: { value: 'first-tag' } });
    await waitFor(() => expect(calls).toBe(1), WAIT);
    fireEvent.change(await input(), { target: { value: 'second-tag' } });
    await waitFor(() => expect(signals[0]?.aborted).toBe(true), WAIT);

    await act(async () => {
      first.resolve(new Msg(true, '', checkResult()));
      await Promise.resolve();
    });
    expect(screen.queryByText('The new ID is available.')).toBeNull();
    expect((screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement).disabled).toBe(
      true,
    );
  });

  it('shows a failed check and keeps Apply disabled', async () => {
    mockCheck(() => Promise.resolve(new Msg<InboundTagChangeCheck>(false, 'network down', null)));
    renderModal();
    const field = await input();

    fireEvent.change(field, { target: { value: 'renamed-tag' } });
    await waitFor(() =>
      expect(screen.getByText(/Could not check the new ID: network down/)).toBeTruthy(),
    );
    expect((screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement).disabled).toBe(
      true,
    );
  });

  it('handles blank and unchanged input without checking', async () => {
    mockCheck(() => Promise.resolve(new Msg(true, '', checkResult())));
    renderModal();
    await input();

    await waitFor(() => expect(screen.getByText('The ID is unchanged.')).toBeTruthy());
    expect((screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement).disabled).toBe(
      true,
    );

    fireEvent.change(await input(), { target: { value: '   ' } });
    await waitFor(() => expect(screen.getByText(/it is blank/)).toBeTruthy());
    expect((screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement).disabled).toBe(
      true,
    );
    expect(post).not.toHaveBeenCalled();
  });

  it('resets when reopened for a different inbound', async () => {
    mockCheck(() => Promise.resolve(new Msg(true, '', checkResult())));
    const { control } = renderModal();
    const field = await input();

    fireEvent.change(field, { target: { value: 'renamed-443' } });
    await waitFor(() =>
      expect((screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement).disabled).toBe(
        false,
      ),
    );
    expect(screen.getByText('The new ID is available.')).toBeTruthy();

    act(() => {
      control.setOpen(false);
      control.setTarget(targetInbound(8, 'in-8443-tcp'));
      control.setOpen(true);
    });

    const reopened = await input();
    await waitFor(() => expect((reopened as HTMLInputElement).value).toBe('in-8443-tcp'));
    expect(screen.getByText('The ID is unchanged.')).toBeTruthy();
    expect(screen.queryByText('The new ID is available.')).toBeNull();
    expect((screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement).disabled).toBe(
      true,
    );
  });

  it('does not submit unchanged or pending input from Apply or Enter', async () => {
    const pending = deferred<Msg<InboundTagChangeCheck>>();
    mockCheck(() => pending.promise);
    renderModal();
    const field = await input();

    fireEvent.keyDown(field, { key: 'Enter', code: 'Enter' });
    expect(post).not.toHaveBeenCalled();

    fireEvent.change(field, { target: { value: 'renamed-443' } });
    await waitFor(() => expect(post).toHaveBeenCalledTimes(1));
    fireEvent.keyDown(field, { key: 'Enter', code: 'Enter' });
    fireEvent.click(screen.getByRole('button', { name: 'Apply' }));
    expect(
      post.mock.calls.filter(([url]) => String(url).startsWith('/panel/api/inbounds/changeTag/')),
    ).toHaveLength(0);
    expect((screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement).disabled).toBe(
      true,
    );
  });

  it('submits a matching check once', async () => {
    const submit = deferred<Msg<unknown>>();
    mockCheck(() => Promise.resolve(new Msg(true, '', checkResult({ routingRefs: 1 }))));
    post.mockImplementation((url: string) => {
      if (url === CHECK_URL)
        return Promise.resolve(new Msg(true, '', checkResult({ routingRefs: 1 })));
      return submit.promise;
    });
    const { saved, closed } = renderModal();
    const field = await input();

    fireEvent.change(field, { target: { value: 'renamed-443' } });
    await waitFor(() =>
      expect((screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement).disabled).toBe(
        false,
      ),
    );
    const apply = screen.getByRole('button', { name: 'Apply' });
    fireEvent.click(apply);
    fireEvent.click(apply);

    const submitCalls = post.mock.calls.filter(([url]) =>
      String(url).startsWith('/panel/api/inbounds/changeTag/'),
    );
    expect(submitCalls).toHaveLength(1);
    expect(submitCalls[0][1]).toEqual({ expectedOldTag: 'in-443-tcp', newTag: 'renamed-443' });

    await act(async () => {
      submit.resolve(new Msg(true, '', {}));
      await Promise.resolve();
    });
    await waitFor(() => expect(saved).toHaveBeenCalledTimes(1));
    expect(closed).toHaveBeenCalledTimes(1);
    expect(submitCalls).toHaveLength(1);
  });

  it('does not close a stale request after a deferred refresh', async () => {
    const submit = deferred<Msg<unknown>>();
    const refresh = deferred<void>();
    mockCheck(() => Promise.resolve(new Msg(true, '', checkResult())));
    post.mockImplementation((url: string) => {
      if (url === CHECK_URL) return Promise.resolve(new Msg(true, '', checkResult()));
      return submit.promise;
    });
    const { control, saved, closed } = renderModal(targetInbound(), () => refresh.promise);
    const field = await input();

    fireEvent.change(field, { target: { value: 'renamed-443' } });
    await waitFor(() =>
      expect((screen.getByRole('button', { name: 'Apply' }) as HTMLButtonElement).disabled).toBe(
        false,
      ),
    );
    fireEvent.click(screen.getByRole('button', { name: 'Apply' }));
    await act(async () => {
      submit.resolve(new Msg(true, '', {}));
      await Promise.resolve();
    });
    await waitFor(() => expect(saved).toHaveBeenCalledTimes(1));

    act(() => control.setOpen(false));
    await act(async () => {
      refresh.resolve();
      await Promise.resolve();
    });
    expect(closed).not.toHaveBeenCalled();
  });
});
