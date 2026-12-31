import { useEffect, type ReactElement, type ReactNode } from 'react';
import { render, fireEvent } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { message } from 'antd';

import { ThemeProvider } from '@/hooks/useTheme';
import { AntdRootConfig } from '@/i18n/AntdRootConfig';
import { setMessageInstance } from '@/utils/messageBus';

export function makeTestQueryClient() {
  return new QueryClient({ defaultOptions: { queries: { retry: false } } });
}

export function renderWithProviders(ui: ReactElement, options?: { queryClient?: QueryClient }) {
  const queryClient = options?.queryClient ?? makeTestQueryClient();
  // Pass providers as a wrapper so RTL rerender keeps the QueryClient context.
  function Providers({ children }: { children: ReactNode }) {
    return (
      <QueryClientProvider client={queryClient}>
        <AntdRootConfig>
          <ThemeProvider>
            <PageMessages />
            {children}
          </ThemeProvider>
        </AntdRootConfig>
      </QueryClientProvider>
    );
  }
  return render(ui, { wrapper: Providers });
}

// The toast holder every panel page mounts for getMessage(). Without it a toast falls back to antd's own
// React root, which cleanup() does not unmount: it goes on rendering after jsdom has removed `window`.
export function PageMessages() {
  const [messages, holder] = message.useMessage();
  useEffect(() => setMessageInstance(messages), [messages]);
  return holder;
}

export function fieldLabels(): string[] {
  return Array.from(document.querySelectorAll('.ant-form-item-label label'))
    .map((el) => (el.textContent ?? '').trim())
    .filter(Boolean);
}

function selectRootForField(fieldId: string): HTMLElement {
  const control = document.getElementById(fieldId);
  const select = control?.closest('.ant-select') as HTMLElement | null;
  if (!select) throw new Error(`Select not found for field id: ${fieldId}`);
  return select;
}

function openSelect(select: HTMLElement) {
  const target = (select.querySelector('.ant-select-selector') ?? select) as HTMLElement;
  fireEvent.mouseDown(target);
}

function openDropdownOptions(): string[] {
  return Array.from(
    document.querySelectorAll(
      '.ant-select-dropdown:not(.ant-select-dropdown-hidden) .ant-select-item-option',
    ),
  )
    .map((o) => (o.getAttribute('title') ?? o.textContent ?? '').trim())
    .filter(Boolean);
}

export function listSelectOptions(fieldId: string): string[] {
  const native = document.getElementById(fieldId);
  if (native instanceof HTMLSelectElement) {
    return Array.from(native.options)
      .filter((option) => !option.hidden)
      .map((option) => option.text);
  }
  const select = selectRootForField(fieldId);
  openSelect(select);
  const opts = openDropdownOptions();
  fireEvent.keyDown(select, { key: 'Escape' });
  return opts;
}

export function chooseSelectOption(fieldId: string, optionText: string) {
  const native = document.getElementById(fieldId);
  if (native instanceof HTMLSelectElement) {
    const option = Array.from(native.options).find((item) => item.text === optionText);
    if (!option) throw new Error(`Option '${optionText}' not found for field '${fieldId}'`);
    fireEvent.change(native, { target: { value: option.value } });
    return;
  }
  const select = selectRootForField(fieldId);
  openSelect(select);
  const option = Array.from(document.querySelectorAll('.ant-select-item-option')).find(
    (o) => (o.getAttribute('title') ?? o.textContent ?? '').trim() === optionText,
  );
  if (!option) throw new Error(`Option '${optionText}' not found for field '${fieldId}'`);
  fireEvent.click(option);
}
