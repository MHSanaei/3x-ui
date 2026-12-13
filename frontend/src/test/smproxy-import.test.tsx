import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi, afterEach } from 'vitest';
import SMProxyImportPanel from '@/pages/clients/SMProxyImportPanel';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';
vi.mock('@/pages/inbounds/qr', () => ({
  QrPanel: ({ value }: { value: string }) => <output data-testid="smproxy-qr">{value}</output>,
}));
afterEach(() => vi.restoreAllMocks());
const source = 'https://example.com/sub/abc?x=1#name';
const frame = new Uint8Array(450);
frame.set([185, 227, 194, 10, 78, 174, 219, 77]);
const encrypted =
  'smproxy://crypt2/' +
  btoa(String.fromCharCode(...frame))
    .replace(/\+/g, '-')
    .replace(/\//g, '_')
    .replace(/=+$/, '');
describe('SMProxy encrypted import UI', () => {
  it('uses plain by default and requests local encryption only after selection', async () => {
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockResolvedValue(new Msg(true, '', { encryptedLink: encrypted }));
    renderWithProviders(<SMProxyImportPanel open clientId={42} source={source} enabled />);
    expect(screen.getByTestId('smproxy-qr').textContent).toBe(
      `smproxy://add?url=${encodeURIComponent(source)}`,
    );
    expect(post).not.toHaveBeenCalled();
    fireEvent.click(screen.getByText('crypt2'));
    await waitFor(() => expect(screen.getByTestId('smproxy-qr').textContent).toBe(encrypted));
    expect(post).toHaveBeenCalledWith('/panel/api/clients/smproxyLink/42', undefined, {
      silent: true,
    });
  });
  it('discards an older encrypted response after a newer attempt begins', async () => {
    const pending: Array<(v: Msg<unknown>) => void> = [];
    vi.spyOn(HttpUtil, 'post').mockImplementation(
      () => new Promise((resolve) => pending.push(resolve)),
    );
    renderWithProviders(<SMProxyImportPanel open clientId={42} source={source} enabled />);
    fireEvent.click(screen.getByText('crypt2'));
    await waitFor(() => expect(pending.length).toBe(1));
    fireEvent.click(screen.getByText('Ordinary link'));
    fireEvent.click(screen.getByText('crypt2'));
    await waitFor(() => expect(pending.length).toBe(2));
    await act(async () => pending[0](new Msg(true, '', { encryptedLink: encrypted })));
    expect(screen.queryByTestId('smproxy-qr')).toBeNull();
    await act(async () => pending[1](new Msg(true, '', { encryptedLink: encrypted })));
    expect(screen.getByTestId('smproxy-qr').textContent).toBe(encrypted);
  });
  it('shows failure without a plaintext fallback', async () => {
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(false, 'unavailable', null));
    renderWithProviders(<SMProxyImportPanel open clientId={42} source={source} enabled />);
    fireEvent.click(screen.getByText('crypt2'));
    await waitFor(() => expect(screen.getByRole('alert')).toBeTruthy());
    expect(screen.queryByTestId('smproxy-qr')).toBeNull();
  });
});
