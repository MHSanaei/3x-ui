import { useEffect } from 'react';
import { describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { Form } from 'antd';
import { FormProvider, useForm, useWatch } from 'react-hook-form';

import { XhttpDownloadForm } from '@/lib/xray/forms/transport/XhttpDownloadForm';
import { AdvancedAllEditor, AdvancedSliceEditor } from '@/pages/inbounds/form/advanced-editors';
import XhttpForm from '@/pages/inbounds/form/transport/xhttp';

vi.mock('@/components/form', async (importOriginal) => ({
  ...(await importOriginal<object>()),
  JsonEditor: ({ value, onChange }: { value: string; onChange: (next: string) => void }) => (
    <textarea
      aria-label="Advanced inbound JSON"
      value={value}
      onChange={(event) => onChange(event.target.value)}
    />
  ),
}));

function Harness({ autoTag = false }: { autoTag?: boolean }) {
  const methods = useForm({
    defaultValues: {
      listen: '',
      port: 443,
      protocol: 'vless',
      tag: autoTag ? 'auto-443' : 'initial',
      settings: { clients: [] },
      sniffing: { enabled: false },
      streamSettings: { network: 'tcp' },
    },
  });
  const port = useWatch({ control: methods.control, name: 'port' });

  useEffect(() => {
    if (autoTag) methods.setValue('tag', `auto-${port}`);
  }, [autoTag, methods, port]);

  return (
    <FormProvider {...methods}>
      <AdvancedAllEditor streamEnabled sniffingEnabled />
      <button type="button" onClick={() => methods.setValue('tag', 'external')}>
        Update form externally
      </button>
    </FormProvider>
  );
}

async function flushFormEffects() {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
}

function editor(): HTMLTextAreaElement {
  return screen.getByRole('textbox', { name: 'Advanced inbound JSON' }) as HTMLTextAreaElement;
}

describe('AdvancedAllEditor JSON buffer (#6854)', () => {
  it('preserves a valid formatting-only edit instead of removing an entered newline', async () => {
    render(<Harness />);
    const input = editor();
    const next = input.value.replace('"port": 443,', '"port": 443,\n');

    fireEvent.change(input, { target: { value: next } });
    await flushFormEffects();

    expect(input.value).toBe(next);
    expect(input.value).toContain('"port": 443,\n\n');
  });

  it('preserves valid edits and reflects external form updates', async () => {
    render(<Harness />);
    const input = editor();
    const next = input.value.replace('"tag": "initial"', '"tag":  "edited"');

    fireEvent.change(input, { target: { value: next } });
    await flushFormEffects();

    expect(input.value).toBe(next);

    fireEvent.click(screen.getByRole('button', { name: 'Update form externally' }));
    await flushFormEffects();

    expect(JSON.parse(input.value).tag).toBe('external');
    expect(input.value).toContain('"tag":  "external"');
  });

  it('does not show a rejected port string when the form still holds the numeric port', async () => {
    render(<Harness />);
    const input = editor();

    fireEvent.change(input, {
      target: { value: input.value.replace('"port": 443', '"port": "8443"') },
    });
    await flushFormEffects();

    expect(JSON.parse(input.value).port).toBe(443);
    expect(input.value).not.toContain('"port": "8443"');
  });

  it('does not silently accept removing a still-enabled form slice', async () => {
    render(<Harness />);
    const input = editor();
    const removed = JSON.parse(input.value) as Record<string, unknown>;
    delete removed.sniffing;

    fireEvent.change(input, { target: { value: JSON.stringify(removed, null, 2) } });
    await flushFormEffects();

    expect(JSON.parse(input.value).sniffing).toEqual({ enabled: false });
  });

  it('keeps whitespace when an auto-tag reacts to a port edit', async () => {
    render(<Harness autoTag />);
    const input = editor();
    const formatted = input.value.replace('"port": 443,', '"port": 443,\n');

    fireEvent.change(input, { target: { value: formatted } });
    await flushFormEffects();
    fireEvent.change(input, {
      target: { value: input.value.replace('"port": 443,', '"port": 8443,') },
    });
    await flushFormEffects();

    expect(JSON.parse(input.value)).toMatchObject({ port: 8443, tag: 'auto-8443' });
    expect(input.value).toContain('"port": 8443,\n\n');
  });
});

function XhttpHarness({ slice }: { slice: boolean }) {
  const methods = useForm({ defaultValues: { streamSettings: { network: 'xhttp' } } });
  return (
    <FormProvider {...methods}>
      {slice ? (
        <AdvancedSliceEditor path="streamSettings" wrapKey="streamSettings" />
      ) : (
        <AdvancedAllEditor streamEnabled sniffingEnabled={false} />
      )}
      <XhttpDownloadForm mode="packet-up" />
    </FormProvider>
  );
}

it.each([
  [true, true],
  [true, false],
  [false, true],
  [false, false],
])('edits pasted XMUX and download settings (slice=%s, wrapped=%s)', async (slice, wrapped) => {
  render(<XhttpHarness slice={slice} />);
  const json = editor();
  const pasted = JSON.parse(json.value);
  const tuning = {
    futureOption: { strategy: 'keep' },
    xmux: { maxConnections: 9 },
    downloadSettings: { network: 'xhttp', address: 'old.example', port: 443 },
  };
  pasted.streamSettings = {
    network: 'xhttp',
    xhttpSettings: { path: '/up', ...(wrapped ? { extra: tuning } : tuning) },
  };
  fireEvent.change(json, { target: { value: JSON.stringify(pasted) } });
  const separateDownload = screen.getByRole('switch', { name: 'Use separate download' });
  expect(separateDownload.getAttribute('aria-checked')).toBe('true');
  fireEvent.change(screen.getByDisplayValue('old.example'), { target: { value: 'new.example' } });
  await flushFormEffects();
  const saved = JSON.parse(json.value).streamSettings.xhttpSettings;
  expect(saved).toMatchObject({
    path: '/up',
    futureOption: { strategy: 'keep' },
    xmux: { maxConnections: 9 },
    enableXmux: true,
    downloadSettings: { address: 'new.example' },
  });
  expect(saved).not.toHaveProperty('extra');
});

function StoredXhttpHarness({ slice }: { slice: boolean }) {
  const methods = useForm({
    defaultValues: {
      streamSettings: {
        network: 'xhttp',
        xhttpSettings: {
          path: '/x',
          serverMaxHeaderBytes: 9000,
          h2Params: { MaxReadFrameSize: 16384 },
        },
      },
    },
  });
  const stored = useWatch({ control: methods.control, name: 'streamSettings.xhttpSettings' });
  return (
    <FormProvider {...methods}>
      {slice ? (
        <AdvancedSliceEditor path="streamSettings" wrapKey="streamSettings" />
      ) : (
        <AdvancedAllEditor streamEnabled sniffingEnabled={false} />
      )}
      <Form>
        <XhttpForm />
      </Form>
      <output data-testid="stored">{JSON.stringify(stored)}</output>
    </FormProvider>
  );
}

// #7739: the fields kept showing the opened values, so the form hid what a save would drop.
it.each([true, false])('empties the fields whose keys the JSON drops (slice=%s)', async (slice) => {
  render(<StoredXhttpHarness slice={slice} />);
  const field = (label: string) => screen.getByLabelText<HTMLInputElement>(label);
  const frameSize = field('HTTP/2 Max Frame Size');
  expect(frameSize.value).toBe('16384');

  const edited = JSON.parse(editor().value);
  edited.streamSettings.xhttpSettings = { path: '/x' };
  fireEvent.change(editor(), { target: { value: JSON.stringify(edited) } });
  await flushFormEffects();

  expect(frameSize.value).toBe('');
  expect(field('Server Max Header Bytes').value).toBe('');
  expect(field('Path').value).toBe('/x');

  fireEvent.change(frameSize, { target: { value: '16384' } });
  await flushFormEffects();
  expect(JSON.parse(screen.getByTestId('stored').textContent!).h2Params).toEqual({
    MaxReadFrameSize: 16384,
  });
});
