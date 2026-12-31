import { useState } from 'react';
import { act, fireEvent, screen, within } from '@testing-library/react';
import { EditorView } from '@codemirror/view';
import { FormProvider, useForm } from 'react-hook-form';
import { expect, it, vi } from 'vitest';

import { FinalMaskField, SniffingField } from '@/lib/xray/forms/fields';
import XDriveForm from '@/lib/xray/forms/transport/XDriveForm';
import { SniffingSchema } from '@/schemas/primitives/sniffing';
import type { FinalMaskStreamSettings } from '@/schemas/protocols/stream/finalmask';

import { renderWithProviders } from './test-utils';

const mask = (password: string, rest = {}) =>
  ({
    ...rest,
    udp: [{ type: 'salamander', settings: { password } }],
  }) as unknown as FinalMaskStreamSettings;
const settle = () => act(async () => new Promise((resolve) => setTimeout(resolve, 50)));
const password = () => screen.getByLabelText<HTMLInputElement>('Password');

function renderMask(normalize = (next: FinalMaskStreamSettings) => next) {
  const onChange = vi.fn();
  function Parent() {
    const [value, setValue] = useState(mask('one'));
    return (
      <>
        <FinalMaskField
          network="kcp"
          protocol="vless"
          value={value}
          onChange={(next) => {
            onChange(next);
            setValue(normalize(next));
          }}
        />
        <button onClick={() => setValue(mask('one'))}>Set one</button>
        <button onClick={() => setValue(mask('two', { tcp: [] }))}>Set two</button>
        <button onClick={() => setValue(mask('typed'))}>Set typed</button>
      </>
    );
  }
  renderWithProviders(<Parent />);
  return onChange;
}

it('reports nothing for a load or an outside change', async () => {
  const onChange = renderMask();
  await settle();
  fireEvent.click(screen.getByText('Set two'));
  await settle();
  expect(password().value).toBe('two');
  expect(onChange).not.toHaveBeenCalled();
});

it('keeps the field being typed in when the parent rewrites what it was given', async () => {
  const onChange = renderMask((next) => ({ ...next, tcp: [] }));
  await settle();
  const input = password();
  input.focus();
  fireEvent.change(input, { target: { value: 'typed' } });
  await settle();
  expect(password()).toBe(input);
  expect(document.activeElement).toBe(input);
  expect(input.value).toBe('typed');
  expect(onChange).toHaveBeenCalledTimes(1);
});

it('takes an outside change back to a value it emitted earlier', async () => {
  renderMask();
  await settle();
  fireEvent.change(password(), { target: { value: 'typed' } });
  await settle();
  fireEvent.click(screen.getByText('Set one'));
  await settle();
  expect(password().value).toBe('one');
  fireEvent.click(screen.getByText('Set typed'));
  await settle();
  expect(password().value).toBe('typed');
});

it('leaves the XDRIVE template text and caret alone while it is typed', async () => {
  const onSave = vi.fn();
  const saved = async () => {
    onSave.mockClear();
    fireEvent.click(screen.getByText('Save'));
    await settle();
    return onSave.mock.calls.map(([values]) => values.streamSettings.xdriveSettings.template);
  };
  function Harness() {
    const form = useForm({
      defaultValues: {
        streamSettings: {
          xdriveSettings: { service: 'template', remoteFolder: 'f', template: { a: 1 } },
        },
      },
    });
    return (
      <FormProvider {...form}>
        <XDriveForm />
        <button
          onClick={() => form.setValue('streamSettings.xdriveSettings.template', { b: 2 } as never)}
        >
          Set outside
        </button>
        <button onClick={form.handleSubmit((values) => onSave(values))}>Save</button>
      </FormProvider>
    );
  }
  renderWithProviders(<Harness />);
  const view = () => EditorView.findFromDOM(document.querySelector<HTMLElement>('.cm-editor')!)!;
  const typed = view();
  const type = async (text: string) => {
    act(() =>
      typed.dispatch({
        changes: { from: 0, to: typed.state.doc.length, insert: text },
        selection: { anchor: 3 },
      }),
    );
    await settle();
  };

  await type('{"a":   2,\n\n"z": 1.0}');
  expect(view()).toBe(typed);
  expect(typed.state.doc.toString()).toBe('{"a":   2,\n\n"z": 1.0}');
  expect(typed.state.selection.main.head).toBe(3);
  expect(await saved()).toEqual([{ a: 2, z: 1 }]);

  await type('{"a": ');
  expect(view().state.doc.toString()).toBe('{"a": ');
  expect(screen.getByText(/JSON object/)).toBeTruthy();
  // The object read last used to be saved in place of the text on screen.
  expect(await saved()).toEqual([]);
  expect(view().state.doc.toString()).toBe('{"a": ');

  // Another service has no template field to correct, so the unreadable text must not follow it.
  const service = screen.getByLabelText<HTMLSelectElement>('Storage service');
  const pick = async (label: string) => {
    const option = within(service).getByRole<HTMLOptionElement>('option', { name: label });
    fireEvent.change(service, { target: { value: option.value } });
    await settle();
  };
  await pick('Local folder');
  expect(await saved()).toEqual([undefined]);
  await pick('Custom template');

  fireEvent.click(screen.getByText('Set outside'));
  await settle();
  expect(JSON.parse(view().state.doc.toString())).toEqual({ b: 2 });
  expect(screen.queryByText(/must be a JSON object/i)).toBeNull();
});

