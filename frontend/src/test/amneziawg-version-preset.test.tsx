import { Form } from 'antd';
import { FormProvider, useForm, type UseFormReturn } from 'react-hook-form';
import { describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, within } from '@testing-library/react';

import {
  type AwgClientVersion,
  type AwgObfuscation,
  generateAwgObfuscation,
} from '@/lib/xray/amneziawg-obfuscation';
import AmneziawgFields from '@/pages/inbounds/form/protocols/amneziawg';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

interface FormValues {
  nodeId: number | null;
  settings: { server: AwgObfuscation & { kernelMode: boolean } };
}

function renderFields(server: AwgObfuscation) {
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', { ready: true, blockers: [] }));
  const form: { current?: UseFormReturn<FormValues> } = {};
  function Harness() {
    const methods = useForm<FormValues>({
      defaultValues: { nodeId: null, settings: { server: { ...server, kernelMode: false } } },
    });
    form.current = methods;
    return (
      <FormProvider {...methods}>
        <Form>
          <AmneziawgFields awgPubKey="public-key" regenInboundAwg={() => {}} />
        </Form>
      </FormProvider>
    );
  }
  renderWithProviders(<Harness />);
  return () => form.current!.getValues('settings.server');
}

const versionRadio = (version: AwgClientVersion) => screen.getByRole('radio', { name: version });

describe('AmneziaWG client version presets in the inbound form', () => {
  it('opens a saved inbound on the version its values need', () => {
    renderFields(generateAwgObfuscation('2.0'));

    expect((versionRadio('2.0') as HTMLInputElement).checked).toBe(true);
    expect((versionRadio('3.1') as HTMLInputElement).checked).toBe(false);
  });

  it('rewrites the parameters for the version picked', () => {
    const server = renderFields(generateAwgObfuscation('3.1'));

    fireEvent.click(versionRadio('1.0'));

    expect(server()).toMatchObject({
      s3: 0,
      s4: 0,
      i1: '',
      headerProtectionKey: '',
      contentPaddingAddition: '',
      randomTrailers: false,
      disableCookies: false,
    });
    expect(server().h1).toMatch(/^\d+$/);
    expect((versionRadio('1.0') as HTMLInputElement).checked).toBe(true);
  });

  it('regenerates within the version the inbound is on', () => {
    const saved = generateAwgObfuscation('2.0');
    const server = renderFields(saved);

    const obfuscationItem = versionRadio('2.0').closest('.ant-form-item') as HTMLElement;
    fireEvent.click(within(obfuscationItem).getByRole('button', { name: 'Regenerate' }));

    expect(server().h1).not.toBe(saved.h1);
    expect(server().h1).toMatch(/^\d+-\d+$/);
    expect(server().headerProtectionKey).toBe('');
    expect(server().randomTrailers).toBe(false);
  });
});
