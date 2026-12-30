import { fireEvent, screen, waitFor } from '@testing-library/react';
import { Form } from 'antd';
import { FormProvider, useForm, useWatch } from 'react-hook-form';
import { describe, expect, it, vi } from 'vitest';

import { SockoptCustomField } from '@/lib/xray/forms/fields';
import { SockoptForm } from '@/pages/xray/outbounds/transport';

import { renderWithProviders } from './test-utils';

function OutboundHarness({ sockopt }: { sockopt?: Record<string, unknown> }) {
  const methods = useForm({ defaultValues: { streamSettings: { sockopt } } });
  const current = useWatch({ control: methods.control, name: 'streamSettings.sockopt' });
  return (
    <FormProvider {...methods}>
      <Form>
        <SockoptForm />
      </Form>
      <output data-testid="sockopt">{JSON.stringify(current)}</output>
    </FormProvider>
  );
}

const storedSockopt = () => JSON.parse(screen.getByTestId('sockopt').textContent || '{}');

describe('SockoptForm congestion algorithm', () => {
  it('starts a new block on bbr', () => {
    renderWithProviders(<OutboundHarness />);
    fireEvent.click(screen.getByLabelText('Sockopts'));
    expect(storedSockopt().tcpcongestion).toBe('bbr');
  });

  it('takes an algorithm outside the suggestions and shows the system default as empty', () => {
    renderWithProviders(<OutboundHarness sockopt={{ mark: 255 }} />);
    const input = screen.getByLabelText<HTMLInputElement>('TCP Congestion');
    expect(input.value).toBe('');
    fireEvent.change(input, { target: { value: 'htcp' } });
    expect(storedSockopt()).toEqual({ mark: 255, tcpcongestion: 'htcp' });
  });
});

describe('SockoptCustomField', () => {
  it('keeps the network a stored option is limited to', async () => {
    const onChange = vi.fn();
    const option = { system: 'linux', network: 'udp', level: '17', opt: '103', type: 'int' };
    renderWithProviders(
      <SockoptCustomField value={[{ ...option, value: '1' }] as never} onChange={onChange} />,
    );
    fireEvent.change(screen.getByLabelText('Value'), { target: { value: '0' } });
    await waitFor(() => expect(onChange).toHaveBeenLastCalledWith([{ ...option, value: '0' }]));
  });
});
