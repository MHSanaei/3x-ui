import { useState } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { Form } from 'antd';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { FormProvider, useForm } from 'react-hook-form';

import { RealityForm } from '@/pages/inbounds/form/security';
import RealityWatchSection from '@/pages/inbounds/form/security/RealityWatchSection';
import type { RealityWatchStatus } from '@/generated/types';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const stored: RealityWatchStatus = {
  inboundId: 7,
  target: 'a.example.com:443',
  serverNames: ['a.example.com'],
  auto: false,
  spares: ['spare.example.com:443'],
  checkedAt: 0,
  ok: false,
  fails: 0,
  reason: '',
  latencyMs: 0,
  events: [],
};

function Harness() {
  const methods = useForm();
  return (
    <FormProvider {...methods}>
      <Form>
        <RealityWatchSection inboundId={7} onNode={false} scanRealityCandidates={async () => []} />
      </Form>
    </FormProvider>
  );
}

const noop = () => {};

function SwitchingForm() {
  const methods = useForm();
  const [inboundId, setInboundId] = useState(7);
  return (
    <FormProvider {...methods}>
      <button onClick={() => setInboundId(8)}>next inbound</button>
      <Form>
        <RealityForm
          inboundId={inboundId}
          saving={false}
          scanning={false}
          scanResult={null}
          scanRealityTarget={noop}
          scanRealityCandidates={async () => []}
          applyRealityScanResult={noop}
          randomizeShortIds={noop}
          randomizeSpiderX={noop}
          genRealityKeypair={noop}
          clearRealityKeypair={noop}
          genMldsa65={noop}
          clearMldsa65={noop}
        />
      </Form>
    </FormProvider>
  );
}

const openSection = () =>
  fireEvent.click(screen.getByRole('button', { name: /Keep REALITY working/ }));

afterEach(() => {
  vi.restoreAllMocks();
});

// Closed like Limit Fallback, the section would otherwise hide that the target is down.
it('starts closed and still names a failing target', async () => {
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(
    new Msg(true, '', { ...stored, checkedAt: 1767052800, fails: 2 }),
  );
  renderWithProviders(<Harness />);

  expect(await screen.findByText('failing (2 of 3)')).toBeTruthy();
  expect(screen.queryByRole('switch')).toBeNull();
  openSection();
  expect(screen.getByRole('switch')).toBeTruthy();
  expect(screen.getByText('spare.example.com:443')).toBeTruthy();
});

// Saving over a status that never loaded replaced the stored spares with an empty list.
describe('REALITY watch on an existing inbound', () => {
  it('offers nothing to save until a failed status load is retried', async () => {
    const get = vi
      .spyOn(HttpUtil, 'get')
      .mockResolvedValueOnce(new Msg(false, 'panel is restarting'))
      .mockResolvedValue(new Msg(true, '', stored));
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', stored));
    renderWithProviders(<Harness />);
    openSection();

    await waitFor(() => expect(get).toHaveBeenCalledTimes(1));
    expect(screen.queryByRole('button', { name: 'Save spares' })).toBeNull();
    expect(screen.queryByRole('switch')).toBeNull();
    expect((await screen.findByRole('alert')).textContent).toContain('panel is restarting');

    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await screen.findByText('spare.example.com:443');
    fireEvent.click(screen.getByRole('switch'));
    fireEvent.click(screen.getByRole('button', { name: 'Save spares' }));

    await waitFor(() =>
      expect(post).toHaveBeenCalledWith(
        '/panel/api/realityWatch/save/7',
        { auto: true, spares: ['spare.example.com:443'] },
        expect.anything(),
      ),
    );
  });

  it('does not carry the spares of one inbound over to the next', async () => {
    vi.spyOn(HttpUtil, 'get')
      .mockResolvedValueOnce(new Msg(true, '', stored))
      .mockResolvedValue(new Msg(false, 'panel is restarting'));
    renderWithProviders(<SwitchingForm />);
    openSection();
    await screen.findByText('spare.example.com:443');

    fireEvent.click(screen.getByRole('button', { name: 'next inbound' }));
    openSection();
    await waitFor(() => expect(HttpUtil.get).toHaveBeenCalledTimes(2));
    expect(screen.queryByText('spare.example.com:443')).toBeNull();
    expect(await screen.findByText('panel is restarting')).toBeTruthy();
  });

  it('shows no values while the status is still loading', () => {
    vi.spyOn(HttpUtil, 'get').mockReturnValue(new Promise(() => {}));
    renderWithProviders(<Harness />);
    openSection();

    expect(screen.queryByRole('switch')).toBeNull();
    expect(screen.queryByText('No spares yet: add some with Find spares')).toBeNull();
  });
});
