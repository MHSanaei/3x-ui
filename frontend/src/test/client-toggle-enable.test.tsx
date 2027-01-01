import type { ReactNode } from 'react';
import { act, renderHook } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { afterEach, expect, it, vi } from 'vitest';

import { useClients } from '@/hooks/useClients';
import { makeTestQueryClient } from '@/test/test-utils';
import { HttpUtil, Msg } from '@/utils';

afterEach(() => {
  vi.restoreAllMocks();
});

it.each([false, true])('the enable switch sends nothing but enable=%s', async (enable) => {
  const email = 'scheduled@example.com';
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(
    new Msg(true, '', {
      client: { email, enable: !enable, flow: 'xtls-rprx-vision', trafficReset: 'monthly' },
      inboundIds: [],
    }),
  );
  const post = vi
    .spyOn(HttpUtil, 'post')
    .mockImplementation(
      async (url: string) =>
        new Msg(true, '', url.includes('/setting/defaultSettings') ? {} : null),
    );
  const queryClient = makeTestQueryClient();
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  const { result } = renderHook(() => useClients({ list: false }), { wrapper });

  await act(async () => {
    await result.current.setEnable({ email }, enable);
  });

  expect(post).toHaveBeenCalledWith(
    '/panel/api/clients/update/scheduled%40example.com',
    { enable },
    { headers: { 'Content-Type': 'application/json' } },
  );
});
