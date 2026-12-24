import type { ReactNode } from 'react';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { FormProvider, useForm } from 'react-hook-form';
import { describe, expect, it, vi } from 'vitest';

import XDriveForm from '@/lib/xray/forms/transport/XDriveForm';
import { XhttpDownloadForm } from '@/lib/xray/forms/transport/XhttpDownloadForm';
import { XhttpForm as InboundXhttpForm } from '@/pages/inbounds/form/transport';
import { MasqueForm, XhttpForm as OutboundXhttpForm } from '@/pages/xray/outbounds/transport';
import { renderWithProviders } from './test-utils';

type Values = Record<string, unknown>;

function renderForm(node: ReactNode, streamSettings: Values) {
  const onSave = vi.fn();
  function Harness() {
    const form = useForm({ defaultValues: { streamSettings } });
    return (
      <FormProvider {...form}>
        {node}
        <button type="button" onClick={form.handleSubmit((v) => onSave(v.streamSettings))}>
          Save
        </button>
      </FormProvider>
    );
  }
  renderWithProviders(<Harness />);
  const submit = () => fireEvent.click(screen.getByText('Save'));
  // The JSON round trip drops undefined keys, as sending the form does.
  const save = async (): Promise<Values> => {
    const calls = onSave.mock.calls.length;
    submit();
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(calls + 1));
    return JSON.parse(JSON.stringify(onSave.mock.lastCall![0])) as Values;
  };
  return { onSave, submit, save };
}

function pick(label: string, option: string) {
  const control = screen.getByLabelText(label);
  if (control instanceof HTMLSelectElement) {
    const found = Array.from(control.options).find((o) => o.text === option)!;
    fireEvent.change(control, { target: { value: found.value } });
    return;
  }
  fireEvent.mouseDown(control.closest('.ant-select')!);
  const found = Array.from(document.querySelectorAll('.ant-select-item-option')).find(
    (o) => o.getAttribute('title') === option,
  );
  fireEvent.click(found!);
}

const type = (label: string, value: string) =>
  fireEvent.change(screen.getByLabelText(label), { target: { value } });

const outboundXhttp = <OutboundXhttpForm onXmuxToggle={() => {}} />;
const sides = [
  ['inbound', <InboundXhttpForm key="in" />],
  ['outbound', outboundXhttp],
] as const;

describe('XHTTP server fields per mode', () => {
  // The core serves stream-up in auto as well, and sends its padding on this interval there.
  it('offers the stream-up padding interval in auto', async () => {
    const { save } = renderForm(<InboundXhttpForm />, {
      xhttpSettings: { mode: 'auto', scStreamUpServerSecs: '20-80' },
    });
    type('Stream-Up Server', '5-10');
    expect((await save()).xhttpSettings).toMatchObject({ scStreamUpServerSecs: '5-10' });
  });

  // Only packet-up queues posts, so a value typed for stream-up was dropped on save.
  it('does not offer the packet buffer in stream-up', () => {
    renderForm(<InboundXhttpForm />, { xhttpSettings: { mode: 'stream-up' } });
    expect(screen.getByLabelText('Stream-Up Server')).toBeTruthy();
    expect(screen.queryByLabelText('Max Buffered Upload')).toBeNull();
  });
});

describe('XHTTP uplink data placement', () => {
  it.each(sides)('clears only a header placement when the %s mode changes', async (_, node) => {
    const { save } = renderForm(node, {
      xhttpSettings: { mode: 'packet-up', uplinkDataPlacement: 'body' },
    });
    pick('Mode', 'auto');
    expect((await save()).xhttpSettings).toMatchObject({ uplinkDataPlacement: 'body' });
    pick('Mode', 'packet-up');
    pick('Uplink Data Placement', 'header');
    pick('Mode', 'auto');
    expect((await save()).xhttpSettings).toMatchObject({ mode: 'auto', uplinkDataPlacement: '' });
  });
});

describe('XHTTP session ID table', () => {
  it.each(sides)('blocks an %s table without a long enough ID', async (_, node) => {
    const { onSave, submit, save } = renderForm(node, {
      xhttpSettings: { mode: 'auto', sessionIDTable: 'hex' },
    });
    submit();
    const length = screen.getByLabelText('Session ID Length');
    await waitFor(() => expect(length.getAttribute('aria-invalid')).toBe('true'));
    expect(onSave).not.toHaveBeenCalled();
    type('Session ID Length', '8');
    expect((await save()).xhttpSettings).toMatchObject({ sessionIDLength: '8' });
  });
});

describe('outbound XHTTP form', () => {
  // Links leave mode out, and the core reads that as auto.
  it.each([undefined, ''])('treats mode %j as auto and does not write one', async (mode) => {
    const { save } = renderForm(outboundXhttp, { xhttpSettings: { path: '/a', mode } });
    type('Min upload interval (ms)', '50-150');
    const saved = (await save()).xhttpSettings as Values;
    expect(saved.scMinPostsIntervalMs).toBe('50-150');
    expect(saved.mode).toBe(mode);
  });

  it('writes the HTTP/2 frame size beside the other h2Params', async () => {
    const { save } = renderForm(outboundXhttp, {
      xhttpSettings: { mode: 'auto', h2Params: { StrictMaxConcurrentRequests: true } },
    });
    type('HTTP/2 Max Frame Size', '65536');
    expect((await save()).xhttpSettings).toMatchObject({
      h2Params: { StrictMaxConcurrentRequests: true, MaxReadFrameSize: 65536 },
    });
  });
});

