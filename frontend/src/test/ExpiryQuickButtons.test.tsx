import { fireEvent, screen } from '@testing-library/react';
import dayjs from 'dayjs';
import type { Dayjs } from 'dayjs';
import { describe, expect, it, vi } from 'vitest';

import { ExpiryQuickButtons } from '@/pages/clients/ExpiryQuickButtons';
import { renderWithProviders } from './test-utils';

describe('ExpiryQuickButtons', () => {
  it('adds one or three months to the selected expiry', () => {
    const onChange = vi.fn<(next: Dayjs | null) => void>();
    renderWithProviders(
      <ExpiryQuickButtons value={dayjs('2026-01-15 10:20:30')} onChange={onChange} />,
    );

    fireEvent.click(screen.getByRole('button', { name: /1 month/i }));
    expect(onChange).toHaveBeenLastCalledWith(dayjs('2026-02-15 10:20:30'));

    fireEvent.click(screen.getByRole('button', { name: /3 months/i }));
    expect(onChange).toHaveBeenLastCalledWith(dayjs('2026-04-15 10:20:30'));
  });

  it('adds one or three months in the Jalali calendar when the panel uses Jalali', () => {
    const onChange = vi.fn<(next: Dayjs | null) => void>();
    renderWithProviders(
      <ExpiryQuickButtons
        value={dayjs('2026-03-21 10:20:30')}
        calendar="jalalian"
        onChange={onChange}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: /1 month/i }));
    expect(onChange).toHaveBeenLastCalledWith(dayjs('2026-04-21 10:20:30'));

    fireEvent.click(screen.getByRole('button', { name: /3 months/i }));
    expect(onChange).toHaveBeenLastCalledWith(dayjs('2026-06-22 10:20:30'));
  });

  it('uses the 30-day second half of the Persian year', () => {
    const onChange = vi.fn<(next: Dayjs | null) => void>();
    renderWithProviders(
      <ExpiryQuickButtons
        value={dayjs('2026-09-23 10:20:30')}
        calendar="jalalian"
        onChange={onChange}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: /1 month/i }));
    expect(onChange).toHaveBeenLastCalledWith(dayjs('2026-10-23 10:20:30'));
  });
});
