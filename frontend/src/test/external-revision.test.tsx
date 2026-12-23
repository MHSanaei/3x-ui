import { useState } from 'react';
import { act, fireEvent, screen } from '@testing-library/react';
import { EditorView } from '@codemirror/view';
import { FormProvider, useForm } from 'react-hook-form';
import { expect, it, vi } from 'vitest';

import { FinalMaskField } from '@/lib/xray/forms/fields';
import XDriveForm from '@/lib/xray/forms/transport/XDriveForm';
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

  await type('{"a": ');
  expect(view().state.doc.toString()).toBe('{"a": ');
  expect(screen.getByText(/JSON object/)).toBeTruthy();

  fireEvent.click(screen.getByText('Set outside'));
  await settle();
  expect(JSON.parse(view().state.doc.toString())).toEqual({ b: 2 });
  expect(screen.queryByText(/must be a JSON object/i)).toBeNull();
});