it('reports a step arrow pressed first after an outside change', async () => {
  const quic = (seconds: number) =>
    ({
      udp: [{ type: 'xdns', settings: { domains: ['legacy.test'] } }],
      quicParams: { maxIdleTimeout: seconds },
    }) as unknown as FinalMaskStreamSettings;
  const onChange = vi.fn();
  function Parent() {
    const [value, setValue] = useState(quic(30));
    return (
      <>
        <FinalMaskField
          network="xhttp"
          protocol="vless"
          side="server"
          value={value}
          onChange={(next) => {
            onChange(next);
            setValue(next);
          }}
        />
        <button onClick={() => setValue(quic(60))}>Set outside</button>
      </>
    );
  }
  renderWithProviders(<Parent />);
  await settle();
  onChange.mockClear();
  fireEvent.click(screen.getByText('Set outside'));
  await settle();
  expect(onChange).not.toHaveBeenCalled();

  const input = screen.getByLabelText<HTMLInputElement>('Max Idle Timeout (s)');
  const up = input.closest('.ant-input-number')!.querySelector('.ant-input-number-action-up')!;
  // The arrow acts on mousedown alone; no click, change or key event precedes it.
  fireEvent.mouseDown(up);
  fireEvent.mouseUp(up);
  await settle();
  expect(input.value).toBe('61');
  expect(onChange).toHaveBeenCalledTimes(1);
  expect(onChange.mock.calls[0][0]).toMatchObject({ quicParams: { maxIdleTimeout: 61 } });
});

it('reports a button pressed first after an outside change', async () => {
  const onChange = renderMask();
  await settle();
  fireEvent.click(screen.getByText('Set two'));
  await settle();
  fireEvent.click(screen.getByRole('button', { name: /remove/i }));
  await settle();
  expect(onChange).toHaveBeenCalledTimes(1);
  expect(onChange.mock.calls[0][0]).toMatchObject({ udp: [] });
});

it('reports a keyboard choice made first after an outside change', async () => {
  const sniffing = (domain: string) =>
    SniffingSchema.parse({ enabled: true, destOverride: ['http'], domainsExcluded: [domain] });
  const onChange = vi.fn();
  function Parent() {
    const [value, setValue] = useState(sniffing('one.test'));
    return (
      <>
        <SniffingField value={value} onChange={onChange} enableLabel="Enable" />
        <button onClick={() => setValue(sniffing('two.test'))}>Set outside</button>
      </>
    );
  }
  renderWithProviders(<Parent />);
  await settle();
  fireEvent.click(screen.getByText('Set outside'));
  await settle();
  const picker = screen.getAllByRole('combobox')[0];
  for (const key of ['ArrowDown', 'ArrowDown', 'Enter']) {
    fireEvent.keyDown(picker, { key, keyCode: key === 'Enter' ? 13 : 40 });
    await settle();
  }
  expect(onChange).toHaveBeenCalledTimes(1);
  expect(onChange.mock.calls[0][0].destOverride).toEqual(['http', 'tls']);
});

it('reports the sniffing choices its switch hides', async () => {
  const value = SniffingSchema.parse({ enabled: true, domainsExcluded: ['one.test'] });
  const onChange = vi.fn();
  renderWithProviders(<SniffingField value={value} onChange={onChange} enableLabel="Enable" />);
  await settle();
  fireEvent.click(screen.getByRole('switch', { name: 'Enable' }));
  await settle();
  expect(onChange).toHaveBeenLastCalledWith({ ...value, enabled: false });
});
