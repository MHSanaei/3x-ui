import { describe, expect, it } from 'vitest';
import { Form } from 'antd';
import type { ReactNode } from 'react';
import { FormProvider, useForm, useFormContext, useWatch } from 'react-hook-form';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import { TlsForm } from '@/pages/inbounds/form/security';
import type { InboundFormValues } from '@/schemas/forms/inbound-form';
import { renderWithProviders } from './test-utils';

function StrictProbe() {
  const { control } = useFormContext();
  const strict = useWatch({ control, name: 'streamSettings.tlsSettings.strictAlpn' });
  return <output data-testid="probe-strict">{String(strict)}</output>;
}

function FormHarness({
  children,
  defaultValues,
}: {
  children: ReactNode;
  defaultValues: Record<string, unknown>;
}) {
  const methods = useForm<InboundFormValues>({ defaultValues: defaultValues as never });
  return (
    <FormProvider {...methods}>
      <Form>
        <StrictProbe />
        {children}
      </Form>
    </FormProvider>
  );
}

const noop = () => {};

function renderTls(protocol: string, tlsSettings: Record<string, unknown> = {}, network = 'tcp') {
  return renderWithProviders(
    <FormHarness defaultValues={{ protocol, streamSettings: { network, tlsSettings } }}>
      <TlsForm
        saving={false}
        setCertFromPanel={noop}
        clearCertFiles={noop}
        pinFromCert={noop}
        pinFromRemote={noop}
        getNewEchCert={noop}
        clearEchCert={noop}
      />
    </FormHarness>,
  );
}

const strictSwitch = () => screen.queryByRole('switch', { name: /strictAlpn$/ });

describe('inbound TLS strict ALPN switch', () => {
  it.each(['vmess', 'vless', 'trojan'])('is shown for %s and on when the key is absent', (p) => {
    renderTls(p);
    expect(strictSwitch()?.getAttribute('aria-checked')).toBe('true');
  });

  it.each(['hysteria', 'masque', 'tuic'])('is hidden for %s', (p) => {
    renderTls(p);
    expect(strictSwitch()).toBeNull();
  });

  it.each(['ws', 'httpupgrade'])('is hidden on the %s transport', (n) => {
    renderTls('vless', {}, n);
    expect(strictSwitch()).toBeNull();
  });

  it.each(['grpc', 'xhttp'])('is shown on %s', (n) => {
    renderTls('vless', {}, n);
    expect(strictSwitch()).not.toBeNull();
  });

  it('writes strictAlpn=false when switched off and shows off for a stored false', async () => {
    renderTls('vless');
    fireEvent.click(strictSwitch() as HTMLElement);
    await waitFor(() => expect(screen.getByTestId('probe-strict').textContent).toBe('false'));
    expect(strictSwitch()?.getAttribute('aria-checked')).toBe('false');
  });

  it('shows off for an inbound saved with strictAlpn=false', () => {
    renderTls('trojan', { strictAlpn: false });
    expect(strictSwitch()?.getAttribute('aria-checked')).toBe('false');
  });
});
