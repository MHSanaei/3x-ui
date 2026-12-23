import { useState } from 'react';
import { describe, expect, it, vi } from 'vitest';
import '@testing-library/jest-dom/vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { FormProvider, useForm } from 'react-hook-form';
import { zodResolver } from '@hookform/resolvers/zod';
import { Form, Input, InputNumber, Switch } from 'antd';
import { z } from 'zod';

import { FormField } from '@/components/form/rhf';

const GB = 1024 * 1024 * 1024;

const Schema = z.object({
  email: z.string().min(1, 'email-required'),
  enabled: z.boolean(),
  slug: z.string(),
  bytes: z.number(),
});

type Values = z.infer<typeof Schema>;

function Harness({ onSubmit }: { onSubmit: (values: Values) => void }) {
  const methods = useForm<Values>({
    resolver: zodResolver(Schema),
    defaultValues: { email: '', enabled: false, slug: '', bytes: 2 * GB },
  });
  return (
    <FormProvider {...methods}>
      <Form layout="vertical">
        <FormField name="email" label="Email">
          <Input aria-label="email" />
        </FormField>
        <FormField name="enabled" label="Enabled" valueProp="checked">
          <Switch aria-label="enabled" />
        </FormField>
        <FormField name="slug" label="Slug" transform={{ output: (v) => String(v).toLowerCase() }}>
          <Input aria-label="slug" />
        </FormField>
        <FormField
          name="bytes"
          label="Traffic"
          transform={{
            input: (v) => (typeof v === 'number' ? v / GB : v),
            output: (v) => (typeof v === 'number' ? v * GB : 0),
          }}
        >
          <InputNumber aria-label="bytes" />
        </FormField>
        <button type="button" onClick={methods.handleSubmit(onSubmit)}>
          Save
        </button>
      </Form>
    </FormProvider>
  );
}

describe('FormField', () => {
  it('submits values normalized from the Ant Design inputs', async () => {
    const onSubmit = vi.fn();
    render(<Harness onSubmit={onSubmit} />);

    fireEvent.change(screen.getByLabelText('email'), { target: { value: 'a@b.com' } });
    fireEvent.click(screen.getByLabelText('enabled'));
    fireEvent.change(screen.getByLabelText('slug'), { target: { value: 'HELLO' } });
    fireEvent.click(screen.getByText('Save'));

    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0][0]).toMatchObject({
      email: 'a@b.com',
      enabled: true,
      slug: 'hello',
      bytes: 2 * GB,
    });
  });

  it('applies the transform output before storing the value', async () => {
    const onSubmit = vi.fn();
    render(<Harness onSubmit={onSubmit} />);

    fireEvent.change(screen.getByLabelText('email'), { target: { value: 'x' } });
    const bytes = screen.getByLabelText('bytes');
    fireEvent.change(bytes, { target: { value: '5' } });
    fireEvent.blur(bytes);
    fireEvent.click(screen.getByText('Save'));

    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0][0].bytes).toBe(5 * GB);
  });

  it('surfaces a resolver validation error as help text and blocks submit', async () => {
    const onSubmit = vi.fn();
    render(<Harness onSubmit={onSubmit} />);

    fireEvent.click(screen.getByText('Save'));

    await screen.findByText('email-required');
    expect(screen.getByRole('textbox', { name: 'email' })).toHaveAccessibleDescription(
      'email-required',
    );
    expect(screen.getByRole('textbox', { name: 'email' })).toHaveAttribute('aria-invalid', 'true');
    expect(onSubmit).not.toHaveBeenCalled();
  });

  // Mounting registers the default into the form, so the input has to show that value.
  it('shows the default a late-mounted field writes back into the form', () => {
    const onRead = vi.fn();
    function LateField() {
      const methods = useForm({ defaultValues: { stream: { path: '/default' } } });
      const [shown, setShown] = useState(false);
      const dropKeyAndShow = () => {
        methods.setValue('stream', {} as { path: string });
        setShown(true);
      };
      return (
        <FormProvider {...methods}>
          <button type="button" onClick={dropKeyAndShow}>
            Show
          </button>
          {shown && (
            <FormField name="stream.path" label="Path">
              <Input />
            </FormField>
          )}
          <button type="button" onClick={() => onRead(methods.getValues('stream.path'))}>
            Read
          </button>
        </FormProvider>
      );
    }
    render(<LateField />);
    fireEvent.click(screen.getByText('Show'));
    fireEvent.click(screen.getByText('Read'));

    expect(onRead).toHaveBeenCalledWith('/default');
    expect(screen.getByLabelText('Path')).toHaveValue('/default');
  });
});
