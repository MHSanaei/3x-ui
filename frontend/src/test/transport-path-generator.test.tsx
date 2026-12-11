import type { ReactNode } from 'react';
import { screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Form } from 'antd';
import { FormProvider, useForm } from 'react-hook-form';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { HttpUpgradeForm, WsForm, XhttpForm } from '@/pages/inbounds/form/transport';
import type { InboundFormValues } from '@/schemas/forms/inbound-form';
import { RandomUtil } from '@/utils';
import { renderWithProviders } from './test-utils';

interface FormSnapshot {
  getValue: (path: string) => unknown;
  isDirty: () => boolean;
}

function renderTransportForm(node: ReactNode, defaultValues: Record<string, unknown>) {
  let snapshot: FormSnapshot | undefined;

  function Harness() {
    const methods = useForm<InboundFormValues>({ defaultValues: defaultValues as never });
    const { isDirty } = methods.formState;
    snapshot = {
      getValue: (path) => (methods.getValues as (name: string) => unknown)(path),
      isDirty: () => isDirty,
    };
    return (
      <FormProvider {...methods}>
        <Form>{node}</Form>
      </FormProvider>
    );
  }

  renderWithProviders(<Harness />);
  return {
    getValue: (path: string) => snapshot!.getValue(path),
    isDirty: () => snapshot!.isDirty(),
  };
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('RandomUtil.randomURLPath', () => {
  it('generates URL-safe absolute paths with variety', () => {
    const generated = new Set<string>();
    for (let i = 0; i < 50; i++) {
      const path = RandomUtil.randomURLPath();
      expect(path).toMatch(/^\/[a-z0-9][a-z0-9/_.-]*$/);
      expect(path).not.toContain('//');
      expect(path.endsWith('/')).toBe(false);
      generated.add(path);
    }
    expect(generated.size).toBeGreaterThan(10);
  });
});

describe('transport form path regeneration', () => {
  const cases = [
    {
      name: 'WsForm',
      render: () => <WsForm />,
      settingsKey: 'wsSettings',
      generatedPath: '/api/v2/events/424242',
    },
    {
      name: 'XhttpForm',
      render: () => <XhttpForm />,
      settingsKey: 'xhttpSettings',
      generatedPath: '/gateway/v3/stream/918273',
    },
    {
      name: 'HttpUpgradeForm',
      render: () => <HttpUpgradeForm />,
      settingsKey: 'httpupgradeSettings',
      generatedPath: '/cdn/updates-551199',
    },
  ] as const;

  it.each(cases)(
    '$name regenerates its path and marks the form dirty',
    async ({ render, settingsKey, generatedPath }) => {
      const user = userEvent.setup();
      const spy = vi.spyOn(RandomUtil, 'randomURLPath').mockReturnValue(generatedPath);
      const fieldPath = `streamSettings.${settingsKey}.path`;

      const form = renderTransportForm(render(), {
        streamSettings: { [settingsKey]: { path: '/' } },
      });

      const input = screen.getByRole('textbox', { name: 'Path' }) as HTMLInputElement;
      expect(input.value).toBe('/');
      expect(form.isDirty()).toBe(false);

      await user.click(screen.getByRole('button', { name: 'Regenerate' }));

      expect(spy).toHaveBeenCalledTimes(1);
      expect(input.value).toBe(generatedPath);
      expect(form.getValue(fieldPath)).toBe(generatedPath);
      expect(form.isDirty()).toBe(true);
    },
  );
});
