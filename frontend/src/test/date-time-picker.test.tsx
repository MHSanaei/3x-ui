import { act, fireEvent, screen } from '@testing-library/react';
import type { ReactNode } from 'react';
import { ConfigProvider } from 'antd';
import dayjs from 'dayjs';
import type { Dayjs } from 'dayjs';
import { afterEach, describe, expect, it, vi } from 'vitest';

import DateTimePicker from '@/components/form/DateTimePicker';
import { setDatepicker } from '@/hooks/useDatepicker';
import { useTheme } from '@/hooks/useTheme';
import { renderWithProviders } from './test-utils';

vi.mock('persian-calendar-suite', () => ({
  PersianDateTimePicker: ({
    maxDate,
    onChange,
    theme,
  }: {
    maxDate?: Date;
    onChange?: (value: number) => void;
    theme?: {
      primaryColor?: string;
      backgroundColor?: string;
      borderColor?: string;
      textColor?: string;
    };
  }) => (
    <button
      type="button"
      aria-label="Persian date time picker"
      data-testid="persian-date-time-picker"
      data-max-date={maxDate?.toISOString()}
      data-primary-color={theme?.primaryColor}
      data-background-color={theme?.backgroundColor}
      data-border-color={theme?.borderColor}
      data-text-color={theme?.textColor}
      onClick={() => onChange?.((maxDate?.getTime() ?? 0) + 1)}
    />
  ),
}));

// Runs before the shared cleanup(), so the picker is still mounted and re-renders.
afterEach(() => act(() => setDatepicker('gregorian')));

function openPicker(): void {
  const input = document.querySelector('.ant-picker input');
  if (!input) throw new Error('picker input not rendered');
  fireEvent.mouseDown(input);
  fireEvent.click(input);
}

function clickDayCell(title: string): void {
  const cell = document.querySelector(`.ant-picker-cell[title="${title}"] .ant-picker-cell-inner`);
  if (!cell) throw new Error(`day cell ${title} not rendered`);
  fireEvent.click(cell);
}

function ThemedConfig({ children }: { children: ReactNode }) {
  const { antdThemeConfig } = useTheme();
  return <ConfigProvider theme={antdThemeConfig}>{children}</ConfigProvider>;
}

describe('DateTimePicker', () => {
  it('commits a clicked calendar date without an OK press', () => {
    const onChange = vi.fn<(next: Dayjs | null) => void>();
    renderWithProviders(<DateTimePicker value={null} onChange={onChange} />);

    openPicker();
    const tomorrow = dayjs().add(1, 'day').format('YYYY-MM-DD');
    clickDayCell(tomorrow);

    expect(onChange).toHaveBeenCalled();
    const committed = onChange.mock.calls.at(-1)?.[0];
    expect(committed?.format('YYYY-MM-DD HH:mm:ss')).toBe(`${tomorrow} 00:00:00`);
  });

  it('renders no OK confirm button in the picker footer', () => {
    renderWithProviders(<DateTimePicker value={null} onChange={vi.fn()} />);

    openPicker();

    expect(document.querySelector('.ant-picker-ok')).toBeNull();
  });

  it('hides the Gregorian clear control and disables dates after maxDate', () => {
    const maxDate = dayjs().add(1, 'day').startOf('day');
    renderWithProviders(
      <DateTimePicker value={maxDate} onChange={vi.fn()} allowClear={false} maxDate={maxDate} />,
    );

    expect(document.querySelector('.ant-picker-clear')).toBeNull();
    openPicker();
    const blockedCell = document.querySelector(
      `.ant-picker-cell[title="${maxDate.add(1, 'day').format('YYYY-MM-DD')}"]`,
    );
    expect(blockedCell?.classList.contains('ant-picker-cell-disabled')).toBe(true);
  });

  it('applies clear and max-date constraints to the Jalali picker', () => {
    setDatepicker('jalalian');
    const maxDate = dayjs('2030-01-02T03:04:05');
    const onChange = vi.fn();
    renderWithProviders(
      <DateTimePicker value={maxDate} onChange={onChange} allowClear={false} maxDate={maxDate} />,
    );

    expect(document.querySelector('.jdp-clear')).toBeNull();
    expect(screen.getByTestId('persian-date-time-picker').dataset.maxDate).toBe(
      maxDate.toDate().toISOString(),
    );
    fireEvent.click(screen.getByTestId('persian-date-time-picker'));
    expect(onChange).not.toHaveBeenCalled();
  });

  it('themes the Jalali calendar with the panel primary instead of AntD blue', () => {
    localStorage.setItem('theme-mode', 'light');
    localStorage.setItem('dark-mode', 'false');
    setDatepicker('jalalian');
    renderWithProviders(
      <ThemedConfig>
        <DateTimePicker value={null} onChange={vi.fn()} />
      </ThemedConfig>,
    );

    const picker = screen.getByTestId('persian-date-time-picker');
    expect(picker.dataset.primaryColor).toBe('#6366f1');
    expect(picker.dataset.primaryColor).not.toBe('#1677ff');
    expect(picker.dataset.backgroundColor).toBe('#ffffff');
    expect(picker.dataset.textColor).toBe('#101322');
    localStorage.clear();
  });
});
