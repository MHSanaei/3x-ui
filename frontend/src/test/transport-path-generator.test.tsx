import type { ReactNode } from 'react';
import { screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Form } from 'antd';
import { FormProvider, useForm } from 'react-hook-form';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { RegeneratableInputField } from '@/components/form/rhf';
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

function mockRandomUint32(fill: (index: number) => number) {
  return vi.spyOn(window.crypto, 'getRandomValues').mockImplementation((array) => {
    if (array instanceof Uint32Array) {
      for (let i = 0; i < array.length; i++) {
        array[i] = fill(i);
      }
    }
    return array;
  });
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('RandomUtil.randomURLPath', () => {
  it('generates a deterministic 16-char URL-safe lowercase path without extensions', () => {
    mockRandomUint32((i) => i);

    const path = RandomUtil.randomURLPath();

    expect(path).toBe('/0123456789abcdef');
    expect(path).toMatch(/^\/[a-z0-9]{16}$/);
    expect(path).not.toContain('.');
    expect(path).not.toContain('//');
    expect(path.endsWith('/')).toBe(false);
  });

  it('uses only lowercase letters and digits across the full alphabet', () => {
    mockRandomUint32((i) => i);

    const path = RandomUtil.randomURLPath(36);

    expect(path).toBe('/0123456789abcdefghijklmnopqrstuvwxyz');
    expect(path).toMatch(/^\/[a-z0-9]{36}$/);
  });

  it('reflects changes in the underlying random bytes', () => {
    mockRandomUint32(() => 0);
    const first = RandomUtil.randomURLPath();

    vi.restoreAllMocks();
    mockRandomUint32(() => 35);
    const second = RandomUtil.randomURLPath();

    expect(first).toBe('/0000000000000000');
    expect(second).toBe('/zzzzzzzzzzzzzzzz');
    expect(first).not.toBe(second);
  });
});

describe('RegeneratableInputField', () => {
  it('delegates to onRegenerate and wires tooltip as an accessible description', async () => {
    const user = userEvent.setup();
    const onRegenerate = vi.fn();

    renderTransportForm(
      <RegeneratableInputField
        name={['streamSettings', 'realitySettings', 'settings', 'spiderX']}
        label="SpiderX"
        tooltip="Per-client seed hint"
        onRegenerate={onRegenerate}
      />,
      { streamSettings: { realitySettings: { settings: { spiderX: '/' } } } },
    );

    const input = screen.getByRole('textbox', { name: 'SpiderX' });
    expect(input.getAttribute('aria-describedby')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Regenerate' }));
    expect(onRegenerate).toHaveBeenCalledTimes(1);
  });
});

describe('transport form path regeneration', () => {
  const cases = [
    {
      name: 'WsForm',
      render: () => <WsForm />,
      settingsKey: 'wsSettings',
      generatedPath: '/a1b2c3d4e5f6g7h8',
    },
    {
      name: 'XhttpForm',
      render: () => <XhttpForm />,
      settingsKey: 'xhttpSettings',
      generatedPath: '/m9n8p7q6r5s4t3u2',
    },
    {
      name: 'HttpUpgradeForm',
      render: () => <HttpUpgradeForm />,
      settingsKey: 'httpupgradeSettings',
      generatedPath: '/z0y1x2w3v4u5t6s7',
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