describe('a stored HTTP/2 frame size outside the range', () => {
  // The core falls back to its default for it, so tabbing through must not turn it into a real size.
  it.each(sides)('is still refused on the %s form after a blur', async (_side, form) => {
    const { onSave, submit } = renderForm(form, {
      xhttpSettings: { mode: 'auto', h2Params: { MaxReadFrameSize: 16383 } },
    });
    const input = screen.getByLabelText('HTTP/2 Max Frame Size');
    fireEvent.focus(input);
    fireEvent.blur(input);
    submit();
    await waitFor(() => expect(input.getAttribute('aria-invalid')).toBe('true'));
    expect(onSave).not.toHaveBeenCalled();
  });
});

describe('XMUX on the other transports', () => {
  it('seeds MASQUE with the core default and lets one connection limit replace the other', async () => {
    const { save } = renderForm(<MasqueForm />, { masqueSettings: { path: '/' } });
    fireEvent.click(screen.getByLabelText('XMUX'));
    expect((await save()).masqueSettings).toEqual({
      path: '/',
      xmux: { maxConnections: 1, hMaxReusableSecs: '1800-3000' },
    });
    type('Max concurrency', '4');
    expect((await save()).masqueSettings).toEqual({
      path: '/',
      xmux: { maxConcurrency: '4', maxConnections: 0, hMaxReusableSecs: '1800-3000' },
    });
  });

  it('opens a stored XDRIVE block and removes it when switched off', async () => {
    const xmux = { maxConcurrency: '4', hMaxReusableSecs: '600' };
    const { save } = renderForm(<XDriveForm />, {
      xdriveSettings: { service: 'local', remoteFolder: '/srv', xmux },
    });
    expect((screen.getByLabelText('Max concurrency') as HTMLInputElement).value).toBe('4');
    fireEvent.click(screen.getByLabelText('XMUX'));
    expect((await save()).xdriveSettings).toEqual({ service: 'local', remoteFolder: '/srv' });
  });

  it('seeds Google Drive with the four connections the core opens to it', async () => {
    const { save } = renderForm(<XDriveForm />, {
      xdriveSettings: { service: 'google-drive', remoteFolder: 'f', secrets: ['a', 'b', 'c'] },
    });
    fireEvent.click(screen.getByLabelText('XMUX'));
    expect((await save()).xdriveSettings).toMatchObject({ xmux: { maxConnections: 4 } });
  });
});

describe('separate XHTTP download security', () => {
  const download = (security: string, block: Values) => ({
    xhttpSettings: {
      mode: 'packet-up',
      downloadSettings: {
        address: 'cdn.example.com',
        port: 443,
        network: 'xhttp',
        security,
        ...block,
        xhttpSettings: { path: '/down' },
      },
    },
  });
  const leg = (stream: Values) =>
    (stream.xhttpSettings as Values).downloadSettings as Record<string, Values>;

  it('sends the download leg over HTTP/3 with its own fingerprint and certificate checks', async () => {
    const { save } = renderForm(
      <XhttpDownloadForm mode="packet-up" />,
      download('tls', { tlsSettings: { serverName: 'cdn.example.com' } }),
    );
    pick('ALPN', 'h3');
    pick('Fingerprint', 'firefox');
    type('Pinned SHA256', 'ab'.repeat(32));
    type('Verify peer name', 'origin.example.com');
    expect(leg(await save()).tlsSettings).toEqual({
      serverName: 'cdn.example.com',
      alpn: ['h3'],
      fingerprint: 'firefox',
      pinnedPeerCertSha256: 'ab'.repeat(32),
      verifyPeerCertByName: 'origin.example.com',
    });
  });

  it('refuses REALITY values the core cannot decode', async () => {
    const password = 'A'.repeat(43);
    const { onSave, submit, save } = renderForm(
      <XhttpDownloadForm mode="packet-up" />,
      download('reality', { realitySettings: { fingerprint: 'chrome', password } }),
    );
    type('SpiderX', 'no-slash');
    type('mldsa65 Verify', 'AAAA');
    submit();
    for (const label of ['SpiderX', 'mldsa65 Verify']) {
      await waitFor(() =>
        expect(screen.getByLabelText(label).getAttribute('aria-invalid')).toBe('true'),
      );
    }
    expect(onSave).not.toHaveBeenCalled();
    type('SpiderX', '/news');
    type('mldsa65 Verify', 'A'.repeat(2603));
    expect(leg(await save()).realitySettings).toEqual({
      fingerprint: 'chrome',
      password,
      spiderX: '/news',
      mldsa65Verify: 'A'.repeat(2603),
    });
  });

  it('gives the download leg its own XMUX', async () => {
    const { save } = renderForm(<XhttpDownloadForm mode="packet-up" />, download('tls', {}));
    fireEvent.click(screen.getByLabelText('XMUX'));
    type('Max connections', '2');
    expect(leg(await save()).xhttpSettings).toMatchObject({
      path: '/down',
      xmux: { maxConnections: '2', hMaxRequestTimes: '600-900' },
    });
  });
});
