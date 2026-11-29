import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';

import LogModal from '@/pages/index/LogModal';
import { HttpUtil, Msg } from '@/utils';

afterEach(() => {
  vi.restoreAllMocks();
});

describe('LogModal', () => {
  it('drops a slow response for options the user has already changed', async () => {
    const pending: Array<{ syslog: boolean; resolve: (lines: string[]) => void }> = [];
    vi.spyOn(HttpUtil, 'post').mockImplementation(
      (_url, body) =>
        new Promise((resolve) => {
          pending.push({
            syslog: (body as { syslog: boolean }).syslog,
            resolve: (lines) => resolve(new Msg(true, '', lines)),
          });
        }),
    );
    const user = userEvent.setup();

    render(<LogModal open onClose={vi.fn()} />);
    await waitFor(() => expect(pending).toHaveLength(1));
    await user.click(screen.getByRole('checkbox', { name: 'SysLog' }));
    await waitFor(() => expect(pending).toHaveLength(2));
    expect(pending.map((p) => p.syslog)).toEqual([false, true]);

    pending[1].resolve(['2026/01/02 15:04:05 INFO - from the journal']);
    await screen.findByText(/from the journal/);
    pending[0].resolve(['2026/01/02 15:04:05 INFO - from the app buffer']);

    // The stale reply needs a turn to land before its absence means anything.
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.queryByText(/from the app buffer/)).toBeNull();
    expect(screen.getByText(/from the journal/)).toBeTruthy();
  });
});
