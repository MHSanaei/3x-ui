import type { ReactNode } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, renderHook, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { setupHttp } from '@/api/http-init';
import { useClientWireguardDevices } from '@/hooks/useClientWireguardDevices';
import enUS from '../../../internal/web/translation/en-US.json';

function renderDevices() {
  const client = new QueryClient({ defaultOptions: { mutations: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  return renderHook(() => useClientWireguardDevices('alexander', false), { wrapper });
}

beforeEach(() => {
  vi.restoreAllMocks();
  document.head.innerHTML = '<meta name="csrf-token" content="wg-test-token">';
  setupHttp();
});

afterEach(() => vi.restoreAllMocks());

it('shows the panel message when a device change gets no answer', async () => {
  vi.spyOn(globalThis, 'fetch').mockRejectedValue(new TypeError('Failed to fetch'));
  const { result } = renderDevices();

  act(() => result.current.create('Phone'));

  await waitFor(() => expect(result.current.mutationError?.message).toBe(enUS.panelNoResponse));
});

it('shows the server reason when a device change is refused', async () => {
  vi.spyOn(globalThis, 'fetch').mockResolvedValue(
    new Response(JSON.stringify({ success: false, msg: 'Device limit reached' }), {
      status: 400,
      headers: { 'Content-Type': 'application/json' },
    }),
  );
  const { result } = renderDevices();

  act(() => result.current.create('Phone'));

  await waitFor(() => expect(result.current.mutationError?.message).toBe('Device limit reached'));
});
