import { Form } from 'antd';
import { fireEvent, screen } from '@testing-library/react';
import { FormProvider, useForm, useWatch } from 'react-hook-form';
import { afterEach, describe, expect, it, vi } from 'vitest';

import HostSockoptForm from '@/pages/hosts/json-forms/HostSockoptForm';
import {
  SockoptForm as InboundSockoptForm,
  XhttpForm as InboundXhttpForm,
} from '@/pages/inbounds/form/transport';
import {
  SockoptForm as OutboundSockoptForm,
  XhttpForm as OutboundXhttpForm,
} from '@/pages/xray/outbounds/transport';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

afterEach(() => {
  vi.restoreAllMocks();
});

function Probe({ name }: { name: string }) {
  const value = useWatch({ name });
  return <output data-testid={name}>{JSON.stringify(value)}</output>;
}

function Harness({
  children,
  defaultValues,
  probes = [],
}: {
  children: React.ReactNode;
  defaultValues: Record<string, unknown>;
  probes?: string[];
}) {
  const methods = useForm({ defaultValues });
  return (
    <FormProvider {...methods}>
      <Form>
        {children}
        {probes.map((name) => (
          <Probe key={name} name={name} />
        ))}
      </Form>
    </FormProvider>
  );
}

function typeAndBlur(label: string, value: string) {
  const input = screen.getByLabelText(label);
  fireEvent.change(input, { target: { value } });
  fireEvent.blur(input);
  return input;
}

describe('signed keep-alive inputs', () => {
  it('saves negative inbound sockopt keep-alive values', () => {
    const idle = 'streamSettings.sockopt.tcpKeepAliveIdle';
    const interval = 'streamSettings.sockopt.tcpKeepAliveInterval';
    renderWithProviders(
      <Harness
        defaultValues={{
          streamSettings: { sockopt: { tcpKeepAliveIdle: 0, tcpKeepAliveInterval: 0 } },
        }}
        probes={[idle, interval]}
      >
        <InboundSockoptForm toggleSockopt={() => {}} network="tcp" />
      </Harness>,
    );

    typeAndBlur('TCP Keep Alive Idle', '-1');
    typeAndBlur('TCP Keep Alive Interval', '-2');

    expect(screen.getByTestId(idle).textContent).toBe('-1');
    expect(screen.getByTestId(interval).textContent).toBe('-2');
  });

  it('saves negative outbound sockopt keep-alive values', () => {
    const idle = 'streamSettings.sockopt.tcpKeepAliveIdle';
    const interval = 'streamSettings.sockopt.tcpKeepAliveInterval';
    renderWithProviders(
      <Harness
        defaultValues={{
          streamSettings: { sockopt: { tcpKeepAliveIdle: 0, tcpKeepAliveInterval: 0 } },
        }}
        probes={[idle, interval]}
      >
        <OutboundSockoptForm outboundTags={[]} />
      </Harness>,
    );

    typeAndBlur('TCP keep-alive idle (s)', '-1');
    typeAndBlur('Keep alive interval', '-2');
    expect(screen.getByTestId(idle).textContent).toBe('-1');
    expect(screen.getByTestId(interval).textContent).toBe('-2');
  });

  it('saves a negative inbound XMUX keep-alive period', () => {
    const name = 'streamSettings.xhttpSettings.xmux.hKeepAlivePeriod';
    renderWithProviders(
      <Harness
        defaultValues={{
          streamSettings: {
            sockopt: { mark: 0 },
            xhttpSettings: { mode: 'auto', enableXmux: true, xmux: {} },
          },
        }}
        probes={[name]}
      >
        <InboundXhttpForm />
      </Harness>,
    );

    typeAndBlur('Keep alive period', '-1');
    expect(screen.getByTestId(name).textContent).toBe('-1');
  });

  it('saves a negative outbound XMUX keep-alive period', () => {
    const name = 'streamSettings.xhttpSettings.xmux.hKeepAlivePeriod';
    renderWithProviders(
      <Harness
        defaultValues={{ streamSettings: { xhttpSettings: { enableXmux: true, xmux: {} } } }}
        probes={[name]}
      >
        <OutboundXhttpForm onXmuxToggle={() => {}} />
      </Harness>,
    );

    typeAndBlur('Keep alive period', '-1');
    expect(screen.getByTestId(name).textContent).toBe('-1');
  });

  it('preserves TCP Fast Open when editing a signed Host sockopt override', async () => {
    const payload = { xraySetting: { outbounds: [{ tag: 'direct', protocol: 'freedom' }] } };
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', JSON.stringify(payload)));
    const onChange = vi.fn<(next: string) => void>();

    renderWithProviders(
      <HostSockoptForm value='{"tcpFastOpen":true,"tcpKeepAliveIdle":-1}' onChange={onChange} />,
    );

    typeAndBlur('TCP keep-alive idle (s)', '-2');

    await vi.waitFor(() => {
      const last = onChange.mock.lastCall?.[0];
      expect(JSON.parse(last ?? '{}')).toMatchObject({ tcpFastOpen: true, tcpKeepAliveIdle: -2 });
    });
  });
});
